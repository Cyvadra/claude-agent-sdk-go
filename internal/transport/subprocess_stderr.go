package transport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// This is a helper function for monitoring subprocess errors.
// It also parses known error patterns and stores them as typed errors.
func (t *SubprocessCLITransport) readStderr(ctx context.Context) {
	if t.stderr == nil {
		return
	}

	// Determine if file logging is enabled via StderrLogFile option
	var logFile *os.File
	if t.options != nil && t.options.StderrLogFile != nil {
		// Resolve log file path
		logPath := *t.options.StderrLogFile
		if logPath == "" {
			// Use default location
			homeDir, _ := os.UserHomeDir()
			logPath = fmt.Sprintf("%s/.claude/agents_server/cli_stderr.log", homeDir)
		}

		// Create parent directory if it doesn't exist
		logDir := filepath.Dir(logPath)
		if err := os.MkdirAll(logDir, 0750); err != nil { // #nosec G301 -- log directory only needs owner+group access
			fmt.Fprintf(os.Stderr,
				"[SDK] Failed to create stderr log directory %s: %v\n"+
					"Stderr file logging disabled. To fix, create directory:\n"+
					"  mkdir -p %s\n",
				logDir, err, logDir)
		} else {
			// Try to open log file
			var err error
			logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600) // #nosec G302 G304 -- logPath is constructed from known safe paths
			if err != nil {
				fmt.Fprintf(os.Stderr,
					"[SDK] Failed to open stderr log file %s: %v\n"+
						"Stderr file logging disabled. Possible fixes:\n"+
						"  1. Ensure directory exists: mkdir -p %s\n"+
						"  2. Check file permissions: chmod 644 %s\n"+
						"  3. Use custom path: opts.WithCustomStderrLogFile(\"/path/to/file.log\")\n",
					logPath, err, logDir, logPath)
			} else {
				t.logger.Debug("Stderr file logging enabled: %s", logPath)
			}
		}
	}

	// Ensure cleanup if file was opened
	if logFile != nil {
		defer func() {
			_ = logFile.Close()
		}()
	}

	reader := NewJSONLineReaderWithSize(t.stderr, t.maxBufferSize())
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		line, err := reader.ReadLine()
		if err != nil {
			var tooLong *LineTooLongError
			if errors.As(err, &tooLong) {
				// Skip the oversized line instead of abandoning stderr, which
				// would also silently switch off session-not-found detection.
				t.logger.Warning("Dropped a %d-byte line from CLI stderr: it exceeds the %d-byte limit", tooLong.Size, tooLong.MaxSize)
				continue
			}
			return
		}

		// Process stderr output
		if len(line) > 0 {
			stderrText := string(line)

			// Write to log file if enabled and file is open
			if logFile != nil {
				_, _ = fmt.Fprintf(logFile, "[Claude CLI stderr]: %s\n", stderrText)
				_ = logFile.Sync() // Flush to disk immediately
			}

			// Call stderr callback if configured (for runtime control)
			if t.options != nil && t.options.Stderr != nil {
				t.options.Stderr(stderrText)
			}

			// Parse known error patterns and create typed errors
			t.parseStderrError(stderrText)
		}
	}
}

// parseStderrError parses stderr text for known error patterns and stores typed errors.
func (t *SubprocessCLITransport) parseStderrError(stderrText string) {
	// Check for "No conversation found with session ID:" error
	if matched, sessionID := extractSessionNotFoundError(stderrText); matched {
		// Create typed error
		err := types.NewSessionNotFoundError(
			sessionID,
			"Claude CLI could not find this conversation. It may have been deleted or the CLI was reinstalled.",
		)

		// Store error for retrieval
		t.OnError(err)

		// Log it
		t.logger.Error("Claude session not found: %s", sessionID)
	}
}

// extractSessionNotFoundError checks if the stderr text contains a session not found error.
// Returns (true, sessionID) if matched, (false, "") otherwise.
func extractSessionNotFoundError(stderrText string) (bool, string) {
	// Pattern: "No conversation found with session ID: <uuid>"
	// Example: "No conversation found with session ID: 8587b432-e504-42c8-b9a7-e3fd0b4b2c60"
	const pattern = "No conversation found with session ID:"

	if idx := strings.Index(stderrText, pattern); idx >= 0 {
		// Extract session ID after the pattern
		sessionIDStart := idx + len(pattern)
		if sessionIDStart < len(stderrText) {
			// Extract the first whitespace-delimited token (UUID format).
			if fields := strings.Fields(stderrText[sessionIDStart:]); len(fields) > 0 {
				return true, fields[0]
			}
		}
	}

	return false, ""
}
