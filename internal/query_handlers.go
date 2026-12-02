package internal

import (
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// handleControlRequest handles an incoming control request from CLI.
func (q *Query) handleControlRequest(msg *types.SystemMessage) {
	requestID := msg.RequestID
	if requestID == "" {
		// The CLI always sends one; generate one so the reply is well-formed.
		requestID = fmt.Sprintf("cli-request-%d", atomic.AddInt64(&q.nextRequestID, 1))
	}

	requestData := msg.Request
	if requestData == nil {
		q.logger.Error("Control request %s has no request body", requestID)
		q.sendErrorResponse(requestID, "invalid control request format")
		return
	}

	subtype, _ := requestData["subtype"].(string)
	q.logger.Debug("Handling control request %s: subtype=%s", requestID, subtype)

	var response map[string]any
	var err error
	switch subtype {
	case "can_use_tool":
		response, err = q.handlePermissionRequest(requestData)
	case "hook_callback":
		response, err = q.handleHookCallback(requestData)
	case "mcp_message":
		response, err = q.handleMCPMessage(requestData)
	default:
		// Includes CLI-to-SDK interrupt/set_permission_mode, which the SDK
		// does not implement: say so instead of acknowledging a no-op.
		err = types.NewControlProtocolError("unsupported control request subtype: " + subtype)
	}

	if err != nil {
		q.logger.Warning("Control request %s (%s) failed: %v", requestID, subtype, err)
		q.sendErrorResponse(requestID, err.Error())
		return
	}
	q.sendSuccessResponse(requestID, response)
}

// optionalString returns a pointer to m[key] when it is a non-empty string.
func optionalString(m map[string]any, key string) *string {
	if v, ok := m[key].(string); ok && v != "" {
		return &v
	}
	return nil
}

// handlePermissionRequest handles a permission request for tool use.
func (q *Query) handlePermissionRequest(requestData map[string]any) (map[string]any, error) {
	if q.canUseTool == nil {
		return nil, types.NewControlProtocolError("canUseTool callback is not provided")
	}

	toolName, _ := requestData["tool_name"].(string)
	input, _ := requestData["input"].(map[string]any)
	if toolName == "" || input == nil {
		return nil, types.NewControlProtocolError("missing tool_name or input in permission request")
	}

	permCtx := types.ToolPermissionContext{
		ToolUseID:      optionalString(requestData, "tool_use_id"),
		AgentID:        optionalString(requestData, "agent_id"),
		BlockedPath:    optionalString(requestData, "blocked_path"),
		DecisionReason: optionalString(requestData, "decision_reason"),
	}
	if raw, ok := requestData["permission_suggestions"]; ok && raw != nil {
		if err := remarshal(raw, &permCtx.Suggestions); err != nil {
			q.logger.Warning("Ignoring malformed permission_suggestions for %s: %v", toolName, err)
			permCtx.Suggestions = nil
		}
	}

	result, err := q.canUseTool(q.ctx, toolName, input, permCtx)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, types.NewControlProtocolError("permission callback returned a nil result")
	}
	return result.ControlResponse(input), nil
}

// remarshal converts a decoded JSON value into out via a JSON round trip.
func remarshal(in any, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

// handleHookCallback handles a hook callback request.
func (q *Query) handleHookCallback(requestData map[string]any) (map[string]any, error) {
	callbackID, _ := requestData["callback_id"].(string)
	if callbackID == "" {
		return nil, types.NewControlProtocolError("missing callback_id in hook callback request")
	}
	input, _ := requestData["input"].(map[string]any)
	toolUseID := optionalString(requestData, "tool_use_id")

	q.mu.Lock()
	callback, exists := q.hookCallbacks[callbackID]
	q.mu.Unlock()
	if !exists {
		return nil, types.NewControlProtocolError("no hook callback found for ID: " + callbackID)
	}

	output, err := callback(q.ctx, input, toolUseID, types.HookContext{})
	if err != nil {
		return nil, err
	}
	response := map[string]any{}
	if output != nil {
		if err := remarshal(output, &response); err != nil {
			return nil, types.NewControlProtocolErrorWithCause("failed to encode hook output", err)
		}
	}
	return response, nil
}

// handleMCPMessage handles an MCP message request.
func (q *Query) handleMCPMessage(requestData map[string]any) (map[string]any, error) {
	serverName, _ := requestData["server_name"].(string)
	message, _ := requestData["message"].(map[string]any)

	if serverName == "" || message == nil {
		return nil, types.NewControlProtocolError("missing server_name or message in MCP request")
	}

	// Find MCP server
	q.mu.Lock()
	server, exists := q.mcpServers[serverName]
	q.mu.Unlock()

	if !exists {
		// Return JSONRPC error response
		messageID := message["id"]
		return map[string]any{
			"mcp_response": map[string]any{
				"jsonrpc": "2.0",
				"id":      messageID,
				"error": map[string]any{
					"code":    -32601,
					"message": fmt.Sprintf("Server '%s' not found", serverName),
				},
			},
		}, nil
	}

	// Route message to MCP server
	mcpResponse, err := server.HandleMessage(q.ctx, message)
	if err != nil {
		// Return JSONRPC error response
		messageID := message["id"]
		return map[string]any{
			"mcp_response": map[string]any{
				"jsonrpc": "2.0",
				"id":      messageID,
				"error": map[string]any{
					"code":    -32603,
					"message": err.Error(),
				},
			},
		}, nil
	}

	return map[string]any{
		"mcp_response": mcpResponse,
	}, nil
}
