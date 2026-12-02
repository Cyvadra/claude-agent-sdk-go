package transport

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

const (
	// SDKVersion is the version identifier for this SDK
	SDKVersion = "0.14.0"

	// SDKReadsSessionStateEnv asks the CLI for session_state_changed frames
	// marked sdk_host_only, which Query reads to tell when a run is over.
	SDKReadsSessionStateEnv = "CLAUDE_CODE_SDK_READS_SESSION_STATE"
)

// SubprocessCLITransport implements Transport using a Claude Code CLI subprocess.
// It manages the subprocess lifecycle, stdin/stdout/stderr pipes, and message streaming.
type SubprocessCLITransport struct {
	cliPath         string
	cwd             string
	env             map[string]string
	logger          *log.Logger
	resumeSessionID string                    // Optional session ID to resume conversation
	options         *types.ClaudeAgentOptions // Options for CLI configuration

	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	ctx    context.Context
	cancel context.CancelFunc

	// Message streaming
	messages chan types.Message

	// Writer for stdin
	writer *JSONLineWriter
	// inputEnded is set once EndInput or Close closed stdin
	inputEnded bool

	// writeSem serializes stdin writes (a 1-slot semaphore, so acquiring it
	// can honor a ctx). It is held for the whole of a write, even one whose
	// caller gave up, so lines never interleave. Close never takes it.
	writeSem chan struct{}

	// closing is closed by Close; the reader then discards output instead of
	// blocking on a consumer that has gone away.
	closing   chan struct{}
	closeOnce sync.Once
	// exited is closed once the process has been reaped; waitErr holds the
	// result of cmd.Wait.
	exited  chan struct{}
	waitErr error

	// mu guards the fields below and the process/pipe fields above. It is
	// never held across blocking I/O.
	mu    sync.Mutex
	err   error
	ready bool
}

// closeGracePeriod is how long Close waits for the CLI to exit on its own
// after stdin is closed (so it can finish writing its transcript) before it
// kills the process. A variable so tests can shorten it.
var closeGracePeriod = 5 * time.Second

// NewSubprocessCLITransport creates a new transport instance.
// The cliPath should point to the claude binary.
// The cwd is the working directory for the subprocess (empty string uses current directory).
// The env map contains additional environment variables to set for the subprocess.
// The logger is used for debug/diagnostic output.
// The resumeSessionID is an optional session ID to resume a previous conversation.
// The options contains configuration for the CLI.
func NewSubprocessCLITransport(cliPath, cwd string, env map[string]string, logger *log.Logger, resumeSessionID string, options *types.ClaudeAgentOptions) *SubprocessCLITransport {
	return &SubprocessCLITransport{
		cliPath:         cliPath,
		cwd:             cwd,
		env:             env,
		logger:          logger,
		resumeSessionID: resumeSessionID,
		options:         options,
		messages:        make(chan types.Message, 10), // Buffered channel for smooth streaming
		writeSem:        make(chan struct{}, 1),
		closing:         make(chan struct{}),
		exited:          make(chan struct{}),
	}
}

// Connect starts the Claude Code CLI subprocess and establishes communication pipes.
// ctx bounds startup only: cancelling it afterwards does not stop the process.
// Use Close to end the process.
func (t *SubprocessCLITransport) Connect(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.cmd != nil {
		return nil // Already connected
	}

	t.logger.Debug("Starting Claude CLI subprocess: %s", t.cliPath)

	if err := ctx.Err(); err != nil {
		return types.NewCLIConnectionErrorWithCause("connect cancelled before start", err)
	}

	// ctx only bounds startup. The process lives until Close (or until the CLI
	// exits on its own), so its context drops ctx's cancellation and deadline
	// while keeping its values.
	t.ctx, t.cancel = context.WithCancel(context.WithoutCancel(ctx))
	started := false
	defer func() {
		if !started {
			t.cancel()
			t.cmd, t.ctx, t.cancel = nil, nil, nil
			t.stdin, t.stdout, t.stderr = nil, nil, nil
		}
	}()

	// Build command arguments
	args := t.buildCommandArgs()

	// Log the full command for debugging
	t.logger.Debug("Claude CLI command: %s %v", t.cliPath, redactArgs(args))

	// Create command with arguments
	t.cmd = exec.CommandContext(t.ctx, t.cliPath, args...) // #nosec G204 -- cliPath is validated via findCLI()

	// Set working directory if provided
	if t.cwd != "" {
		t.cmd.Dir = t.cwd
	}

	// Set up environment variables
	t.cmd.Env = t.buildEnv()

	var err error

	t.stdin, err = t.cmd.StdinPipe()
	if err != nil {
		return types.NewCLIConnectionErrorWithCause("failed to create stdin pipe", err)
	}

	t.stdout, err = t.cmd.StdoutPipe()
	if err != nil {
		return types.NewCLIConnectionErrorWithCause("failed to create stdout pipe", err)
	}

	t.stderr, err = t.cmd.StderrPipe()
	if err != nil {
		return types.NewCLIConnectionErrorWithCause("failed to create stderr pipe", err)
	}

	// Start the process
	if err := t.cmd.Start(); err != nil {
		t.logger.Error("Failed to start subprocess: %v", err)
		return types.NewCLIConnectionErrorWithCause("failed to start subprocess", err)
	}
	t.logger.Debug("CLI subprocess started successfully (PID: %d)", t.cmd.Process.Pid)
	started = true

	// Create JSON line writer for stdin
	t.writer = NewJSONLineWriter(t.stdin)

	// Read stdout and stderr, then reap the process. cmd.Wait closes the
	// pipes, so it must not run until both readers have finished.
	stdoutDone := make(chan struct{})
	stderrDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		t.messageReaderLoop(t.ctx)
	}()
	go func() {
		defer close(stderrDone)
		t.readStderr(t.ctx)
	}()
	cmd := t.cmd
	go func() {
		<-stdoutDone
		<-stderrDone
		t.waitErr = cmd.Wait()
		close(t.exited)
	}()

	// Mark as ready
	t.ready = true
	t.logger.Debug("Transport ready for communication")

	return nil
}

// gives the CLI up to closeGracePeriod to exit on its own (so it can flush its
// session transcript), then kills it. ctx cuts the grace period short: if ctx
// ends first the process is killed and an error is returned. Close never
// waits for a blocked Write, and calling it again just waits for the process.
func (t *SubprocessCLITransport) Close(ctx context.Context) error {
	t.mu.Lock()
	if t.cmd == nil {
		t.mu.Unlock()
		return nil // Not connected
	}
	t.ready = false
	cancel := t.cancel
	t.mu.Unlock()

	first := false
	t.closeOnce.Do(func() {
		first = true
		close(t.closing)
	})
	if !first {
		<-t.exited
		return nil
	}

	t.logger.Debug("Closing CLI subprocess...")
	// Closing stdin also unblocks a Write stuck on a full pipe.
	_ = t.closeStdin()

	timer := time.NewTimer(closeGracePeriod)
	defer timer.Stop()
	killed, ctxEnded := false, false
	select {
	case <-t.exited:
	case <-timer.C:
		killed = true
	case <-ctx.Done():
		killed, ctxEnded = true, true
	}
	// Cancelling the command context kills the process if it is still
	// running, and stops the reader goroutines.
	cancel()
	<-t.exited

	err := t.waitErr
	switch {
	case ctxEnded:
		return types.NewProcessErrorWithCause("subprocess did not exit before the close deadline, killed", ctx.Err())
	case err == nil:
		return nil
	case killed && isShutdownByCancel(err):
		t.logger.Debug("CLI subprocess killed after the close grace period: %v", err)
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return types.NewProcessErrorWithCode("subprocess exited with error", exitErr.ExitCode())
	}
	return types.NewProcessErrorWithCause("subprocess exited with error", err)
}

// Close cancels that context before waiting, so Close kills the CLI itself:
// Wait then reports a signal death (ExitCode -1), or, if the CLI had exited on
// its own a moment earlier, the context error. Reporting either used to log
// "subprocess exited with error (exit code: -1)" on every normal close. A real
// failure, such as a non-zero exit status, is still reported.
func isShutdownByCancel(err error) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode() == -1
	}
	return errors.Is(err, context.Canceled)
}

// OnError stores an error that occurred during transport operation.
// This allows errors from the reading loop to be retrieved later.
func (t *SubprocessCLITransport) OnError(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.err == nil {
		t.err = err
	}
}

// IsReady returns true if the transport is ready for communication.
func (t *SubprocessCLITransport) IsReady() bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.ready
}

// GetError returns any error that occurred during transport operation.
// This is useful for checking if an error occurred in the reading loop.
func (t *SubprocessCLITransport) GetError() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	return t.err
}
