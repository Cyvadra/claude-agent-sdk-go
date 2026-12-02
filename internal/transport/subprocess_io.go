package transport

import (
	"context"
	"errors"
	"io"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// (The option existed before but nothing read it, so WithMaxBufferSize had no
// effect.)
func (t *SubprocessCLITransport) maxBufferSize() int {
	if t.options != nil && t.options.MaxBufferSize != nil && *t.options.MaxBufferSize > 0 {
		return *t.options.MaxBufferSize
	}
	return DefaultMaxBufferSize
}

// messageReaderLoop reads JSON lines from stdout and parses them into messages.
// It runs in a goroutine and sends messages to the messages channel.
// It respects context cancellation and closes the messages channel when done.
func (t *SubprocessCLITransport) messageReaderLoop(ctx context.Context) {
	defer close(t.messages)

	t.logger.Debug("Message reader loop started")
	reader := NewJSONLineReaderWithSize(t.stdout, t.maxBufferSize())

	for {
		// Check for context cancellation
		select {
		case <-ctx.Done():
			t.logger.Debug("Message reader loop stopped: context cancelled")
			return
		default:
		}

		// Read next JSON line
		line, err := reader.ReadLine()
		if err != nil {
			if err == io.EOF {
				t.logger.Debug("Message reader loop stopped: EOF from CLI")
				// Normal end of stream
				return
			}

			var tooLong *LineTooLongError
			if errors.As(err, &tooLong) {
				// The oversized line has been consumed, so the stream is still
				// usable: lose this one message rather than the session. It is
				// logged but not stored as the transport error, which is
				// reserved for failures of the transport itself.
				t.logger.Warning("Dropped a %d-byte message from CLI stdout: it exceeds the %d-byte limit (raise it with WithMaxBufferSize)", tooLong.Size, tooLong.MaxSize)
				continue
			}

			t.logger.Error("Failed to read from CLI stdout: %v", err)
			// Store error and return
			t.OnError(types.NewJSONDecodeErrorWithCause(
				"failed to read JSON line from subprocess",
				string(line),
				err,
			))
			return
		}

		// Skip empty lines
		if len(line) == 0 {
			continue
		}

		// Parse JSON into message
		msg, err := types.UnmarshalMessage(line)
		if err != nil {
			t.logger.Warning("Failed to parse message from CLI: %v", err)
			// Store parse error but continue reading
			t.OnError(err)
			continue
		}

		t.logger.Debug("Received message from CLI: type=%s", msg.GetMessageType())

		// Send message to channel (respect context cancellation). Once Close
		// has started nobody reads any more, so keep draining the CLI's
		// output without delivering it.
		select {
		case <-ctx.Done():
			return
		case <-t.closing:
			continue
		case t.messages <- msg:
			// Message sent successfully
		}
	}
}

// Write sends a JSON message to the subprocess stdin.
// The data should be a complete JSON string (newline will be added automatically).
//
// Write honors ctx while waiting for an earlier write and while writing. If ctx
// ends in the middle of a write, the line may be half-written, so the
// transport is marked broken and later writes fail.
func (t *SubprocessCLITransport) Write(ctx context.Context, data string) error {
	if err := ctx.Err(); err != nil {
		return types.NewCLIConnectionErrorWithCause("write cancelled", err)
	}
	// Fail fast on a closed or broken transport rather than queueing behind a
	// write that may never finish.
	if _, err := t.writerForWrite(); err != nil {
		return err
	}
	if err := t.acquireWrite(ctx); err != nil {
		return err
	}

	w, err := t.writerForWrite()
	if err != nil {
		t.releaseWrite()
		return err
	}

	t.logger.Debug("Sending message to CLI stdin (%d bytes)", len(data))
	errc := make(chan error, 1)
	go func() {
		defer t.releaseWrite()
		errc <- w.WriteLine(data)
	}()

	select {
	case err := <-errc:
		if err != nil {
			return t.markBroken(types.NewCLIConnectionErrorWithCause("failed to write to subprocess stdin", err))
		}
		return nil
	case <-ctx.Done():
		return t.markBroken(types.NewCLIConnectionErrorWithCause("write to subprocess stdin interrupted", ctx.Err()))
	}
}

func (t *SubprocessCLITransport) acquireWrite(ctx context.Context) error {
	select {
	case t.writeSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return types.NewCLIConnectionErrorWithCause("timed out waiting to write to subprocess stdin", ctx.Err())
	}
}

func (t *SubprocessCLITransport) releaseWrite() { <-t.writeSem }

// writerForWrite returns the stdin writer if the transport accepts writes.
func (t *SubprocessCLITransport) writerForWrite() (*JSONLineWriter, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.inputEnded:
		return nil, types.NewCLIConnectionErrorWithCause("cannot write to CLI: stdin was closed", types.ErrTransportClosed)
	case !t.ready:
		return nil, types.NewCLIConnectionErrorWithCause("transport is not ready for writing", types.ErrTransportClosed)
	case t.writer == nil:
		return nil, types.NewCLIConnectionError("stdin writer not initialized")
	}
	return t.writer, nil
}

// markBroken records err as the transport error and stops further writes.
func (t *SubprocessCLITransport) markBroken(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ready = false
	if t.err == nil {
		t.err = err
	}
	t.logger.Error("CLI stdin unusable: %v", err)
	return err
}

// EndInput closes stdin so the CLI sees the end of its input. The process keeps
// running: it finishes the turn and any background work, then exits on its
// own, which closes the message channel. Later writes fail. Calling it again,
// or after Close, does nothing. It waits (bounded by ctx) for a write in
// progress to finish, so a line is never cut short.
func (t *SubprocessCLITransport) EndInput(ctx context.Context) error {
	if err := t.acquireWrite(ctx); err != nil {
		return err
	}
	defer t.releaseWrite()
	return t.closeStdin()
}

// closeStdin closes stdin once; later writes fail.
func (t *SubprocessCLITransport) closeStdin() error {
	t.mu.Lock()
	stdin := t.stdin
	t.stdin = nil
	t.writer = nil
	t.inputEnded = true
	t.mu.Unlock()

	if stdin == nil {
		return nil
	}
	t.logger.Debug("Closing CLI stdin (end of input)")
	if err := stdin.Close(); err != nil {
		return types.NewCLIConnectionErrorWithCause("failed to close subprocess stdin", err)
	}
	return nil
}

// ReadMessages returns a channel of incoming messages from the subprocess.
// The channel is closed when the subprocess exits or an error occurs.
func (t *SubprocessCLITransport) ReadMessages(ctx context.Context) <-chan types.Message {
	return t.messages
}
