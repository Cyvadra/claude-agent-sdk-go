package internal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// waitForWrite waits until the mock transport has seen a write containing substr.
func waitForWrite(t *testing.T, tr *mockTransport, substr string) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, w := range tr.getWrittenData() {
			if strings.Contains(w, substr) {
				return w
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no write containing %q; got %v", substr, tr.getWrittenData())
	return ""
}

// A control request in flight when the CLI goes away must fail promptly, even
// with a context that never ends, and later requests must fail immediately.
func TestPendingControlRequestFailsWhenTransportCloses(t *testing.T) {
	tr := newMockTransport()
	q := NewQuery(context.Background(), tr, types.NewClaudeAgentOptions(), log.NewLogger(false), true)
	if err := q.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = q.Stop(context.Background()) }()

	errc := make(chan error, 1)
	go func() { errc <- q.Interrupt(context.Background()) }()
	waitForWrite(t, tr, `"interrupt"`)

	_ = tr.Close(context.Background()) // the CLI exited

	select {
	case err := <-errc:
		if !errors.Is(err, types.ErrTransportClosed) {
			t.Fatalf("pending Interrupt = %v, want ErrTransportClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Interrupt hung after the transport closed")
	}

	if err := q.SetModel(context.Background(), "m"); !errors.Is(err, types.ErrTransportClosed) {
		t.Fatalf("SetModel after close = %v, want ErrTransportClosed", err)
	}
}

// Stop must wait for control-request handlers that are still running user
// callbacks.
func TestStopWaitsForInFlightHandlers(t *testing.T) {
	tr := newMockTransport()
	var started, finished atomic.Bool
	hook := func(ctx context.Context, _ map[string]interface{}, _ *string, _ types.HookContext) (types.HookOutput, error) {
		started.Store(true)
		<-ctx.Done() // Stop cancels the query ctx
		time.Sleep(50 * time.Millisecond)
		finished.Store(true)
		return nil, nil
	}
	q := NewQuery(context.Background(), tr, types.NewClaudeAgentOptions(), log.NewLogger(false), true)
	id := q.registerHookCallback(hook)
	if err := q.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	tr.sendMessage(&types.SystemMessage{
		Type:      "control_request",
		RequestID: "r1",
		Request:   map[string]interface{}{"subtype": "hook_callback", "callback_id": id},
	})
	deadline := time.Now().Add(2 * time.Second)
	for !started.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !started.Load() {
		t.Fatal("hook never started")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := q.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !finished.Load() {
		t.Fatal("Stop returned while a hook callback was still running")
	}
}

// The SDK does not implement CLI-initiated interrupt; it must say so rather
// than acknowledge a no-op.
func TestCLIInitiatedInterruptIsRejected(t *testing.T) {
	tr := newMockTransport()
	q := NewQuery(context.Background(), tr, types.NewClaudeAgentOptions(), log.NewLogger(false), true)
	if err := q.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = q.Stop(context.Background()) }()

	tr.sendMessage(&types.SystemMessage{
		Type:      "control_request",
		RequestID: "cli-1",
		Request:   map[string]interface{}{"subtype": "interrupt"},
	})
	w := waitForWrite(t, tr, `"cli-1"`)

	var resp struct {
		Response struct {
			Subtype string `json:"subtype"`
			Error   string `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(w), &resp); err != nil {
		t.Fatalf("unmarshal %q: %v", w, err)
	}
	if resp.Response.Subtype != "error" || !strings.Contains(resp.Response.Error, "unsupported") {
		t.Fatalf("response = %+v, want an unsupported error", resp.Response)
	}
}

// Concurrent Initialize calls must register hooks once.
func TestInitializeIsSerialized(t *testing.T) {
	tr := newMockTransport()
	hook := func(context.Context, map[string]interface{}, *string, types.HookContext) (types.HookOutput, error) {
		return nil, nil
	}
	opts := types.NewClaudeAgentOptions()
	opts.Hooks = map[types.HookEvent][]types.HookMatcher{
		types.HookEventPreToolUse: {{Hooks: []types.HookCallbackFunc{hook}}},
	}
	q := NewQuery(context.Background(), tr, opts, log.NewLogger(false), true)
	if err := q.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = q.Stop(context.Background()) }()

	// Answer every initialize request.
	go func() {
		answered := map[string]bool{}
		for i := 0; i < 400; i++ {
			for _, w := range tr.getWrittenData() {
				var req struct {
					RequestID string `json:"request_id"`
				}
				if json.Unmarshal([]byte(w), &req) == nil && req.RequestID != "" && !answered[req.RequestID] {
					answered[req.RequestID] = true
					tr.sendMessage(&types.SystemMessage{
						Type:     "control_response",
						Response: map[string]interface{}{"subtype": "success", "request_id": req.RequestID, "response": map[string]interface{}{}},
					})
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := q.Initialize(ctx)
			done <- err
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatalf("Initialize: %v", err)
		}
	}
	q.mu.Lock()
	n := len(q.hookCallbacks)
	q.mu.Unlock()
	if n != 1 {
		t.Fatalf("registered %d hook callbacks, want 1", n)
	}
}

// SDK MCP servers given in options are served in-process.
func TestSDKMCPServerFromOptionsIsRouted(t *testing.T) {
	server, err := types.NewSDKMCPServer("calc", types.Tool{
		Name:    "add",
		Handler: func(context.Context, map[string]any) (any, error) { return "3", nil },
	})
	if err != nil {
		t.Fatalf("NewSDKMCPServer: %v", err)
	}
	opts := types.NewClaudeAgentOptions().WithMCPServer("calc", server)
	q := NewQuery(context.Background(), newMockTransport(), opts, log.NewLogger(false), true)

	resp, err := q.handleMCPMessage(map[string]interface{}{
		"subtype":     "mcp_message",
		"server_name": "calc",
		"message": map[string]interface{}{
			"jsonrpc": "2.0", "id": 1.0, "method": "tools/call",
			"params": map[string]interface{}{"name": "add", "arguments": map[string]interface{}{}},
		},
	})
	if err != nil {
		t.Fatalf("handleMCPMessage: %v", err)
	}
	mcp, _ := resp["mcp_response"].(map[string]interface{})
	if mcp == nil || mcp["error"] != nil || mcp["result"] == nil {
		t.Fatalf("mcp_response = %v, want a tool result", resp)
	}
}

func TestTypedControlResponses(t *testing.T) {
	q := NewQuery(context.Background(), newMockTransport(), types.NewClaudeAgentOptions(), log.NewLogger(false), true)

	if _, err := q.GetServerInfo(); err == nil {
		t.Fatal("GetServerInfo before Initialize should fail")
	}
	q.initMu.Lock()
	q.initialized = true
	q.initializeResult = map[string]interface{}{
		"commands":     []interface{}{map[string]interface{}{"name": "compact", "description": "Compact"}},
		"output_style": "default",
		"models":       []interface{}{"x"},
	}
	q.initMu.Unlock()
	info, err := q.GetServerInfo()
	if err != nil {
		t.Fatalf("GetServerInfo: %v", err)
	}
	if len(info.Commands) != 1 || info.Commands[0].Name != "compact" || info.OutputStyle != "default" || info.Raw["models"] == nil {
		t.Fatalf("ServerInfo = %+v", info)
	}

	status, err := decodeResponse[types.McpStatusResponse](map[string]interface{}{
		"mcpServers": []interface{}{map[string]interface{}{"name": "calc", "status": "connected"}},
	}, "MCP status")
	if err != nil || len(status.Servers) != 1 || status.Servers[0].Status != types.McpConnectionConnected {
		t.Fatalf("McpStatusResponse = %+v, %v", status, err)
	}
}
