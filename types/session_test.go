package types

import (
	"fmt"
	"sync"
	"testing"
)

func TestInMemorySessionStore_CRUDAndDeduplication(t *testing.T) {
	store := NewInMemorySessionStore()
	key := SessionKey{ProjectKey: "proj", SessionID: "sess-1"}

	if entries, err := store.Load(key); err != nil || entries != nil {
		t.Fatalf("expected nil, nil for missing session; got %v, %v", entries, err)
	}

	err := store.Append(key, []SessionStoreEntry{
		{"type": "user", "uuid": "u1", "message": "hello"},
		{"type": "assistant", "uuid": "a1", "message": "hi"},
		{"type": "custom_title", "custom_title": "No UUID"},
	})
	if err != nil {
		t.Fatalf("Append failed: %v", err)
	}

	// Re-appending u1 should be deduplicated; new u2 should be added; no-uuid entry should be added.
	err = store.Append(key, []SessionStoreEntry{
		{"type": "user", "uuid": "u1", "message": "duplicate"},
		{"type": "user", "uuid": "u2", "message": "second"},
		{"type": "tag", "tag": "important"},
	})
	if err != nil {
		t.Fatalf("second Append failed: %v", err)
	}

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded) != 5 {
		t.Fatalf("expected 5 entries after deduplication, got %d", len(loaded))
	}
	if loaded[0]["message"] != "hello" {
		t.Fatalf("expected original entry to be preserved, got %v", loaded[0]["message"])
	}

	// Subagent key + ListSubkeys + cascade Delete
	subKey := SessionKey{ProjectKey: "proj", SessionID: "sess-1", Subpath: "subagents/agent-1"}
	if err := store.Append(subKey, []SessionStoreEntry{{"type": "user", "uuid": "su1"}}); err != nil {
		t.Fatalf("subagent Append failed: %v", err)
	}

	subkeys, err := store.ListSubkeys(SessionListSubkeysKey{ProjectKey: "proj", SessionID: "sess-1"})
	if err != nil {
		t.Fatalf("ListSubkeys failed: %v", err)
	}
	if len(subkeys) != 1 || subkeys[0] != "subagents/agent-1" {
		t.Fatalf("unexpected subkeys: %v", subkeys)
	}

	if err := store.Delete(key); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if entries, _ := store.Load(key); entries != nil {
		t.Fatalf("expected nil after Delete, got %v", entries)
	}
	if entries, _ := store.Load(subKey); entries != nil {
		t.Fatalf("expected subkey to be cascade-deleted, got %v", entries)
	}
}

func TestInMemorySessionStore_Concurrent(t *testing.T) {
	store := NewInMemorySessionStore()
	key := SessionKey{ProjectKey: "proj", SessionID: "concurrent"}

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = store.Append(key, []SessionStoreEntry{
				{"type": "user", "uuid": fmt.Sprintf("u-%d", id)},
			})
			_, _ = store.Load(key)
			_, _ = store.ListSessions("proj")
		}(i)
	}
	wg.Wait()

	loaded, err := store.Load(key)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(loaded) != 10 {
		t.Fatalf("expected 10 entries, got %d", len(loaded))
	}
}
