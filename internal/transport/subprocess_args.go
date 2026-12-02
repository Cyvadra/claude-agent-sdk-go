package transport

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

func (t *SubprocessCLITransport) buildEnv() []string {
	var env []string
	// Set up environment variables
	// Start with current environment, filtering out CLAUDECODE vars to prevent nesting
	for _, envVar := range os.Environ() {
		if !strings.HasPrefix(envVar, "CLAUDECODE") {
			env = append(env, envVar)
		}
	}

	// Add SDK-specific variables
	env = append(env, "CLAUDE_CODE_ENTRYPOINT=sdk-go")
	env = append(env, fmt.Sprintf("CLAUDE_AGENT_SDK_VERSION=%s", SDKVersion))

	// Add model environment variable if specified in options (ANTHROPIC_MODEL)
	// This is critical - both CLI flag and env var should be set for maximum compatibility
	if t.options != nil && t.options.Model != nil {
		env = append(env, fmt.Sprintf("ANTHROPIC_MODEL=%s", *t.options.Model))
		t.logger.Debug("Setting ANTHROPIC_MODEL environment variable: %s", *t.options.Model)
	} else {
		t.logger.Debug("ANTHROPIC_MODEL not set (using CLI default)")
	}

	// Add base URL environment variable if specified in options (ANTHROPIC_BASE_URL)
	// If not set, Claude CLI will use default Anthropic API endpoint
	if t.options != nil && t.options.BaseURL != nil {
		env = append(env, fmt.Sprintf("ANTHROPIC_BASE_URL=%s", *t.options.BaseURL))
		t.logger.Debug("Setting ANTHROPIC_BASE_URL environment variable: %s", *t.options.BaseURL)
	} else {
		t.logger.Debug("ANTHROPIC_BASE_URL not set (using default Anthropic API)")
	}

	// Add file checkpointing environment variable if enabled
	if t.options != nil && t.options.EnableFileCheckpointing {
		env = append(env, "CLAUDE_CODE_ENABLE_SDK_FILE_CHECKPOINTING=true")
		t.logger.Debug("Enabling file checkpointing via environment variable")
	}

	// Set CLAUDE_CONFIG_DIR when ConfigDir or a native FileSessionStore is configured.
	// Custom t.env entries appended below can still override this if explicitly set.
	if configDir := EffectiveConfigDir(t.options); configDir != "" {
		env = append(env, fmt.Sprintf("CLAUDE_CONFIG_DIR=%s", configDir))
		t.logger.Debug("Setting CLAUDE_CONFIG_DIR environment variable: %s", configDir)
	}

	// Add custom environment variables (these can override the above if needed)
	for key, value := range t.env {
		env = append(env, fmt.Sprintf("%s=%s", key, value))
		t.logger.Debug("Setting custom environment variable: %s", key) // value omitted: may be a secret
	}

	// Ask the CLI for the session_state_changed frames marked sdk_host_only.
	// Query reads them to tell when a run is over before closing stdin, and
	// keeps them out of the caller's stream. A caller who sets the variable
	// chooses for themselves; CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS stays the
	// caller's own opt-in to seeing the frames. CLIs that predate it send none.
	if !t.envHas(SDKReadsSessionStateEnv) {
		env = append(env, SDKReadsSessionStateEnv+"=1")
	}

	// Set up pipes
	return env
}

// as Windows environments do.
func (t *SubprocessCLITransport) envHas(key string) bool {
	for _, envVar := range os.Environ() {
		if k, _, ok := strings.Cut(envVar, "="); ok && strings.EqualFold(k, key) {
			return true
		}
	}
	for k := range t.env {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// EffectiveConfigDir resolves the Claude Code CLI config directory from options.
// Explicit options.ConfigDir takes precedence; otherwise, if options.SessionStore
// implements types.SessionConfigDirProvider (e.g. *types.FileSessionStore), its
// ConfigDir() is returned.
func EffectiveConfigDir(opts *types.ClaudeAgentOptions) string {
	if opts == nil {
		return ""
	}
	if opts.ConfigDir != nil && *opts.ConfigDir != "" {
		return *opts.ConfigDir
	}
	if provider, ok := opts.SessionStore.(types.SessionConfigDirProvider); ok {
		return provider.ConfigDir()
	}
	return ""
}

// buildCommandArgs builds the command line arguments for the CLI subprocess.
// This is extracted into a separate method to allow for testing.
func (t *SubprocessCLITransport) buildCommandArgs() []string {
	args := []string{
		"--input-format=stream-json",
		"--output-format=stream-json",
		"--verbose",
	}

	// Add permission prompt tool if specified
	if t.options != nil && t.options.PermissionPromptToolName != nil {
		args = append(args, "--permission-prompt-tool", *t.options.PermissionPromptToolName)
		t.logger.Debug("Setting permission prompt tool: %s", *t.options.PermissionPromptToolName)
	}

	// Add permission mode if specified
	if t.options != nil && t.options.PermissionMode != nil {
		args = append(args, "--permission-mode", string(*t.options.PermissionMode))
		t.logger.Debug("Setting permission mode: %s", string(*t.options.PermissionMode))
	}

	// Add system prompt - always pass the flag to match Python SDK behavior
	// When nil, pass empty string to prevent unintended Claude Code defaults
	if t.options != nil {
		if t.options.SystemPrompt == nil {
			// Default to empty system prompt when not specified
			args = append(args, "--system-prompt", "")
			t.logger.Debug("Setting empty system prompt (default)")
		} else if promptStr, ok := t.options.SystemPrompt.(string); ok {
			// Handle string prompt
			args = append(args, "--system-prompt", promptStr)
			t.logger.Debug("Setting system prompt: %s", promptStr)
		} else if preset, ok := t.options.SystemPrompt.(types.SystemPromptPreset); ok {
			// Handle preset case - append to default Claude Code prompt
			if preset.Append != nil {
				args = append(args, "--append-system-prompt", *preset.Append)
				t.logger.Debug("Appending to system prompt preset: %s", *preset.Append)
			}
		} else if file, ok := t.options.SystemPrompt.(types.SystemPromptFile); ok {
			// Handle file-based system prompt
			args = append(args, "--system-prompt-file", file.Path)
			t.logger.Debug("Setting system prompt from file: %s", file.Path)
		}
	} else {
		// No options provided, use empty system prompt
		args = append(args, "--system-prompt", "")
		t.logger.Debug("Setting empty system prompt (no options)")
	}

	// Add model if specified
	if t.options != nil && t.options.Model != nil {
		args = append(args, "--model", *t.options.Model)
		t.logger.Debug("Setting model: %s", *t.options.Model)
	}

	// Add --resume flag if resuming a conversation
	if t.resumeSessionID != "" {
		args = append(args, "--resume", t.resumeSessionID)
		t.logger.Debug("Resuming Claude CLI conversation with session ID: %s", t.resumeSessionID)
	}

	// Add --session-id flag if an explicit session ID is configured. The CLI
	// only accepts --session-id together with --resume when the session is
	// forked, so a resumed session without --fork-session skips it.
	if t.options != nil && t.options.SessionID != nil && *t.options.SessionID != "" {
		if t.resumeSessionID == "" || t.options.ForkSession {
			args = append(args, "--session-id", *t.options.SessionID)
			t.logger.Debug("Setting explicit session ID: %s", *t.options.SessionID)
		} else {
			t.logger.Warning("Ignoring SessionID while resuming a session without ForkSession: the CLI rejects --session-id with --resume unless --fork-session is set")
		}
	}

	// Add --fork-session flag if forking a resumed session
	if t.options != nil && t.options.ForkSession {
		args = append(args, "--fork-session")
		t.logger.Debug("Forking resumed session to new session ID")
	}

	// Ask the CLI to emit transcript_mirror frames when the caller mirrors
	// transcripts into an external SessionStore.
	if NeedsSessionMirror(t.options) {
		args = append(args, "--session-mirror")
		t.logger.Debug("Enabling transcript_mirror frames")
	}

	// Add permission bypass flags if enabled
	if t.options != nil {
		// Must set allow flag first (acts as safety switch)
		if t.options.AllowDangerouslySkipPermissions {
			args = append(args, "--allow-dangerously-skip-permissions")
			t.logger.Debug("Allowing permission bypass (safety switch enabled)")

			// Only add skip flag if allow flag is also set
			if t.options.DangerouslySkipPermissions {
				args = append(args, "--dangerously-skip-permissions")
				t.logger.Debug("DANGER: Bypassing all permissions - use only in sandboxed environments!")
			}
		}
	}

	// Add extended thinking configuration
	// Python SDK converts ThinkingConfig to just the token count via --max-thinking-tokens
	if t.options != nil && t.options.Thinking != nil {
		if t.options.Thinking.Type == "enabled" && t.options.Thinking.BudgetTokens != nil {
			args = append(args, "--max-thinking-tokens", fmt.Sprintf("%d", *t.options.Thinking.BudgetTokens))
			t.logger.Debug("Setting max thinking tokens: %d", *t.options.Thinking.BudgetTokens)
		} else {
			// For "adaptive" or "disabled", don't pass any thinking flag - CLI handles it
			t.logger.Debug("Thinking type is %s, CLI will handle defaults", t.options.Thinking.Type)
		}
	} else if t.options != nil && t.options.MaxThinkingTokens != nil {
		// Deprecated fallback: use MaxThinkingTokens if Thinking is not set
		args = append(args, "--max-thinking-tokens", fmt.Sprintf("%d", *t.options.MaxThinkingTokens))
		t.logger.Debug("Setting max thinking tokens (deprecated): %d", *t.options.MaxThinkingTokens)
	}

	// Add effort level if specified
	if t.options != nil && t.options.Effort != nil {
		args = append(args, "--effort", string(*t.options.Effort))
		t.logger.Debug("Setting effort level: %s", string(*t.options.Effort))
	}

	// Add fallback model if specified
	if t.options != nil && t.options.FallbackModel != nil {
		args = append(args, "--fallback-model", *t.options.FallbackModel)
		t.logger.Debug("Setting fallback model: %s", *t.options.FallbackModel)
	}

	// Add output format if specified (JSON schema for structured output)
	// Python SDK extracts just the schema from output_format and passes it as --json-schema
	if t.options != nil && t.options.OutputFormat != nil {
		outputFormatJSON, err := json.Marshal(t.options.OutputFormat)
		if err != nil {
			t.logger.Warning("Failed to marshal output format to JSON: %v", err)
		} else {
			args = append(args, "--json-schema", string(outputFormatJSON))
			t.logger.Debug("Setting JSON schema: %s", string(outputFormatJSON))
		}
	}

	// Add sandbox configuration if specified
	if t.options != nil && t.options.Sandbox != nil {
		sandboxJSON, err := json.Marshal(t.options.Sandbox)
		if err != nil {
			t.logger.Warning("Failed to marshal sandbox config to JSON: %v", err)
		} else {
			args = append(args, "--sandbox", string(sandboxJSON))
			t.logger.Debug("Setting sandbox config: %s", string(sandboxJSON))
		}
	}

	// Note: File checkpointing is handled via environment variable in Connect()

	// Add budget limit if specified
	if t.options != nil && t.options.MaxBudgetUSD != nil {
		args = append(args, "--max-budget-usd", fmt.Sprintf("%.2f", *t.options.MaxBudgetUSD))
		t.logger.Debug("Setting max budget: $%.2f USD", *t.options.MaxBudgetUSD)
	}

	// Add beta feature flags if specified
	if t.options != nil && len(t.options.Betas) > 0 {
		for _, beta := range t.options.Betas {
			args = append(args, "--betas", beta)
			t.logger.Debug("Adding beta feature flag: %s", beta)
		}
	}

	// Add plugin directories
	if t.options != nil && len(t.options.Plugins) > 0 {
		for _, plugin := range t.options.Plugins {
			if plugin.Type == "local" {
				args = append(args, "--plugin-dir", plugin.Path)
				t.logger.Debug("Adding plugin directory: %s", plugin.Path)
			} else {
				// This shouldn't happen if NewPluginConfig is used, but handle it anyway
				t.logger.Warning("Skipping unsupported plugin type: %s", plugin.Type)
			}
		}
	}

	// Add allowed tools if specified (comma-separated)
	if t.options != nil && len(t.options.AllowedTools) > 0 {
		args = append(args, "--allowedTools", joinStrings(t.options.AllowedTools, ","))
		t.logger.Debug("Setting allowed tools: %s", joinStrings(t.options.AllowedTools, ","))
	}

	// Add disallowed tools if specified (comma-separated)
	if t.options != nil && len(t.options.DisallowedTools) > 0 {
		args = append(args, "--disallowedTools", joinStrings(t.options.DisallowedTools, ","))
		t.logger.Debug("Setting disallowed tools: %s", joinStrings(t.options.DisallowedTools, ","))
	}

	// Add max turns if specified
	if t.options != nil && t.options.MaxTurns != nil {
		args = append(args, "--max-turns", fmt.Sprintf("%d", *t.options.MaxTurns))
		t.logger.Debug("Setting max turns: %d", *t.options.MaxTurns)
	}

	// Add additional directories (one flag per dir)
	if t.options != nil && len(t.options.AddDirs) > 0 {
		for _, dir := range t.options.AddDirs {
			args = append(args, "--add-dir", dir)
			t.logger.Debug("Adding directory: %s", dir)
		}
	}

	// Add settings file path if specified
	if t.options != nil && t.options.Settings != nil {
		args = append(args, "--settings", *t.options.Settings)
		t.logger.Debug("Setting settings file: %s", *t.options.Settings)
	}

	// Add MCP servers configuration. In-process SDK servers become
	// {"type":"sdk"} stubs; Query answers their traffic.
	if t.options != nil && t.options.McpServers != nil {
		mcpArg, _, err := ResolveMcpServers(t.options.McpServers)
		if err != nil {
			// NewSetup validates this first, so it only happens for
			// transports built directly.
			t.logger.Warning("Ignoring MCP servers config: %v", err)
		} else if mcpArg != "" {
			args = append(args, "--mcp-config", mcpArg)
			t.logger.Debug("Setting MCP config (%d bytes)", len(mcpArg))
		}
	}

	// Add continue conversation flag
	if t.options != nil && t.options.ContinueConversation {
		args = append(args, "--continue")
		t.logger.Debug("Continuing conversation")
	}

	// Add setting sources if specified (enables local slash commands, CLAUDE.md, etc.)
	if t.options != nil && len(t.options.SettingSources) > 0 {
		sources := make([]string, len(t.options.SettingSources))
		for i, src := range t.options.SettingSources {
			sources[i] = string(src)
		}
		args = append(args, "--setting-sources", joinStrings(sources, ","))
		t.logger.Debug("Setting sources: %s", joinStrings(sources, ","))
	}

	// Add include partial messages flag if enabled (enables thinking_delta stream events)
	if t.options != nil && t.options.IncludePartialMessages {
		args = append(args, "--include-partial-messages")
		t.logger.Debug("Including partial messages in stream (enables thinking_delta)")
	}

	// Add include hook events flag if enabled
	if t.options != nil && t.options.IncludeHookEvents {
		args = append(args, "--include-hook-events")
		t.logger.Debug("Including hook events in message stream")
	}

	// Add strict MCP config flag
	if t.options != nil && t.options.StrictMcpConfig {
		args = append(args, "--strict-mcp-config")
		t.logger.Debug("Using strict MCP config (ignoring CLI defaults)")
	}

	// Add skills if specified
	if t.options != nil && t.options.Skills != nil {
		switch v := t.options.Skills.(type) {
		case string:
			if v == "all" {
				args = append(args, "--skills", "all")
				t.logger.Debug("Enabling all skills")
			}
		case []string:
			if len(v) > 0 {
				args = append(args, "--skills", joinStrings(v, ","))
				t.logger.Debug("Setting skills: %s", joinStrings(v, ","))
			}
		}
	}

	// Note: Agents are sent via the initialize control protocol, not CLI flags

	// Add subagent execution configuration if specified
	if t.options != nil && t.options.SubagentExecution != nil {
		subagentJSON := make(map[string]any)

		if t.options.SubagentExecution.MultiInvocation != "" {
			subagentJSON["multi_invocation"] = string(t.options.SubagentExecution.MultiInvocation)
		}
		if t.options.SubagentExecution.MaxConcurrent > 0 {
			subagentJSON["max_concurrent"] = t.options.SubagentExecution.MaxConcurrent
		}
		if t.options.SubagentExecution.ErrorHandling != "" {
			subagentJSON["error_handling"] = string(t.options.SubagentExecution.ErrorHandling)
		}

		if len(subagentJSON) > 0 {
			subagentJSONBytes, err := json.Marshal(subagentJSON)
			if err != nil {
				t.logger.Warning("Failed to marshal subagent execution config to JSON: %v", err)
			} else {
				args = append(args, "--subagent-execution", string(subagentJSONBytes))
				t.logger.Debug("Subagent execution configuration: %s", string(subagentJSONBytes))
			}
		}
	}

	return args
}

// joinStrings joins strings with a separator (avoiding strings import)
func joinStrings(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	result := strs[0]
	for i := 1; i < len(strs); i++ {
		result += sep + strs[i]
	}
	return result
}

// and headers, settings, prompts) and are not written to debug logs.
var redactedFlags = map[string]bool{
	"--mcp-config":           true,
	"--settings":             true,
	"--system-prompt":        true,
	"--append-system-prompt": true,
	"--agents":               true,
}

// redactArgs returns args with the values of redactedFlags replaced.
func redactArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out)-1; i++ {
		if redactedFlags[out[i]] {
			out[i+1] = fmt.Sprintf("<redacted %d bytes>", len(out[i+1]))
			i++
		}
	}
	return out
}

// isShutdownByCancel reports whether a Wait error is the expected result of
