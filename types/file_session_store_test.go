package types

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileSessionStore_NativeLayoutAndCRUD(t *testing.T) {
	baseDir := t.TempDir()
	store, err := NewFileSessionStore(baseDir)
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	if store.ConfigDir() != baseDir {
		t.Fatalf("expected ConfigDir %q, got %q", baseDir, store.ConfigDir())
	}

	// Verify SessionConfigDirProvider interface
	var _ SessionConfigDirProvider = store

	key := SessionKey{ProjectKey: "-tmp-myproj", SessionID: "sess-abc"}
	if loaded, err := store.Load(key); err != nil || loaded != nil {
		t.Fatalf("expected nil, nil for missing session; got %v, %v", loaded, err)
	}

	// Append entries (with duplicate UUID)
	err = store.Append(key, []SessionStoreEntry{
		{"type": "user", "uuid": "u1", "message": map[string]interface{}{"role": "user", "content": "hello"}},
		{"type": "assistant", "uuid": "a1", "message": map[string]interface{}{"role": "assistant", "content": "world"}},
	})
	if err != nil {
		t.Fatalf("Append failed: %v", err)
	}

	// Verify exact native file path on disk
	expectedFile := filepath.Join(baseDir, "projects", "-tmp-myproj", "sess-abc.jsonl")
	if _, err := os.Stat(expectedFile); err != nil {
		t.Fatalf("expected native JSONL file at %s: %v", expectedFile, err)
	}

	// Deduplicate on second Append
	err = store.Append(key, []SessionStoreEntry{
		{"type": "user", "uuid": "u1", "message": "dup"},
		{"type": "user", "uuid": "u2", "message": "next"},
	})
	if err != nil {
		t.Fatalf("second Append failed: %v", err)
	}

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded) != 3 {
		t.Fatalf("expected 3 entries, got %d", len(loaded))
	}

	// ListSessions
	sessions, err := store.ListSessions("-tmp-myproj")
	if err != nil {
		t.Fatalf("ListSessions failed: %v", err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "sess-abc" || sessions[0].Mtime == 0 {
		t.Fatalf("unexpected ListSessions result: %+v", sessions)
	}

	// Subagent transcript
	subKey := SessionKey{ProjectKey: "-tmp-myproj", SessionID: "sess-abc", Subpath: "subagents/agent-42"}
	if err := store.Append(subKey, []SessionStoreEntry{{"type": "user", "uuid": "su1"}}); err != nil {
		t.Fatalf("subagent Append failed: %v", err)
	}
	expectedSubFile := filepath.Join(baseDir, "projects", "-tmp-myproj", "sess-abc", "subagents", "agent-42.jsonl")
	if _, err := os.Stat(expectedSubFile); err != nil {
		t.Fatalf("expected subagent file at %s: %v", expectedSubFile, err)
	}

	subkeys, err := store.ListSubkeys(SessionListSubkeysKey{ProjectKey: "-tmp-myproj", SessionID: "sess-abc"})
	if err != nil {
		t.Fatalf("ListSubkeys failed: %v", err)
	}
	if len(subkeys) != 1 || subkeys[0] != "subagents/agent-42" {
		t.Fatalf("unexpected subkeys: %v", subkeys)
	}

	// Cascade Delete
	if err := store.Delete(key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if _, err := os.Stat(expectedFile); !os.IsNotExist(err) {
		t.Fatalf("expected main file to be deleted")
	}
	if _, err := os.Stat(expectedSubFile); !os.IsNotExist(err) {
		t.Fatalf("expected subagent file to be cascade-deleted")
	}
}

func TestFileSessionStore_LargeLineAndCorruptTrailingLine(t *testing.T) {
	baseDir := t.TempDir()
	store, err := NewFileSessionStore(baseDir)
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	key := SessionKey{ProjectKey: "proj", SessionID: "large"}
	bigPayload := strings.Repeat("x", 128*1024) // > 64 KiB bufio.Scanner limit
	if err := store.Append(key, []SessionStoreEntry{
		{"type": "assistant", "uuid": "a1", "payload": bigPayload},
	}); err != nil {
		t.Fatalf("Append large entry failed: %v", err)
	}

	// Simulate a truncated/corrupt trailing line
	p := filepath.Join(baseDir, "projects", "proj", "large.jsonl")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	_, _ = f.WriteString("{\"type\":\"user\",\"truncated")
	_ = f.Close()

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected 1 valid entry, got %d", len(loaded))
	}
	if loaded[0]["payload"] != bigPayload {
		t.Fatalf("large payload did not round-trip intact")
	}
}

func TestFileSessionStore_RejectsPathTraversal(t *testing.T) {
	store, err := NewFileSessionStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileSessionStore failed: %v", err)
	}

	badKeys := []SessionKey{
		{ProjectKey: "../escape", SessionID: "s1"},
		{ProjectKey: "proj", SessionID: "../escape"},
		{ProjectKey: "proj", SessionID: "s1", Subpath: "../../escape"},
		{ProjectKey: "/abs", SessionID: "s1"},
		{ProjectKey: "proj", SessionID: "a/b"},
	}

	for _, k := range badKeys {
		if _, err := store.Load(k); err == nil {
			t.Errorf("expected Load(%+v) to reject path traversal", k)
		}
		if err := store.Append(k, []SessionStoreEntry{{"type": "user"}}); err == nil {
			t.Errorf("expected Append(%+v) to reject path traversal", k)
		}
	}
}
