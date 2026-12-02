package internal

import (
	"errors"
	"testing"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

type failingSessionStore struct {
	types.InMemorySessionStore
	err error
}

func (f *failingSessionStore) Append(key types.SessionKey, entries []types.SessionStoreEntry) error {
	return f.err
}

func TestSessionMirror_BatchedAndEagerFlush(t *testing.T) {
	store := types.NewInMemorySessionStore()
	key := types.SessionKey{ProjectKey: "proj", SessionID: "s1"}

	// Batched mode: Enqueue does not flush until Flush() is called
	batched := types.SessionStoreFlushBatched
	m := newSessionMirror(store, &batched, nil)
	m.Enqueue(key, []types.SessionStoreEntry{{"type": "user", "uuid": "u1"}})

	if entries, _ := store.Load(key); len(entries) != 0 {
		t.Fatalf("expected 0 entries before batched Flush, got %d", len(entries))
	}

	m.Flush()
	if entries, _ := store.Load(key); len(entries) != 1 {
		t.Fatalf("expected 1 entry after batched Flush, got %d", len(entries))
	}

	// Eager mode: Enqueue flushes on the background worker. Close waits for
	// the worker and the final flush, making the result deterministic.
	eager := types.SessionStoreFlushEager
	mEager := newSessionMirror(store, &eager, nil)
	mEager.Enqueue(key, []types.SessionStoreEntry{{"type": "assistant", "uuid": "a1"}})
	mEager.Close()

	if entries, _ := store.Load(key); len(entries) != 2 {
		t.Fatalf("expected 2 entries in eager mode, got %d", len(entries))
	}
}

func TestSessionMirror_EmitsMirrorErrorMessageOnFailure(t *testing.T) {
	store := &failingSessionStore{err: errors.New("disk full")}
	key := types.SessionKey{ProjectKey: "proj", SessionID: "s1"}

	var got *types.MirrorErrorMessage
	eager := types.SessionStoreFlushEager
	m := newSessionMirror(store, &eager, func(msg *types.MirrorErrorMessage) {
		got = msg
	})

	m.Enqueue(key, []types.SessionStoreEntry{{"type": "user", "uuid": "u1"}})
	m.Close()

	if got == nil {
		t.Fatalf("expected MirrorErrorMessage on Append failure")
	}
	if got.Error != "disk full" || got.Key != key {
		t.Fatalf("unexpected MirrorErrorMessage: %+v", got)
	}
}

func TestParseTranscriptMirrorFrame_FilePath(t *testing.T) {
	frame := &types.SystemMessage{
		Type:    "system",
		Subtype: "transcript_mirror",
		Data: map[string]interface{}{
			"filePath": "/home/u/.claude/projects/-home-u-proj/abc-123.jsonl",
			"entries":  []interface{}{map[string]interface{}{"type": "user", "uuid": "u1"}},
		},
	}
	key, entries, ok := parseTranscriptMirrorFrame(frame)
	if !ok || len(entries) != 1 {
		t.Fatalf("expected a valid frame, got ok=%v entries=%d", ok, len(entries))
	}
	want := types.SessionKey{ProjectKey: "-home-u-proj", SessionID: "abc-123"}
	if key != want {
		t.Fatalf("expected key %+v, got %+v", want, key)
	}

	sub := &types.SystemMessage{
		Type:    "system",
		Subtype: "transcript_mirror",
		Data: map[string]interface{}{
			"filePath": "/home/u/.claude/projects/-home-u-proj/abc-123/subagents/agent-a1.jsonl",
			"entries":  []interface{}{map[string]interface{}{"type": "user", "uuid": "u2"}},
		},
	}
	key, _, ok = parseTranscriptMirrorFrame(sub)
	if !ok {
		t.Fatalf("expected a valid subagent frame")
	}
	want = types.SessionKey{ProjectKey: "-home-u-proj", SessionID: "abc-123", Subpath: "subagents/agent-a1"}
	if key != want {
		t.Fatalf("expected key %+v, got %+v", want, key)
	}

	if _, _, ok := parseTranscriptMirrorFrame(&types.SystemMessage{Data: map[string]interface{}{"filePath": "nowhere.jsonl"}}); ok {
		t.Fatalf("expected a frame without a projects path to be rejected")
	}
}
