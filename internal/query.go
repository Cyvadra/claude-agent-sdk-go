package internal

import (
	"context"
	"sync"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/internal/transport"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// Query manages bidirectional control message handling.
// It orchestrates message routing between the transport and application callbacks,
// handling permissions, hooks, and MCP message routing.
type Query struct {
	// Transport and lifecycle
	transport transport.Transport
	ctx       context.Context
	cancel    context.CancelFunc
	logger    *log.Logger

	// Request tracking
	mu                 sync.Mutex
	requestMap         map[string]chan responseResult
	requestsClosed     error // set once the message loop ended; new requests fail with it
	nextRequestID      int64
	hookCallbacks      map[string]types.HookCallbackFunc
	nextHookCallbackID int64

	// Callbacks
	canUseTool types.CanUseToolFunc
	hooks      map[types.HookEvent][]types.HookMatcher
	mcpServers map[string]types.MCPServer

	// Agent definitions (sent via initialize control protocol)
	agents map[string]types.AgentDefinition

	// excludeDynamicSections comes from a SystemPromptPreset and is sent via
	// initialize; nil leaves the CLI default.
	excludeDynamicSections *bool

	// Message handling
	messagesChan    chan types.Message
	messagesOnce    sync.Once // closes messagesChan exactly once
	stopChan        chan struct{}
	readLoopDone    chan struct{}
	started         bool
	isStreamingMode bool

	// initMu serializes Initialize; initialized and initializeResult are
	// only touched under it.
	initMu           sync.Mutex
	initialized      bool
	initializeResult map[string]any

	// handlers tracks control-request handler goroutines (user callbacks),
	// so Stop can wait for them.
	handlers sync.WaitGroup

	// run tracks when the CLI is done with the run, so stdin can be closed.
	run *runTracker

	// mirror buffers and flushes transcript_mirror frames to an external SessionStore.
	mirror *sessionMirror
}

// responseResult wraps the response or error from a control request.
type responseResult struct {
	response map[string]any
	err      error
}

// NewQuery creates a new Query handler.
func NewQuery(ctx context.Context, tr transport.Transport, opts *types.ClaudeAgentOptions, logger *log.Logger, isStreamingMode bool) *Query {
	queryCtx, cancel := context.WithCancel(ctx)

	q := &Query{
		transport:       tr,
		ctx:             queryCtx,
		cancel:          cancel,
		logger:          logger,
		requestMap:      make(map[string]chan responseResult),
		hookCallbacks:   make(map[string]types.HookCallbackFunc),
		messagesChan:    make(chan types.Message, 100),
		stopChan:        make(chan struct{}),
		readLoopDone:    make(chan struct{}),
		isStreamingMode: isStreamingMode,
		mcpServers:      make(map[string]types.MCPServer),
	}

	var optionsEnv map[string]string
	if opts != nil {
		q.canUseTool = opts.CanUseTool
		q.hooks = opts.Hooks
		q.agents = opts.Agents
		q.excludeDynamicSections = presetExcludeDynamicSections(opts.SystemPrompt)
		optionsEnv = opts.Env

		// Wire external SessionStore mirroring unless the store is already the
		// subprocess's native CLAUDE_CONFIG_DIR (which the CLI writes directly).
		// The same decision drives the transport's --session-mirror flag.
		if transport.NeedsSessionMirror(opts) {
			q.mirror = newSessionMirror(opts.SessionStore, opts.SessionStoreFlush, q.emitMirrorError)
		}
	}
	q.run = newRunTracker(q.canUseTool != nil || len(q.hooks) > 0, RunEndCeiling(optionsEnv))

	// In-process SDK MCP servers: the CLI sends their JSON-RPC traffic back
	// as mcp_message control requests. NewSetup already rejected an invalid
	// McpServers value.
	if opts != nil {
		if _, sdkServers, err := transport.ResolveMcpServers(opts.McpServers); err == nil {
			for name, server := range sdkServers {
				q.AddMCPServer(name, server)
			}
		}
	}

	return q
}

// presetExcludeDynamicSections returns the ExcludeDynamicSections flag of a
// SystemPromptPreset (by value or pointer), or nil for any other system prompt.
func presetExcludeDynamicSections(systemPrompt any) *bool {
	switch sp := systemPrompt.(type) {
	case types.SystemPromptPreset:
		return sp.ExcludeDynamicSections
	case *types.SystemPromptPreset:
		if sp != nil {
			return sp.ExcludeDynamicSections
		}
	}
	return nil
}

// Start begins the control message handling loop.
func (q *Query) Start(ctx context.Context) error {
	q.mu.Lock()
	if q.started {
		q.mu.Unlock()
		return types.NewControlProtocolError("query already started")
	}
	q.started = true
	q.mu.Unlock()

	// Start message reading loop
	go q.messageLoop()

	return nil
}

// Stop gracefully stops the query handler.
func (q *Query) Stop(ctx context.Context) error {
	// Signal stop
	select {
	case <-q.stopChan:
		// Already stopped
		return nil
	default:
		close(q.stopChan)
	}

	// Cancel context to stop all operations
	q.cancel()

	// Wait for read loop to complete
	select {
	case <-q.readLoopDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	// messageLoop closed the channel on its way out, so this is normally a no-op.
	q.closeMessages()

	// Wait for control-request handlers (user callbacks) still running. They
	// see q.ctx cancelled; their responses can no longer be delivered.
	handlersDone := make(chan struct{})
	go func() {
		q.handlers.Wait()
		close(handlersDone)
	}()
	select {
	case <-handlersDone:
	case <-ctx.Done():
		return ctx.Err()
	}

	return nil
}

// Messages returns the channel of normal (non-control) messages. It is closed
// when the message loop ends.
func (q *Query) Messages() <-chan types.Message {
	return q.messagesChan
}

// closeMessages closes the consumer channel exactly once.
func (q *Query) closeMessages() {
	q.messagesOnce.Do(func() { close(q.messagesChan) })
}

// messageLoop reads messages from transport and routes them.
func (q *Query) messageLoop() {
	defer close(q.readLoopDone)
	// Close the consumer channel however the loop ends, including when the CLI
	// exits on its own. Only Stop used to close it, so after a CLI crash
	// ReceiveResponse blocked forever and a consumer had no way to notice the
	// CLI was gone. routeMessage, the channel's only sender, runs on this
	// goroutine, so nothing can send after the close.
	defer q.closeMessages()
	// Flush any buffered session store entries before closing messagesChan so
	// mirror errors can still be delivered to the consumer.
	defer q.flushMirror()
	// Nothing can wait on the run once the reader is gone.
	defer q.run.finish()
	// No control response can arrive any more: fail everyone still waiting.
	defer q.failPending()

	messages := q.transport.ReadMessages(q.ctx)
	q.logger.Debug("Message routing loop started")

	for {
		select {
		case <-q.ctx.Done():
			q.logger.Debug("Message loop stopped: context cancelled")
			return
		case <-q.stopChan:
			q.logger.Debug("Message loop stopped: stop signal received")
			return
		case msg, ok := <-messages:
			if !ok {
				q.logger.Debug("Message loop stopped: transport channel closed")
				// Channel closed - transport has stopped
				return
			}

			if err := q.routeMessage(msg); err != nil {
				if q.ctx.Err() != nil {
					return
				}
				q.logger.Warning("Message routing error: %v", err)
				q.emitNonBlocking(&types.ProtocolErrorMessage{Type: "protocol_error", Error: err.Error()})
			}
		}
	}
}

// routeMessage routes a message to the appropriate handler.
func (q *Query) routeMessage(msg types.Message) error {
	// Check message type
	msgType := msg.GetMessageType()

	// Handle control responses
	if msgType == "control_response" {
		if sysMsg, ok := msg.(*types.SystemMessage); ok {
			return q.handleControlResponse(sysMsg)
		}
		return types.NewControlProtocolError("invalid control_response message type")
	}

	// Handle control requests
	if msgType == "control_request" {
		q.logger.Debug("Handling control request from CLI")
		if sysMsg, ok := msg.(*types.SystemMessage); ok {
			// Handlers run user callbacks, so they must not block the reader.
			// Add happens only on this goroutine, before Stop's Wait.
			q.handlers.Add(1)
			go func() {
				defer q.handlers.Done()
				q.handleControlRequest(sysMsg)
			}()
			return nil
		}
		return types.NewControlProtocolError("invalid control_request message type")
	}

	// Intercept transcript_mirror frames for external SessionStore persistence.
	// The CLI sends them as system messages with subtype "transcript_mirror".
	if sysMsg, ok := msg.(*types.SystemMessage); ok &&
		sysMsg.Type == "system" && sysMsg.Subtype == "transcript_mirror" {
		if q.mirror != nil {
			if key, entries, valid := parseTranscriptMirrorFrame(sysMsg); valid {
				q.mirror.Enqueue(key, entries)
			} else {
				q.logger.Debug("Dropping transcript_mirror frame without a resolvable session key")
			}
		}
		return nil
	}

	// Flush batched session store entries at turn boundaries
	if _, isResult := msg.(*types.ResultMessage); isResult && q.mirror != nil {
		q.mirror.Flush()
	}

	// Regular message - track the run, then send to consumer
	if q.run.observe(msg) {
		return nil
	}
	select {
	case q.messagesChan <- msg:
		return nil
	case <-q.ctx.Done():
		return q.ctx.Err()
	}
}

// flushMirror stops the mirror and flushes any buffered session store entries.
func (q *Query) flushMirror() {
	if q.mirror != nil {
		q.mirror.Close()
	}
}

// emitMirrorError delivers a MirrorErrorMessage to the consumer channel.
func (q *Query) emitMirrorError(errMsg *types.MirrorErrorMessage) {
	q.emitNonBlocking(errMsg)
}

// emitNonBlocking delivers a diagnostic message to the consumer channel
// without waiting. It runs on the reader goroutine and from the deferred
// shutdown flush, so waiting for a consumer would stall the loop when the
// caller has already stopped reading.
func (q *Query) emitNonBlocking(msg types.Message) {
	select {
	case q.messagesChan <- msg:
	default:
		q.logger.Warning("Dropping %s message: message channel full", msg.GetMessageType())
	}
}

// AddMCPServer adds an MCP server for handling MCP messages.
func (q *Query) AddMCPServer(name string, server types.MCPServer) {
	q.mu.Lock()
	q.mcpServers[name] = server
	q.mu.Unlock()

	// An SDK MCP server answers the CLI over stdin.
	q.run.mu.Lock()
	q.run.bidirectional = true
	q.run.mu.Unlock()
}
