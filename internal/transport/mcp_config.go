package transport

import (
	"encoding/json"
	"fmt"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// ResolveMcpServers splits ClaudeAgentOptions.McpServers into the value for
// the CLI's --mcp-config flag and the in-process SDK servers the SDK must
// answer itself.
//
// Accepted forms:
//   - nil: no MCP configuration ("" is returned).
//   - string: a config file path or JSON document, passed to the CLI as is.
//   - map[string]interface{} or map[string]types.MCPServer: servers by name.
//     A value implementing types.MCPServer (such as *types.SDKMCPServer), or
//     a McpSdkServerConfig carrying one, is an in-process server: the CLI is
//     given {"type":"sdk","name":<name>} and its JSON-RPC traffic is routed
//     back to the SDK. Any other value (a McpStdioServerConfig, a plain map,
//     ...) is passed through.
//
// Map forms are sent as {"mcpServers": {...}}, the shape the CLI expects.
func ResolveMcpServers(v interface{}) (cliArg string, sdk map[string]types.MCPServer, err error) {
	var servers map[string]interface{}
	switch m := v.(type) {
	case nil:
		return "", nil, nil
	case string:
		return m, nil, nil
	case map[string]interface{}:
		servers = m
	case map[string]types.MCPServer:
		servers = make(map[string]interface{}, len(m))
		for k, s := range m {
			servers[k] = s
		}
	default:
		return "", nil, types.NewValidationError(fmt.Sprintf("unsupported McpServers type %T: use a map of server configs or a config path", v))
	}

	cli := make(map[string]interface{}, len(servers))
	for name, cfg := range servers {
		if server := sdkServer(cfg); server != nil {
			if sdk == nil {
				sdk = make(map[string]types.MCPServer)
			}
			sdk[name] = server
			cli[name] = map[string]interface{}{"type": "sdk", "name": name}
			continue
		}
		cli[name] = cfg
	}

	data, err := json.Marshal(map[string]interface{}{"mcpServers": cli})
	if err != nil {
		return "", nil, types.NewValidationErrorWithCause("failed to encode MCP server config", err)
	}
	return string(data), sdk, nil
}

// sdkServer returns the in-process server cfg stands for, or nil.
func sdkServer(cfg interface{}) types.MCPServer {
	switch c := cfg.(type) {
	case types.MCPServer:
		return c
	case types.McpSdkServerConfig:
		return c.Instance
	case *types.McpSdkServerConfig:
		if c != nil {
			return c.Instance
		}
	}
	return nil
}
