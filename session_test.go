package claude

import (
	"testing"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

func TestSessionHelpers_MetadataEnrichmentAndMutations(t *testing.T) {
	store, err := types.NewFileSessionStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	projectKey := ProjectKeyForDirectory("/tmp/my-app/")
	if projectKey != "-tmp-my-app" {
		t.Fatalf("expected cleaned project key '-tmp-my-app', got %q", projectKey)
	}

	key := types.SessionKey{ProjectKey: projectKey, SessionID: "sess-1"}
	err = store.Append(key, []types.SessionStoreEntry{
		{
			"type":      "user",
			"uuid":      "u1",
			"timestamp": "2026-01-02T03:04:05Z",
			"cwd":       "/tmp/my-app",
			"gitBranch": "main",
			"message":   map[string]interface{}{"role": "user", "content": "Fix the login bug"},
		},
		{
			"type":    "assistant",
			"uuid":    "a1",
			"message": map[string]interface{}{"role": "assistant", "content": "Looking into it."},
		},
	})
	if err != nil {
		t.Fatalf("Append failed: %v", err)
	}

	if err := RenameSession(store, projectKey, "sess-1", "Login Bug Fix"); err != nil {
		t.Fatalf("RenameSession failed: %v", err)
	}
	if err := TagSession(store, projectKey, "sess-1", "bugfix"); err != nil {
		t.Fatalf("TagSession failed: %v", err)
	}

	info, err := GetSessionInfo(store, projectKey, "sess-1")
	if err != nil {
		t.Fatalf("GetSessionInfo failed: %v", err)
	}
	if info == nil {
		t.Fatalf("expected non-nil SessionInfo")
	}
	if info.CustomTitle == nil || *info.CustomTitle != "Login Bug Fix" {
		t.Fatalf("expected CustomTitle 'Login Bug Fix', got %v", info.CustomTitle)
	}
	if info.Tag == nil || *info.Tag != "bugfix" {
		t.Fatalf("expected Tag 'bugfix', got %v", info.Tag)
	}
	if info.FirstPrompt == nil || *info.FirstPrompt != "Fix the login bug" {
		t.Fatalf("expected FirstPrompt 'Fix the login bug', got %v", info.FirstPrompt)
	}
	if info.GitBranch == nil || *info.GitBranch != "main" {
		t.Fatalf("expected GitBranch 'main', got %v", info.GitBranch)
	}
	if info.CWD == nil || *info.CWD != "/tmp/my-app" {
		t.Fatalf("expected CWD '/tmp/my-app', got %v", info.CWD)
	}
	if info.CreatedAt == nil || *info.CreatedAt == 0 {
		t.Fatalf("expected CreatedAt to be populated")
	}

	// Clearing tag sets Tag back to nil
	if err := TagSession(store, projectKey, "sess-1", ""); err != nil {
		t.Fatalf("clearing TagSession failed: %v", err)
	}
	info, err = GetSessionInfo(store, projectKey, "sess-1")
	if err != nil {
		t.Fatalf("GetSessionInfo failed: %v", err)
	}
	if info.Tag != nil {
		t.Fatalf("expected Tag to be nil after clearing, got %q", *info.Tag)
	}

	// ListSessions returns enriched info
	list, err := ListSessions(store, projectKey, 10, 0)
	if err != nil {
		t.Fatalf("ListSessions failed: %v", err)
	}
	if len(list) != 1 || list[0].CustomTitle == nil || *list[0].CustomTitle != "Login Bug Fix" {
		t.Fatalf("unexpected ListSessions result: %+v", list)
	}
}

func TestForkSession_UpToMessageID(t *testing.T) {
	store := types.NewInMemorySessionStore()
	key := types.SessionKey{ProjectKey: "proj", SessionID: "src"}
	_ = store.Append(key, []types.SessionStoreEntry{
		{"type": "user", "uuid": "u1", "message": "one"},
		{"type": "assistant", "uuid": "a1", "message": "two"},
		{"type": "user", "uuid": "u2", "message": "three"},
	})

	// Missing upToMessageID must return an error
	if _, err := ForkSession(store, "proj", "src", "dst-bad", "non-existent", ""); err == nil {
		t.Fatalf("expected error when upToMessageID is not found")
	}

	// Valid upToMessageID truncates cleanly
	res, err := ForkSession(store, "proj", "src", "dst-ok", "a1", "Forked Title")
	if err != nil {
		t.Fatalf("ForkSession failed: %v", err)
	}
	if res.SessionID != "dst-ok" {
		t.Fatalf("unexpected forked session ID: %q", res.SessionID)
	}

	msgs, err := GetSessionMessages(store, "proj", "dst-ok", 0, 0)
	if err != nil {
		t.Fatalf("GetSessionMessages failed: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages in forked session, got %d", len(msgs))
	}
}
