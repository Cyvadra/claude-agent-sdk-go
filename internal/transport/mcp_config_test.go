package transport

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

func testSDKServer(t *testing.T) *types.SDKMCPServer {
	t.Helper()
	server, err := types.NewSDKMCPServer("calc", types.Tool{
		Name:    "add",
		Handler: func(context.Context, map[string]any) (any, error) { return "3", nil },
	})
	if err != nil {
		t.Fatalf("NewSDKMCPServer: %v", err)
	}
	return server
}

func TestResolveMcpServers(t *testing.T) {
	server := testSDKServer(t)
	stdio := types.McpStdioServerConfig{Command: "npx", Args: []string{"srv"}}

	arg, sdk, err := ResolveMcpServers(map[string]interface{}{
		"calc":    server,
		"wrapped": &types.McpSdkServerConfig{Type: "sdk", Name: "wrapped", Instance: server},
		"ext":     stdio,
	})
	if err != nil {
		t.Fatalf("ResolveMcpServers: %v", err)
	}
	if len(sdk) != 2 || sdk["calc"] != server || sdk["wrapped"] != server {
		t.Fatalf("sdk servers = %v, want calc and wrapped", sdk)
	}

	var cfg struct {
		McpServers map[string]map[string]interface{} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(arg), &cfg); err != nil {
		t.Fatalf("--mcp-config is not JSON: %v (%s)", err, arg)
	}
	if got := cfg.McpServers["calc"]; got["type"] != "sdk" || got["name"] != "calc" || len(got) != 2 {
		t.Errorf("calc stub = %v, want {type:sdk,name:calc}", got)
	}
	if got := cfg.McpServers["wrapped"]; got["type"] != "sdk" || got["name"] != "wrapped" {
		t.Errorf("wrapped stub = %v", got)
	}
	if got := cfg.McpServers["ext"]; got["command"] != "npx" {
		t.Errorf("external config not passed through: %v", got)
	}
}

func TestResolveMcpServersPathAndInvalid(t *testing.T) {
	arg, sdk, err := ResolveMcpServers("/etc/mcp.json")
	if err != nil || arg != "/etc/mcp.json" || sdk != nil {
		t.Fatalf("path form = %q, %v, %v; want the path verbatim", arg, sdk, err)
	}
	if arg, _, err := ResolveMcpServers(nil); err != nil || arg != "" {
		t.Fatalf("nil form = %q, %v", arg, err)
	}
	if _, _, err := ResolveMcpServers(42); !types.IsValidationError(err) {
		t.Fatalf("invalid form err = %v, want ValidationError", err)
	}
}

func TestMcpConfigArg(t *testing.T) {
	opts := types.NewClaudeAgentOptions().WithMCPServer("calc", testSDKServer(t))
	tr := NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "", opts)
	args := tr.buildCommandArgs()
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) {
			if args[i+1] != `{"mcpServers":{"calc":{"name":"calc","type":"sdk"}}}` {
				t.Fatalf("--mcp-config = %s", args[i+1])
			}
			return
		}
	}
	t.Fatalf("no --mcp-config in %v", args)
}
