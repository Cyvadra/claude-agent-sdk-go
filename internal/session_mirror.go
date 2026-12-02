package internal

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

const (
	mirrorMaxBatchEntries = 500
	mirrorMaxBatchBytes   = 1 << 20 // 1 MiB
)

// sessionMirror buffers transcript_mirror frames and flushes them to an external
// types.SessionStore according to the configured SessionStoreFlushMode.
//
// Flushes triggered by Enqueue (eager mode, batch thresholds) run on a
// background worker so a slow store never stalls the message loop. Flush and
// Close are synchronous.
type sessionMirror struct {
	store     types.SessionStore
	flushMode types.SessionStoreFlushMode
	onError   func(*types.MirrorErrorMessage)

	mu           sync.Mutex
	pending      map[types.SessionKey][]types.SessionStoreEntry
	pendingCount int
	pendingBytes int
	closed       bool

	// flushMu serializes flushes so batches reach the store in order.
	flushMu sync.Mutex

	// trigger asks the worker for a flush; buffered and coalesced.
	trigger   chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	startOnce sync.Once
	wg        sync.WaitGroup
}

// newSessionMirror creates a sessionMirror for store.
// If flushMode is nil, it defaults to types.SessionStoreFlushBatched.
func newSessionMirror(store types.SessionStore, flushMode *types.SessionStoreFlushMode, onError func(*types.MirrorErrorMessage)) *sessionMirror {
	mode := types.SessionStoreFlushBatched
	if flushMode != nil && *flushMode != "" {
		mode = *flushMode
	}
	return &sessionMirror{
		store:     store,
		flushMode: mode,
		onError:   onError,
		pending:   make(map[types.SessionKey][]types.SessionStoreEntry),
		trigger:   make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
}

// Enqueue buffers entries for key and requests a background flush if in eager
// mode or if batch thresholds (500 entries / 1 MiB) are reached.
func (m *sessionMirror) Enqueue(key types.SessionKey, entries []types.SessionStoreEntry) {
	if len(entries) == 0 {
		return
	}

	var approxBytes int
	for _, e := range entries {
		if b, err := json.Marshal(e); err == nil {
			approxBytes += len(b)
		}
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.pending[key] = append(m.pending[key], entries...)
	m.pendingCount += len(entries)
	m.pendingBytes += approxBytes
	shouldFlush := m.flushMode == types.SessionStoreFlushEager ||
		m.pendingCount >= mirrorMaxBatchEntries ||
		m.pendingBytes >= mirrorMaxBatchBytes
	m.mu.Unlock()

	if shouldFlush {
		m.requestFlush()
	}
}

// requestFlush wakes the background worker. Requests coalesce: a pending
// trigger already covers any entries buffered since it was sent.
func (m *sessionMirror) requestFlush() {
	m.startOnce.Do(func() {
		m.wg.Add(1)
		go m.worker()
	})
	select {
	case m.trigger <- struct{}{}:
	default:
	}
}

// worker runs background flushes until Close.
func (m *sessionMirror) worker() {
	defer m.wg.Done()
	for {
		select {
		case <-m.trigger:
			m.Flush()
		case <-m.done:
			return
		}
	}
}

// Flush synchronously writes all buffered entries to the underlying
// SessionStore. Any Append error is reported via onError as a
// MirrorErrorMessage.
func (m *sessionMirror) Flush() {
	m.flushMu.Lock()
	defer m.flushMu.Unlock()

	m.mu.Lock()
	if len(m.pending) == 0 {
		m.mu.Unlock()
		return
	}
	batch := m.pending
	m.pending = make(map[types.SessionKey][]types.SessionStoreEntry)
	m.pendingCount = 0
	m.pendingBytes = 0
	m.mu.Unlock()

	for key, entries := range batch {
		if err := m.store.Append(key, entries); err != nil && m.onError != nil {
			m.onError(&types.MirrorErrorMessage{
				Type:    "mirror_error",
				Key:     key,
				Error:   err.Error(),
				Message: "failed to mirror transcript entries to session store",
			})
		}
	}
}

// Close stops the background worker and flushes any remaining entries.
// It is safe to call more than once.
func (m *sessionMirror) Close() {
	m.closeOnce.Do(func() {
		close(m.done)
		m.wg.Wait()
	})
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.Flush()
}

// parseTranscriptMirrorFrame extracts a SessionKey and entries from a
// transcript_mirror SystemMessage. The CLI sends the transcript file path
// under "filePath" (<configDir>/projects/<projectKey>/<sessionID>.jsonl, or
// <configDir>/projects/<projectKey>/<sessionID>/<subpath>.jsonl for subagent
// transcripts); an explicit "key" object or top-level project_key/session_id
// are also accepted. Returns false if the frame carries no resolvable key or
// no entries.
func parseTranscriptMirrorFrame(sysMsg *types.SystemMessage) (types.SessionKey, []types.SessionStoreEntry, bool) {
	if sysMsg == nil || sysMsg.Data == nil {
		return types.SessionKey{}, nil, false
	}

	var key types.SessionKey
	if rawKey, ok := sysMsg.Data["key"].(map[string]interface{}); ok {
		key.ProjectKey, _ = rawKey["project_key"].(string)
		key.SessionID, _ = rawKey["session_id"].(string)
		key.Subpath, _ = rawKey["subpath"].(string)
	}
	if key.ProjectKey == "" {
		key.ProjectKey, _ = sysMsg.Data["project_key"].(string)
	}
	if key.SessionID == "" {
		key.SessionID, _ = sysMsg.Data["session_id"].(string)
	}
	if key.Subpath == "" {
		key.Subpath, _ = sysMsg.Data["subpath"].(string)
	}
	if key.ProjectKey == "" || key.SessionID == "" {
		if filePath, ok := sysMsg.Data["filePath"].(string); ok {
			key, _ = sessionKeyFromFilePath(filePath)
		}
	}
	if key.ProjectKey == "" || key.SessionID == "" {
		return types.SessionKey{}, nil, false
	}

	rawEntries, ok := sysMsg.Data["entries"].([]interface{})
	if !ok || len(rawEntries) == 0 {
		return key, nil, false
	}

	entries := make([]types.SessionStoreEntry, 0, len(rawEntries))
	for _, item := range rawEntries {
		if m, ok := item.(map[string]interface{}); ok {
			entries = append(entries, types.SessionStoreEntry(m))
		}
	}
	if len(entries) == 0 {
		return key, nil, false
	}

	return key, entries, true
}

// sessionKeyFromFilePath derives a SessionKey from a transcript path of the
// form .../projects/<projectKey>/<sessionID>.jsonl (or .../<sessionID>/<subpath>.jsonl).
func sessionKeyFromFilePath(filePath string) (types.SessionKey, bool) {
	// The CLI emits POSIX-style paths; normalize Windows separators too.
	normalized := strings.ReplaceAll(filePath, "\\", "/")
	idx := strings.LastIndex(normalized, "/projects/")
	if idx < 0 {
		return types.SessionKey{}, false
	}
	parts := strings.Split(normalized[idx+len("/projects/"):], "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return types.SessionKey{}, false
	}

	key := types.SessionKey{ProjectKey: parts[0]}
	if len(parts) == 2 {
		key.SessionID = strings.TrimSuffix(parts[1], ".jsonl")
	} else {
		key.SessionID = parts[1]
		key.Subpath = strings.TrimSuffix(strings.Join(parts[2:], "/"), ".jsonl")
	}
	if key.SessionID == "" || key.Subpath == "" && len(parts) > 2 {
		return types.SessionKey{}, false
	}
	return key, true
}
