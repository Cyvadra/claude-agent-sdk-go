package internal

import (
	"encoding/json"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/internal/transport"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// DefaultSessionID is the session_id stamped on outgoing user messages when the
// caller is not resuming a specific session.
const DefaultSessionID = "default"

// Setup is the shared result of preparing a CLI session for Client and Query.
type Setup struct {
	Options   *types.ClaudeAgentOptions
	Transport *transport.SubprocessCLITransport
	Logger    *log.Logger
	ResumeID  string
}

// NewSetup validates options and builds the subprocess transport shared by the
// interactive Client and the one-shot Query. A nil options value uses defaults.
// It does not mutate the caller's ClaudeAgentOptions.
func NewSetup(options *types.ClaudeAgentOptions) (*Setup, error) {
	if options == nil {
		options = types.NewClaudeAgentOptions()
	} else {
		optsCopy := *options
		options = &optsCopy
	}

	if options.CanUseTool != nil && options.PermissionPromptToolName != nil {
		return nil, types.NewValidationError("can_use_tool callback cannot be used with permission_prompt_tool_name")
	}
	// The CLI routes permission prompts over the control protocol when the
	// prompt tool is "stdio".
	if options.CanUseTool != nil {
		stdio := "stdio"
		options.PermissionPromptToolName = &stdio
	}

	if _, _, err := transport.ResolveMcpServers(options.McpServers); err != nil {
		return nil, err
	}

	cliPath := ""
	if options.CLIPath != nil {
		cliPath = *options.CLIPath
	} else {
		var err error
		if cliPath, err = transport.FindCLI(); err != nil {
			return nil, err
		}
	}

	cwd := ""
	if options.CWD != nil {
		cwd = *options.CWD
	}

	env := make(map[string]string, len(options.Env))
	for k, v := range options.Env {
		env[k] = v
	}

	resumeID := ""
	if options.Resume != nil {
		resumeID = *options.Resume
	}

	logger := log.NewLogger(options.Verbose)
	return &Setup{
		Options:   options,
		Transport: transport.NewSubprocessCLITransport(cliPath, cwd, env, logger, resumeID, options),
		Logger:    logger,
		ResumeID:  resumeID,
	}, nil
}

// userMessage is the wire format of a user turn sent to the CLI over stdin.
type userMessage struct {
	Type            string             `json:"type"`
	Message         userMessageContent `json:"message"`
	ParentToolUseID *string            `json:"parent_tool_use_id"`
	SessionID       string             `json:"session_id"`
	// ClientComposed asks the CLI to deliver the text verbatim, with no @path
	// expansion and no slash-command dispatch (ClaudeAgentOptions.VerbatimPrompts).
	ClientComposed bool `json:"client_composed,omitempty"`
}

type userMessageContent struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

// EncodeUserMessage builds the JSON line for a user turn. content is either a
// string or a slice of content blocks. An empty sessionID uses DefaultSessionID.
func EncodeUserMessage(content any, sessionID string, verbatim bool) ([]byte, error) {
	if sessionID == "" {
		sessionID = DefaultSessionID
	}
	data, err := json.Marshal(userMessage{
		Type:           "user",
		Message:        userMessageContent{Role: "user", Content: content},
		SessionID:      sessionID,
		ClientComposed: verbatim,
	})
	if err != nil {
		return nil, types.NewControlProtocolErrorWithCause("failed to marshal user message", err)
	}
	return data, nil
}
