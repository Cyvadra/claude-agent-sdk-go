package claude

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

func connectFake(t *testing.T, mode string) *Client {
	t.Helper()
	client, err := NewClient(context.Background(), fakeCLIOptions(t, mode))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Close(closeCtx)
	})
	return client
}

// roundTrip sends a prompt and waits for the result.
func roundTrip(t *testing.T, client *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Query(ctx, "hello"); err != nil {
		t.Fatalf("Query: %v", err)
	}
	for msg := range client.ReceiveResponse(ctx) {
		if _, ok := msg.(*types.ResultMessage); ok {
			return
		}
	}
	t.Fatal("response stream ended without a ResultMessage")
}

// The ctx passed to Connect bounds setup only; the session must outlive it.
func TestClient_SessionOutlivesConnectContext(t *testing.T) {
	client, err := NewClient(context.Background(), fakeCLIOptions(t, "normal"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close(context.Background()) }()

	connectCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := client.Connect(connectCtx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	cancel()
	time.Sleep(100 * time.Millisecond)

	roundTrip(t, client)
	roundTrip(t, client)
}

func TestClient_ConnectAfterClose(t *testing.T) {
	client := connectFake(t, "normal")
	if err := client.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := client.Connect(context.Background())
	if !errors.Is(err, types.ErrClientClosed) {
		t.Fatalf("Connect after Close = %v, want ErrClientClosed", err)
	}
	if err := client.Interrupt(context.Background()); !errors.Is(err, types.ErrClientClosed) {
		t.Fatalf("Interrupt after Close = %v, want ErrClientClosed", err)
	}
	if client.IsConnected() {
		t.Fatal("IsConnected after Close")
	}
}

func TestClient_NotConnectedErrors(t *testing.T) {
	client, err := NewClient(context.Background(), fakeCLIOptions(t, "normal"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close(context.Background()) }()

	for name, call := range map[string]func() error{
		"Query":     func() error { return client.Query(context.Background(), "x") },
		"SetModel":  func() error { return client.SetModel(context.Background(), "m") },
		"Interrupt": func() error { return client.Interrupt(context.Background()) },
	} {
		err := call()
		if !errors.Is(err, types.ErrNotConnected) || !types.IsCLIConnectionError(err) {
			t.Errorf("%s before Connect = %v, want CLIConnectionError wrapping ErrNotConnected", name, err)
		}
	}
}

// Control calls racing with Close must not race on client state (run with -race).
func TestClient_ConcurrentControlAndClose(t *testing.T) {
	client := connectFake(t, "normal")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for j := 0; j < 20; j++ {
				_ = client.SetModel(ctx, "m")
				_ = client.IsConnected()
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	_ = client.Close(context.Background())
	wg.Wait()
}

// Only one ReceiveResponse stream may be active.
func TestClient_SecondReceiverGetsClosedChannel(t *testing.T) {
	client := connectFake(t, "normal")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	first := client.ReceiveResponse(ctx)
	second := client.ReceiveResponse(ctx)
	select {
	case _, ok := <-second:
		if ok {
			t.Fatal("second concurrent ReceiveResponse delivered a message")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second concurrent ReceiveResponse channel was not closed")
	}
	cancel()
	for range first {
	}
}
