package internal

import (
	"context"
	"errors"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// Initialize sends initialization control request if in streaming mode.
func (q *Query) Initialize(ctx context.Context) (map[string]any, error) {
	if !q.isStreamingMode {
		return nil, nil
	}

	q.initMu.Lock()
	defer q.initMu.Unlock()
	if q.initialized {
		return q.initializeResult, nil
	}

	q.logger.Debug("Initializing control protocol...")

	request := initializeRequest{
		Subtype:                "initialize",
		ExcludeDynamicSections: q.excludeDynamicSections,
	}
	for event, matchers := range q.hooks {
		if len(matchers) == 0 {
			continue
		}
		configs := make([]hookMatcherConfig, 0, len(matchers))
		for _, matcher := range matchers {
			ids := make([]string, 0, len(matcher.Hooks))
			for _, callback := range matcher.Hooks {
				ids = append(ids, q.registerHookCallback(callback))
			}
			configs = append(configs, hookMatcherConfig{
				Matcher:         matcher.Matcher,
				HookCallbackIDs: ids,
				Timeout:         matcher.Timeout,
			})
		}
		if request.Hooks == nil {
			request.Hooks = make(map[string][]hookMatcherConfig)
		}
		request.Hooks[string(event)] = configs
	}
	// Agents go over the control protocol, as in the Python and TypeScript
	// SDKs; AgentDefinition's JSON tags are the wire format.
	if len(q.agents) > 0 {
		request.Agents = q.agents
	}

	result, err := q.sendControlRequest(ctx, request)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// Cancelled by the caller while connecting; Client.Connect reports it.
			q.logger.Debug("Control protocol initialization cancelled")
		} else {
			q.logger.Error("Control protocol initialization failed: %v", err)
		}
		return nil, types.NewControlProtocolErrorWithCause("initialization failed", err)
	}

	if result == nil {
		result = map[string]any{}
	}
	q.initialized = true
	q.initializeResult = result
	q.logger.Debug("Control protocol initialized successfully")
	return result, nil
}

// initializeRequest is the body of the initialize control request.
type initializeRequest struct {
	Subtype                string                           `json:"subtype"`
	Hooks                  map[string][]hookMatcherConfig   `json:"hooks,omitempty"`
	Agents                 map[string]types.AgentDefinition `json:"agents,omitempty"`
	ExcludeDynamicSections *bool                            `json:"excludeDynamicSections,omitempty"`
}

// hookMatcherConfig registers one HookMatcher's callbacks with the CLI.
type hookMatcherConfig struct {
	Matcher         *string  `json:"matcher,omitempty"`
	HookCallbackIDs []string `json:"hookCallbackIds"`
	Timeout         *float64 `json:"timeout,omitempty"`
}

// SetModel changes the AI model during a conversation.
func (q *Query) SetModel(ctx context.Context, model string) error {
	request := map[string]any{
		"subtype": "set_model",
		"model":   model,
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// Interrupt sends an interrupt signal to stop current processing.
func (q *Query) Interrupt(ctx context.Context) error {
	request := map[string]any{
		"subtype": "interrupt",
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// SetPermissionMode changes the permission mode during a conversation.
func (q *Query) SetPermissionMode(ctx context.Context, mode types.PermissionMode) error {
	request := map[string]any{
		"subtype": "set_permission_mode",
		"mode":    string(mode),
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// StopTask stops a running task by its ID.
func (q *Query) StopTask(ctx context.Context, taskID string) error {
	request := map[string]any{
		"subtype": "stop_task",
		"task_id": taskID,
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// RewindFiles rewinds tracked files to the state at a specific user message.
func (q *Query) RewindFiles(ctx context.Context, userMessageID string) error {
	request := map[string]any{
		"subtype":         "rewind_files",
		"user_message_id": userMessageID,
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// ReconnectMcpServer reconnects a disconnected or failed MCP server.
func (q *Query) ReconnectMcpServer(ctx context.Context, serverName string) error {
	request := map[string]any{
		"subtype":    "mcp_reconnect",
		"serverName": serverName,
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// ToggleMcpServer enables or disables an MCP server at runtime.
func (q *Query) ToggleMcpServer(ctx context.Context, serverName string, enabled bool) error {
	request := map[string]any{
		"subtype":    "mcp_toggle",
		"serverName": serverName,
		"enabled":    enabled,
	}
	_, err := q.sendControlRequest(ctx, request)
	return err
}

// GetMcpStatus queries the current MCP server connection status.
func (q *Query) GetMcpStatus(ctx context.Context) (*types.McpStatusResponse, error) {
	return controlCall[types.McpStatusResponse](ctx, q, map[string]any{"subtype": "mcp_status"}, "MCP status")
}

// GetServerInfo returns what the CLI reported in its initialize response
// (available commands, output styles, models, account, ...). It sends no
// request; it is nil before Initialize.
func (q *Query) GetServerInfo() (*types.ServerInfo, error) {
	q.initMu.Lock()
	result := q.initializeResult
	q.initMu.Unlock()
	if result == nil {
		return nil, types.NewControlProtocolError("server info is not available before initialization")
	}
	info, err := decodeResponse[types.ServerInfo](result, "server info")
	if err != nil {
		return nil, err
	}
	info.Raw = result
	return info, nil
}

// GetContextUsage queries the current context window usage by category,
// the data shown by the CLI's /context command.
func (q *Query) GetContextUsage(ctx context.Context) (*types.ContextUsageResponse, error) {
	return controlCall[types.ContextUsageResponse](ctx, q, map[string]any{"subtype": "get_context_usage"}, "context usage")
}

// controlCall sends a control request and decodes its response into T.
func controlCall[T any](ctx context.Context, q *Query, request any, what string) (*T, error) {
	result, err := q.sendControlRequest(ctx, request)
	if err != nil {
		return nil, err
	}
	return decodeResponse[T](result, what)
}

// decodeResponse decodes a control response body into T.
func decodeResponse[T any](result map[string]any, what string) (*T, error) {
	var out T
	if err := remarshal(result, &out); err != nil {
		return nil, types.NewControlProtocolErrorWithCause("failed to decode "+what+" response", err)
	}
	return &out, nil
}
