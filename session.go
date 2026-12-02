package claude

import (
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/schlunsen/claude-agent-sdk-go/types"
)

// ForkSessionResult contains the result of forking a session.
type ForkSessionResult struct {
	// SessionID is the new session's unique identifier.
	SessionID string `json:"session_id"`
}

// ListSessions lists sessions from a SessionStore for a given project key.
// Results are sorted by last-modified time (newest first).
// Use limit and offset for pagination (0 for limit means no limit).
func ListSessions(store types.SessionStore, projectKey string, limit, offset int) ([]types.SDKSessionInfo, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}

	entries, err := store.ListSessions(projectKey)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}

	// Sort by mtime descending (newest first)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Mtime > entries[j].Mtime
	})

	// Apply offset
	if offset > 0 {
		if offset >= len(entries) {
			return []types.SDKSessionInfo{}, nil
		}
		entries = entries[offset:]
	}

	// Apply limit
	if limit > 0 && limit < len(entries) {
		entries = entries[:limit]
	}

	// Enrich with summary data if available
	summaries, _ := store.ListSessionSummaries(projectKey)
	summaryMap := make(map[string]types.SessionSummaryEntry, len(summaries))
	for _, s := range summaries {
		summaryMap[s.SessionID] = s
	}

	result := make([]types.SDKSessionInfo, 0, len(entries))
	for _, e := range entries {
		info := types.SDKSessionInfo{
			SessionID:    e.SessionID,
			LastModified: e.Mtime,
		}

		enrichSessionInfo(store, projectKey, &info, summaryMap)
		result = append(result, info)
	}

	return result, nil
}

// GetSessionInfo retrieves metadata for a single session from a SessionStore.
// Returns nil if the session doesn't exist.
func GetSessionInfo(store types.SessionStore, projectKey, sessionID string) (*types.SDKSessionInfo, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}

	entries, err := store.ListSessions(projectKey)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}

	for _, e := range entries {
		if e.SessionID == sessionID {
			info := &types.SDKSessionInfo{
				SessionID:    e.SessionID,
				LastModified: e.Mtime,
			}

			summaries, _ := store.ListSessionSummaries(projectKey)
			summaryMap := make(map[string]types.SessionSummaryEntry, len(summaries))
			for _, s := range summaries {
				summaryMap[s.SessionID] = s
			}

			enrichSessionInfo(store, projectKey, info, summaryMap)
			return info, nil
		}
	}

	return nil, nil
}

// GetSessionMessages retrieves the conversation messages from a session transcript.
// Messages are returned in chronological order.
// Use limit and offset for pagination (0 for limit means no limit).
func GetSessionMessages(store types.SessionStore, projectKey, sessionID string, limit, offset int) ([]types.SessionMessage, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	}

	rawEntries, err := store.Load(key)
	if err != nil {
		return nil, fmt.Errorf("loading session: %w", err)
	}
	if rawEntries == nil {
		return nil, nil
	}

	var messages []types.SessionMessage
	for _, entry := range rawEntries {
		msg, ok := parseSessionMessage(entry, sessionID)
		if ok {
			messages = append(messages, msg)
		}
	}

	// Apply offset
	if offset > 0 {
		if offset >= len(messages) {
			return []types.SessionMessage{}, nil
		}
		messages = messages[offset:]
	}

	// Apply limit
	if limit > 0 && limit < len(messages) {
		messages = messages[:limit]
	}

	return messages, nil
}

// ListSubagents lists all subagent IDs for a session.
func ListSubagents(store types.SessionStore, projectKey, sessionID string) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}

	subkeys, err := store.ListSubkeys(types.SessionListSubkeysKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	})
	if err != nil {
		return nil, fmt.Errorf("listing subkeys: %w", err)
	}

	return subkeys, nil
}

// GetSubagentMessages retrieves conversation messages from a subagent transcript.
// The agentID corresponds to the subpath key (e.g., "subagents/agent-{id}").
func GetSubagentMessages(store types.SessionStore, projectKey, sessionID, agentID string, limit, offset int) ([]types.SessionMessage, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
		Subpath:    agentID,
	}

	rawEntries, err := store.Load(key)
	if err != nil {
		return nil, fmt.Errorf("loading subagent session: %w", err)
	}
	if rawEntries == nil {
		return nil, nil
	}

	var messages []types.SessionMessage
	for _, entry := range rawEntries {
		msg, ok := parseSessionMessage(entry, sessionID)
		if ok {
			messages = append(messages, msg)
		}
	}

	// Apply offset
	if offset > 0 {
		if offset >= len(messages) {
			return []types.SessionMessage{}, nil
		}
		messages = messages[offset:]
	}

	// Apply limit
	if limit > 0 && limit < len(messages) {
		messages = messages[:limit]
	}

	return messages, nil
}

// RenameSession sets a custom title for a session by appending a title entry.
func RenameSession(store types.SessionStore, projectKey, sessionID, title string) error {
	if store == nil {
		return fmt.Errorf("session store is nil")
	}

	entry := types.SessionStoreEntry{
		"type":         "custom_title",
		"custom_title": title,
		"session_id":   sessionID,
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	}

	return store.Append(key, []types.SessionStoreEntry{entry})
}

// TagSession sets a tag on a session by appending a tag entry.
// Pass an empty string to clear the tag.
func TagSession(store types.SessionStore, projectKey, sessionID, tag string) error {
	if store == nil {
		return fmt.Errorf("session store is nil")
	}

	entry := types.SessionStoreEntry{
		"type":       "tag",
		"tag":        tag,
		"session_id": sessionID,
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	}

	return store.Append(key, []types.SessionStoreEntry{entry})
}

// DeleteSession deletes a session and all its subagent transcripts.
func DeleteSession(store types.SessionStore, projectKey, sessionID string) error {
	if store == nil {
		return fmt.Errorf("session store is nil")
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	}

	return store.Delete(key)
}

// ForkSession creates a new session by copying entries from an existing session.
// If upToMessageID is non-empty, only entries up to and including that message are copied.
// If title is non-empty, a custom title entry is appended to the new session.
func ForkSession(store types.SessionStore, projectKey, sessionID, newSessionID string, upToMessageID, title string) (*ForkSessionResult, error) {
	if store == nil {
		return nil, fmt.Errorf("session store is nil")
	}
	if newSessionID == "" {
		return nil, fmt.Errorf("new session ID must not be empty")
	}

	srcKey := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  sessionID,
	}

	entries, err := store.Load(srcKey)
	if err != nil {
		return nil, fmt.Errorf("loading source session: %w", err)
	}
	if entries == nil {
		return nil, fmt.Errorf("source session not found: %s", sessionID)
	}

	// Filter entries if upToMessageID is specified
	if upToMessageID != "" {
		var filtered []types.SessionStoreEntry
		found := false
		for _, entry := range entries {
			filtered = append(filtered, entry)
			if uuid, ok := entry["uuid"].(string); ok && uuid == upToMessageID {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("message %q not found in session %s", upToMessageID, sessionID)
		}
		entries = filtered
	}

	// Write to new session
	dstKey := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  newSessionID,
	}

	if err := store.Append(dstKey, entries); err != nil {
		return nil, fmt.Errorf("writing forked session: %w", err)
	}

	// Add custom title if specified
	if title != "" {
		titleEntry := types.SessionStoreEntry{
			"type":         "custom_title",
			"custom_title": title,
			"session_id":   newSessionID,
		}
		if err := store.Append(dstKey, []types.SessionStoreEntry{titleEntry}); err != nil {
			return nil, fmt.Errorf("writing fork title: %w", err)
		}
	}

	return &ForkSessionResult{SessionID: newSessionID}, nil
}

// maxProjectKeyLength is the longest directory name the CLI uses for a
// project; longer paths are truncated and suffixed with a hash.
const maxProjectKeyLength = 200

// ProjectKeyForDirectory returns the project key the Claude Code CLI uses for a
// directory: every character outside [a-zA-Z0-9] becomes '-', and paths longer
// than 200 characters are truncated and suffixed with "-<base36 hash>".
func ProjectKeyForDirectory(dir string) string {
	if dir == "" {
		return "default"
	}
	dir = filepath.Clean(dir)
	result := make([]byte, 0, len(dir))
	for i := 0; i < len(dir); i++ {
		c := dir[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			result = append(result, c)
		} else {
			result = append(result, '-')
		}
	}
	key := string(result)
	if len(key) <= maxProjectKeyLength {
		return key
	}
	// The CLI hashes the sanitized path with the Java-style string hash and
	// encodes the absolute value in base 36.
	h := int64(dirPathHash(key))
	if h < 0 {
		h = -h
	}
	return key[:maxProjectKeyLength] + "-" + strconv.FormatInt(h, 36)
}

// dirPathHash computes the 32-bit Java-style string hash the CLI uses for
// long project directory names.
func dirPathHash(s string) int32 {
	var h int32
	for i := 0; i < len(s); i++ {
		h = (h << 5) - h + int32(s[i])
	}
	return h
}

// enrichSessionInfo populates metadata on info from summaryMap and from the
// session's transcript entries (custom_title, tag, summary, first_prompt,
// git_branch, cwd, created_at).
func enrichSessionInfo(store types.SessionStore, projectKey string, info *types.SDKSessionInfo, summaryMap map[string]types.SessionSummaryEntry) {
	if summary, ok := summaryMap[info.SessionID]; ok {
		if s, ok := summary.Data["summary"].(string); ok {
			info.Summary = s
		}
		if t, ok := summary.Data["custom_title"].(string); ok && t != "" {
			title := t
			info.CustomTitle = &title
		}
	}

	key := types.SessionKey{
		ProjectKey: projectKey,
		SessionID:  info.SessionID,
	}
	// Prefer a bounded read when the store supports it, so listing sessions
	// does not load every transcript in full.
	var entries []types.SessionStoreEntry
	var err error
	if loader, ok := store.(types.SessionInfoLoader); ok {
		entries, err = loader.LoadSessionInfo(key)
	} else {
		entries, err = store.Load(key)
	}
	if err != nil || len(entries) == 0 {
		return
	}

	for _, entry := range entries {
		entryType, _ := entry["type"].(string)

		switch entryType {
		case "custom_title", "custom-title":
			if t, ok := entry["custom_title"].(string); ok && t != "" {
				title := t
				info.CustomTitle = &title
			} else if t, ok := entry["customTitle"].(string); ok && t != "" {
				title := t
				info.CustomTitle = &title
			}
		case "tag":
			if tag, ok := entry["tag"].(string); ok {
				if tag == "" {
					info.Tag = nil
				} else {
					t := tag
					info.Tag = &t
				}
			}
		case "summary":
			if s, ok := entry["summary"].(string); ok && s != "" {
				info.Summary = s
			}
		case "user":
			if info.FirstPrompt == nil {
				if prompt := extractPromptText(entry["message"]); prompt != "" {
					p := prompt
					info.FirstPrompt = &p
				}
			}
		}

		if info.GitBranch == nil {
			if b, ok := entry["gitBranch"].(string); ok && b != "" {
				branch := b
				info.GitBranch = &branch
			} else if b, ok := entry["git_branch"].(string); ok && b != "" {
				branch := b
				info.GitBranch = &branch
			}
		}

		if info.CWD == nil {
			if cwd, ok := entry["cwd"].(string); ok && cwd != "" {
				c := cwd
				info.CWD = &c
			}
		}

		if ts, ok := parseTimestampMillis(entry["timestamp"]); ok {
			if info.CreatedAt == nil || ts < *info.CreatedAt {
				v := ts
				info.CreatedAt = &v
			}
		}
	}

	if info.Summary == "" {
		if info.CustomTitle != nil && *info.CustomTitle != "" {
			info.Summary = *info.CustomTitle
		} else if info.FirstPrompt != nil && *info.FirstPrompt != "" {
			info.Summary = *info.FirstPrompt
		}
	}
}

// extractPromptText extracts plain text from a transcript user message field.
func extractPromptText(msg interface{}) string {
	switch m := msg.(type) {
	case string:
		return strings.TrimSpace(m)
	case map[string]interface{}:
		if content, ok := m["content"]; ok {
			switch c := content.(type) {
			case string:
				return strings.TrimSpace(c)
			case []interface{}:
				for _, item := range c {
					if block, ok := item.(map[string]interface{}); ok {
						if text, ok := block["text"].(string); ok && strings.TrimSpace(text) != "" {
							return strings.TrimSpace(text)
						}
					}
				}
			}
		}
	}
	return ""
}

// parseTimestampMillis parses an ISO-8601 string or numeric timestamp into Unix epoch milliseconds.
func parseTimestampMillis(v interface{}) (int64, bool) {
	switch ts := v.(type) {
	case string:
		if ts == "" {
			return 0, false
		}
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return t.UnixMilli(), true
		}
		if t, err := time.Parse(time.RFC3339, ts); err == nil {
			return t.UnixMilli(), true
		}
	case float64:
		if ts > 0 {
			return int64(ts), true
		}
	case int64:
		if ts > 0 {
			return ts, true
		}
	}
	return 0, false
}

// parseSessionMessage extracts a SessionMessage from a raw store entry.
// Returns the message and true if the entry is a user or assistant message.
func parseSessionMessage(entry types.SessionStoreEntry, sessionID string) (types.SessionMessage, bool) {
	msgType, _ := entry["type"].(string)
	if msgType != "user" && msgType != "assistant" {
		return types.SessionMessage{}, false
	}

	msg := types.SessionMessage{
		Type:      msgType,
		SessionID: sessionID,
		Message:   entry["message"],
	}

	if uuid, ok := entry["uuid"].(string); ok {
		msg.UUID = uuid
	}

	if parentID, ok := entry["parent_tool_use_id"].(string); ok {
		msg.ParentToolUseID = &parentID
	}

	return msg, true
}
