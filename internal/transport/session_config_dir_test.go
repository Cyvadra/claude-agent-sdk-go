package transport

import (
	"slices"
	"testing"

	"github.com/schlunsen/claude-agent-sdk-go/internal/log"
	"github.com/schlunsen/claude-agent-sdk-go/types"
)

func TestEffectiveConfigDir(t *testing.T) {
	tmpDir := t.TempDir()
	fileStore, err := types.NewFileSessionStore(tmpDir)
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	// Derived from FileSessionStore when ConfigDir is not explicitly set
	opts := types.NewClaudeAgentOptions().WithSessionStore(fileStore)
	if got := EffectiveConfigDir(opts); got != tmpDir {
		t.Fatalf("expected %q from FileSessionStore, got %q", tmpDir, got)
	}

	// Explicit WithConfigDir overrides FileSessionStore
	overrideDir := t.TempDir()
	opts.WithConfigDir(overrideDir)
	if got := EffectiveConfigDir(opts); got != overrideDir {
		t.Fatalf("expected %q from WithConfigDir, got %q", overrideDir, got)
	}

	// Non-file store returns empty
	memOpts := types.NewClaudeAgentOptions().WithSessionStore(types.NewInMemorySessionStore())
	if got := EffectiveConfigDir(memOpts); got != "" {
		t.Fatalf("expected empty config dir for InMemorySessionStore, got %q", got)
	}
}

func TestBuildCommandArgs_SessionIDFlag(t *testing.T) {
	opts := types.NewClaudeAgentOptions().WithSessionID("11111111-2222-3333-4444-555555555555")
	tr := NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "", opts)

	args := tr.buildCommandArgs()
	idx := slices.Index(args, "--session-id")
	if idx == -1 || idx+1 >= len(args) || args[idx+1] != "11111111-2222-3333-4444-555555555555" {
		t.Fatalf("expected --session-id flag in args, got %v", args)
	}
}

func TestBuildCommandArgs_SessionIDWithResumeRequiresFork(t *testing.T) {
	opts := types.NewClaudeAgentOptions().WithSessionID("11111111-2222-3333-4444-555555555555")

	// Resuming without fork: --session-id is rejected by the CLI, so omit it.
	tr := NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "resumed-id", opts)
	if args := tr.buildCommandArgs(); slices.Contains(args, "--session-id") {
		t.Fatalf("--session-id must not be set with --resume unless --fork-session is set, got %v", args)
	}

	// Resuming with fork: both flags are valid.
	opts.WithForkSession(true)
	tr = NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "resumed-id", opts)
	args := tr.buildCommandArgs()
	if !slices.Contains(args, "--session-id") || !slices.Contains(args, "--fork-session") {
		t.Fatalf("expected --session-id and --fork-session together, got %v", args)
	}
}

func TestNeedsSessionMirror(t *testing.T) {
	tmpDir := t.TempDir()
	fileStore, err := types.NewFileSessionStore(tmpDir)
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	// A store that is the CLI's own config directory needs no mirroring.
	opts := types.NewClaudeAgentOptions().WithSessionStore(fileStore)
	if NeedsSessionMirror(opts) {
		t.Fatalf("expected no mirroring when the store owns the CLI config dir")
	}

	// A different explicit config dir means the CLI writes elsewhere.
	opts.WithConfigDir(t.TempDir())
	if !NeedsSessionMirror(opts) {
		t.Fatalf("expected mirroring when ConfigDir differs from the store")
	}

	// A CLAUDE_CONFIG_DIR in Env wins over ConfigDir.
	otherDir := t.TempDir()
	opts.Env = map[string]string{"CLAUDE_CONFIG_DIR": otherDir}
	if !NeedsSessionMirror(opts) {
		t.Fatalf("expected mirroring when Env points the CLI away from the store")
	}
	opts.Env = map[string]string{"CLAUDE_CONFIG_DIR": tmpDir}
	if NeedsSessionMirror(opts) {
		t.Fatalf("expected no mirroring when Env points the CLI at the store")
	}

	// In-memory stores never own the CLI directory.
	memOpts := types.NewClaudeAgentOptions().WithSessionStore(types.NewInMemorySessionStore())
	if !NeedsSessionMirror(memOpts) {
		t.Fatalf("expected mirroring for a non-file store")
	}
	if NeedsSessionMirror(nil) || NeedsSessionMirror(types.NewClaudeAgentOptions()) {
		t.Fatalf("expected no mirroring without a SessionStore")
	}
}

func TestBuildCommandArgs_SessionMirrorFlag(t *testing.T) {
	opts := types.NewClaudeAgentOptions().WithSessionStore(types.NewInMemorySessionStore())
	tr := NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "", opts)
	if args := tr.buildCommandArgs(); !slices.Contains(args, "--session-mirror") {
		t.Fatalf("expected --session-mirror when an external store is configured, got %v", args)
	}

	noStore := types.NewClaudeAgentOptions()
	tr = NewSubprocessCLITransport("claude", "", nil, log.NewLogger(false), "", noStore)
	if args := tr.buildCommandArgs(); slices.Contains(args, "--session-mirror") {
		t.Fatalf("did not expect --session-mirror without a SessionStore, got %v", args)
	}
}
