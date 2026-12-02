package transport

import (
	"os"
	"path/filepath"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// SessionConfigDir returns the config directory the CLI subprocess will use.
//
// opts.Env is applied after the value derived from ConfigDir or a native
// SessionStore (see EffectiveConfigDir), so a CLAUDE_CONFIG_DIR entry there
// wins. With none of them set the CLI falls back to ~/.claude.
func SessionConfigDir(opts *types.ClaudeAgentOptions) string {
	if opts == nil {
		return ""
	}
	if dir := opts.Env["CLAUDE_CONFIG_DIR"]; dir != "" {
		return dir
	}
	if dir := EffectiveConfigDir(opts); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// NeedsSessionMirror reports whether transcript frames must be mirrored into
// opts.SessionStore. They need not be when the store reads the CLI's own config
// directory, because then the CLI writes the transcripts the store reads.
func NeedsSessionMirror(opts *types.ClaudeAgentOptions) bool {
	if opts == nil || opts.SessionStore == nil {
		return false
	}
	provider, ok := opts.SessionStore.(types.SessionConfigDirProvider)
	if !ok {
		return true
	}
	cliDir := SessionConfigDir(opts)
	if cliDir == "" {
		return true
	}
	return !sameDirectory(cliDir, provider.ConfigDir())
}

// sameDirectory reports whether a and b name the same cleaned absolute path.
func sameDirectory(a, b string) bool {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false
	}
	return filepath.Clean(absA) == filepath.Clean(absB)
}
