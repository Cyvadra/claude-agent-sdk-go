package claude

import (
	"context"
	"sync"

	"github.com/schlunsen/claude-agent-sdk-go/internal"
	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/internal/transport"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// Client provides bidirectional communication with Claude Code CLI for interactive sessions.
//
// Unlike the Query function which is designed for one-shot interactions, Client maintains
// a persistent connection and supports multiple query/response cycles, permission callbacks,
// hooks, and full control protocol features.
//
// Lifecycle:
//  1. Create client with NewClient()
//  2. Connect with Connect()
//  3. Send queries with Query()
//  4. Receive responses with ReceiveResponse()
//  5. Repeat steps 3-4 as needed
//  6. Clean up with Close()
//
// Example usage:
//
//	ctx := context.Background()
//	opts := types.NewClaudeAgentOptions().
//	    WithModel("claude-3-5-sonnet-latest").
//	    WithPermissionMode(types.PermissionModeAcceptEdits)
//
//	client, err := NewClient(ctx, opts)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer client.Close(ctx)
//
//	// Connect to Claude
//	if err := client.Connect(ctx); err != nil {
//	    log.Fatal(err)
//	}
//
//	// First query
//	if err := client.Query(ctx, "List files in current directory"); err != nil {
//	    log.Fatal(err)
//	}
//
//	for msg := range client.ReceiveResponse(ctx) {
//	    // Process messages
//	}
//
//	// Second query in same session
//	if err := client.Query(ctx, "Create a new file"); err != nil {
//	    log.Fatal(err)
//	}
//
//	for msg := range client.ReceiveResponse(ctx) {
//	    // Process messages
//	}
//
// Thread Safety:
//
// Client is safe for concurrent use: control methods such as Interrupt or
// SetModel may be called from another goroutine while a response is being
// received. Only one ReceiveResponse stream may be active at a time.
//
// Lifetime:
//
// The ctx given to NewClient bounds the whole session: cancelling it ends the
// CLI process. The ctx given to Connect only bounds connection setup, so a
// timeout there does not limit how long the session lives.
type Client struct {
	options   *types.ClaudeAgentOptions
	transport transport.Transport
	logger    *log.Logger

	mu        sync.Mutex
	state     clientState
	query     *internal.Query
	receiving bool // a ReceiveResponse stream is active

	// ctx is the session lifetime; Close cancels it.
	ctx    context.Context
	cancel context.CancelFunc
}

// clientState is the lifecycle state of a Client.
type clientState int

const (
	stateNew clientState = iota
	stateConnecting
	stateConnected
	stateClosed
)

// NewClient creates a new interactive client with the given options.
//
// This does not establish a connection; you must call Connect() before sending queries.
//
// Parameters:
//   - ctx: Parent context for the client lifecycle
//   - options: Configuration options (nil uses defaults)
//
// Returns:
//   - A new Client instance
//   - An error if the CLI cannot be found or options are invalid
func NewClient(ctx context.Context, options *types.ClaudeAgentOptions) (*Client, error) {
	setup, err := internal.NewSetup(options)
	if err != nil {
		return nil, err
	}

	clientCtx, cancel := context.WithCancel(ctx)
	return &Client{
		options:   setup.Options,
		transport: setup.Transport,
		logger:    setup.Logger,
		ctx:       clientCtx,
		cancel:    cancel,
	}, nil
}

// Connect establishes a connection to Claude Code CLI in streaming mode.
//
// This must be called before sending any queries. The connection uses streaming mode
// which enables full control protocol support including permissions, hooks, and
// bidirectional communication.
//
// Returns an error if:
//   - Already connected
//   - CLI subprocess fails to start
//   - Initialization fails
//
// Example:
//
//	if err := client.Connect(ctx); err != nil {
//	    if types.IsCLIConnectionError(err) {
//	        log.Fatal("Failed to connect:", err)
//	    }
//	    log.Fatal(err)
//	}
func (c *Client) Connect(ctx context.Context) error {
	c.mu.Lock()
	switch c.state {
	case stateClosed:
		c.mu.Unlock()
		return types.NewCLIConnectionErrorWithCause("cannot connect", types.ErrClientClosed)
	case stateConnecting, stateConnected:
		c.mu.Unlock()
		return types.NewControlProtocolError("client already connected")
	}
	c.state = stateConnecting
	c.mu.Unlock()

	// Setup is bounded by the caller's ctx and aborted by Close.
	startCtx, stopStart := context.WithCancel(ctx)
	defer stopStart()
	stopAfter := context.AfterFunc(c.ctx, stopStart)
	defer stopAfter()

	q, err := c.start(startCtx)
	if err != nil {
		c.mu.Lock()
		c.state = stateClosed
		c.mu.Unlock()
		c.cancel()
		if c.ctx.Err() != nil && ctx.Err() == nil {
			// Close (or the NewClient ctx) interrupted the connect.
			return types.NewCLIConnectionErrorWithCause("connect aborted", types.ErrClientClosed)
		}
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != stateConnecting {
		// Close ran while we were starting; it could not see the query yet.
		_ = c.shutdown(ctx, q)
		return types.NewCLIConnectionErrorWithCause("connect aborted", types.ErrClientClosed)
	}
	c.query = q
	c.state = stateConnected
	c.logger.Info("Successfully connected to Claude")
	return nil
}

// start launches the CLI and runs the control protocol handshake. On failure
// everything it started is torn down again.
func (c *Client) start(ctx context.Context) (*internal.Query, error) {
	c.logger.Info("Connecting to Claude CLI...")

	if err := c.transport.Connect(ctx); err != nil {
		c.logger.Error("Failed to connect transport: %v", err)
		return nil, types.NewCLIConnectionErrorWithCause("failed to connect to Claude CLI", err)
	}

	// The stderr reader may already have seen a fatal startup error (for
	// example an unknown --resume session).
	if err := c.transport.GetError(); err != nil {
		c.logger.Error("Transport error detected during connection: %v", err)
		_ = c.transport.Close(ctx)
		return nil, err
	}

	// The query lives as long as the client, not as long as this call.
	q := internal.NewQuery(c.ctx, c.transport, c.options, c.logger, true)
	if err := q.Start(ctx); err != nil {
		c.logger.Error("Failed to start message processing: %v", err)
		_ = c.shutdown(ctx, q)
		return nil, err
	}

	if _, err := q.Initialize(ctx); err != nil {
		if ctx.Err() != nil {
			c.logger.Info("Connection cancelled during control protocol initialization")
		} else {
			c.logger.Error("Failed to initialize control protocol: %v", err)
		}
		_ = c.shutdown(ctx, q)
		return nil, types.NewControlProtocolErrorWithCause("failed to initialize control protocol", err)
	}
	return q, nil
}

// shutdown stops q (if any) and closes the transport, returning the first error.
func (c *Client) shutdown(ctx context.Context, q *internal.Query) error {
	var first error
	if q != nil {
		if err := q.Stop(ctx); err != nil {
			c.logger.Warning("Error stopping query handler: %v", err)
			first = err
		}
	}
	if err := c.transport.Close(ctx); err != nil {
		c.logger.Warning("Error closing transport: %v", err)
		if first == nil {
			first = err
		}
	}
	return first
}

// activeQuery returns the query of a connected client.
func (c *Client) activeQuery() (*internal.Query, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case stateConnected:
		return c.query, nil
	case stateClosed:
		return nil, types.NewCLIConnectionErrorWithCause("client unavailable", types.ErrClientClosed)
	default:
		return nil, types.NewCLIConnectionErrorWithCause("client unavailable", types.ErrNotConnected)
	}
}

// Query sends a prompt to Claude in the current session.
//
// This returns immediately after sending the prompt. Use ReceiveResponse() to
// get the response messages.
//
// Multiple calls to Query() can be made in sequence to have a multi-turn conversation.
// Each query/response cycle should be completed before sending the next query.
//
// Parameters:
//   - ctx: Context for cancellation
//   - prompt: The text prompt to send
//
// Returns an error if:
//   - Not connected (call Connect() first)
//   - Write to CLI fails
//   - Context is cancelled
//
// Example:
//
//	if err := client.Query(ctx, "What files are in this directory?"); err != nil {
//	    log.Fatal(err)
//	}
//
//	// Now receive the response
//	for msg := range client.ReceiveResponse(ctx) {
//	    // Process messages
//	}
func (c *Client) Query(ctx context.Context, prompt string) error {
	if _, err := c.activeQuery(); err != nil {
		return err
	}
	if prompt == "" {
		return types.NewValidationError("prompt cannot be empty")
	}
	return c.send(ctx, prompt)
}

// QueryWithContent sends a structured content query (text + images) to Claude.
//
// This method allows sending messages with mixed content types (text and images),
// following the Claude API's content block format. Unlike Query() which only accepts
// plain text, this method accepts an array of content blocks.
//
// Content blocks can be:
//   - Text blocks: map[string]interface{}{"type": "text", "text": "..."}
//   - Image blocks: map[string]interface{}{"type": "image", "source": {...}}
//
// Example usage:
//
//	content := []interface{}{
//	    map[string]interface{}{
//	        "type": "text",
//	        "text": "What's in this image?",
//	    },
//	    map[string]interface{}{
//	        "type": "image",
//	        "source": map[string]interface{}{
//	            "type":       "base64",
//	            "media_type": "image/png",
//	            "data":       "iVBORw0KG...",
//	        },
//	    },
//	}
//
//	if err := client.QueryWithContent(ctx, content); err != nil {
//	    log.Fatal(err)
//	}
//
//	for msg := range client.ReceiveResponse(ctx) {
//	    // Process messages
//	}
func (c *Client) QueryWithContent(ctx context.Context, content any) error {
	if content == nil {
		return types.NewValidationError("content cannot be nil")
	}
	return c.send(ctx, content)
}

// send writes one user turn with the given content to the CLI.
func (c *Client) send(ctx context.Context, content any) error {
	if _, err := c.activeQuery(); err != nil {
		return err
	}
	data, err := internal.EncodeUserMessage(content, "", c.options.VerbatimPrompts)
	if err != nil {
		return err
	}
	return c.transport.Write(ctx, string(data))
}

// ReceiveResponse returns a channel of response messages from Claude.
//
// This should be called after Query() to receive the response. The channel will
// receive messages until a ResultMessage is received, then it will be closed.
//
// The channel yields:
//   - UserMessage: Messages from the user (echoed back)
//   - AssistantMessage: Claude's text responses and tool uses
//   - SystemMessage: System notifications and control messages
//   - ResultMessage: Final result with cost/usage info (last message)
//
// The channel is closed when:
//   - A ResultMessage is received
//   - An error occurs
//   - The context is cancelled
//
// Example:
//
//	for msg := range client.ReceiveResponse(ctx) {
//	    switch m := msg.(type) {
//	    case *types.AssistantMessage:
//	        for _, block := range m.Content {
//	            if tb, ok := block.(*types.TextBlock); ok {
//	                fmt.Println("Claude:", tb.Text)
//	            }
//	        }
//	    case *types.ResultMessage:
//	        fmt.Printf("Done. Cost: $%.4f\n", *m.TotalCostUSD)
//	    }
//	}
func (c *Client) ReceiveResponse(ctx context.Context) <-chan types.Message {
	outputChan := make(chan types.Message, 10)

	q, err := c.activeQuery()
	if err != nil {
		close(outputChan)
		return outputChan
	}
	c.mu.Lock()
	if c.receiving {
		c.mu.Unlock()
		c.logger.Warning("ReceiveResponse called while another response stream is active; returning a closed channel")
		close(outputChan)
		return outputChan
	}
	c.receiving = true
	c.mu.Unlock()

	messagesChan := q.Messages()
	go func() {
		defer close(outputChan)
		defer func() {
			c.mu.Lock()
			c.receiving = false
			c.mu.Unlock()
		}()

		for {
			select {
			case <-ctx.Done():
				return
			case msg, ok := <-messagesChan:
				if !ok {
					return
				}
				select {
				case outputChan <- msg:
				case <-ctx.Done():
					return
				}
				if _, isResult := msg.(*types.ResultMessage); isResult {
					return
				}
			}
		}
	}()

	return outputChan
}

// Close gracefully terminates the Claude session and cleans up resources.
//
// This should be called when you're done with the client, typically using defer:
//
//	client, err := NewClient(ctx, opts)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer client.Close(ctx)
//
// After Close() is called, the client cannot be reused. Create a new client if needed.
//
// Returns an error if cleanup fails, but the client is marked as disconnected regardless.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	prev := c.state
	q := c.query
	c.state = stateClosed
	c.query = nil
	c.mu.Unlock()

	// Cancelling the lifetime ctx also aborts a Connect in progress, which
	// then cleans up after itself.
	c.cancel()

	if prev != stateConnected {
		return nil
	}

	c.logger.Info("Closing Claude connection...")
	err := c.shutdown(ctx, q)
	c.logger.Debug("Connection closed")
	return err
}

// SetModel changes the AI model during the conversation.
func (c *Client) SetModel(ctx context.Context, model string) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.SetModel(ctx, model)
}

// Interrupt sends an interrupt signal to stop current processing.
func (c *Client) Interrupt(ctx context.Context) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.Interrupt(ctx)
}

// SetPermissionMode changes the permission mode during a conversation.
func (c *Client) SetPermissionMode(ctx context.Context, mode types.PermissionMode) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.SetPermissionMode(ctx, mode)
}

// StopTask stops a running task by its ID.
func (c *Client) StopTask(ctx context.Context, taskID string) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.StopTask(ctx, taskID)
}

// RewindFiles rewinds tracked files to the state at a specific user message.
func (c *Client) RewindFiles(ctx context.Context, userMessageID string) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.RewindFiles(ctx, userMessageID)
}

// ReconnectMcpServer reconnects a disconnected or failed MCP server.
func (c *Client) ReconnectMcpServer(ctx context.Context, serverName string) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.ReconnectMcpServer(ctx, serverName)
}

// ToggleMcpServer enables or disables an MCP server at runtime.
func (c *Client) ToggleMcpServer(ctx context.Context, serverName string, enabled bool) error {
	q, err := c.activeQuery()
	if err != nil {
		return err
	}
	return q.ToggleMcpServer(ctx, serverName, enabled)
}

// GetMcpStatus queries the current MCP server connection status.
func (c *Client) GetMcpStatus(ctx context.Context) (*types.McpStatusResponse, error) {
	q, err := c.activeQuery()
	if err != nil {
		return nil, err
	}
	return q.GetMcpStatus(ctx)
}

// GetServerInfo returns what the CLI reported when the session was set up:
// available slash commands, output styles and more (see ServerInfo.Raw).
func (c *Client) GetServerInfo() (*types.ServerInfo, error) {
	q, err := c.activeQuery()
	if err != nil {
		return nil, err
	}
	return q.GetServerInfo()
}

// GetContextUsage queries the current context window usage by category.
//
// Returns the same data shown by the `/context` command in the CLI,
// including token counts per category, total usage, and detailed
// breakdowns of MCP tools, memory files, and agents.
//
// Returns:
//   - ContextUsageResponse with usage breakdown
//   - An error if the client is not connected or the request fails
//
// Example:
//
//	usage, err := client.GetContextUsage(ctx)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	fmt.Printf("Using %.1f%% of context\n", usage.Percentage)
//	for _, cat := range usage.Categories {
//	    fmt.Printf("  %s: %d tokens\n", cat.Name, cat.Tokens)
//	}
//	if len(usage.MemoryFiles) > 0 {
//	    fmt.Println("Memory files:")
//	    for _, mf := range usage.MemoryFiles {
//	        fmt.Printf("  %s: %v tokens\n", mf["path"], mf["tokens"])
//	    }
//	}
func (c *Client) GetContextUsage(ctx context.Context) (*types.ContextUsageResponse, error) {
	q, err := c.activeQuery()
	if err != nil {
		return nil, err
	}
	return q.GetContextUsage(ctx)
}

// IsConnected returns true if the client is currently connected to Claude.
//
// This can be used to check connection state before calling methods that require
// an active connection.
func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == stateConnected
}
