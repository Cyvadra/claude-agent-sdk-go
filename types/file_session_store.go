package types

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FileSessionStore is a SessionStore implementation backed by Claude Code CLI's
// native JSONL session directory layout:
//
//	<configDir>/projects/<projectKey>/<sessionID>.jsonl
//	<configDir>/projects/<projectKey>/<sessionID>/<subpath>.jsonl
//
// It implements SessionConfigDirProvider so that SubprocessCLITransport can
// automatically point CLAUDE_CONFIG_DIR at the same directory.
type FileSessionStore struct {
	configDir string
	mu        sync.RWMutex
	// seen caches the uuids already present in each session file, keyed by
	// file path, so Append does not re-parse a growing file on every call.
	// size records the file size the cache was built from; if the file
	// changed behind our back the cache is rebuilt.
	seen map[string]*fileSeen
}

// fileSeen is the cached uuid set and source file size for one session file.
type fileSeen struct {
	uuids map[string]struct{}
	size  int64
}

// NewFileSessionStore creates a FileSessionStore rooted at configDir.
// If configDir is empty, it falls back to $CLAUDE_CONFIG_DIR, and then ~/.claude.
func NewFileSessionStore(configDir string) (*FileSessionStore, error) {
	if configDir == "" {
		configDir = os.Getenv("CLAUDE_CONFIG_DIR")
	}
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolving home directory: %w", err)
		}
		configDir = filepath.Join(home, ".claude")
	}

	absDir, err := filepath.Abs(configDir)
	if err != nil {
		return nil, fmt.Errorf("resolving config directory %q: %w", configDir, err)
	}

	return &FileSessionStore{
		configDir: filepath.Clean(absDir),
		seen:      make(map[string]*fileSeen),
	}, nil
}

// ConfigDir returns the resolved native Claude config directory path.
func (s *FileSessionStore) ConfigDir() string {
	return s.configDir
}

// projectsDir returns <configDir>/projects.
func (s *FileSessionStore) projectsDir() string {
	return filepath.Join(s.configDir, "projects")
}

// validateSegment rejects empty, absolute, traversal, or control-char path segments.
func validateSegment(name, val string) error {
	if val == "" {
		return fmt.Errorf("%s must not be empty", name)
	}
	if strings.ContainsRune(val, '\x00') || strings.ContainsRune(val, '\\') {
		return fmt.Errorf("%s contains invalid characters: %q", name, val)
	}
	if strings.HasPrefix(val, "/") || filepath.IsAbs(val) {
		return fmt.Errorf("%s must not be an absolute path: %q", name, val)
	}
	for _, part := range strings.Split(val, "/") {
		if part == ".." || part == "." {
			return fmt.Errorf("%s must not contain relative traversal: %q", name, val)
		}
	}
	return nil
}

// isParentPath reports whether a filepath.Rel result escapes upward. It only
// matches ".." as a whole path segment, so names like "..cache" are allowed.
func isParentPath(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveProjectDir validates projectKey and returns <configDir>/projects/<projectKey>.
func (s *FileSessionStore) resolveProjectDir(projectKey string) (string, error) {
	if err := validateSegment("project_key", projectKey); err != nil {
		return "", err
	}
	if strings.ContainsRune(projectKey, '/') {
		return "", fmt.Errorf("project_key must not contain '/': %q", projectKey)
	}
	base := s.projectsDir()
	target := filepath.Join(base, projectKey)
	rel, err := filepath.Rel(base, target)
	if err != nil || isParentPath(rel) {
		return "", fmt.Errorf("project_key escapes projects directory: %q", projectKey)
	}
	return target, nil
}

// resolvePath validates key and returns the JSONL file path for the session or subpath.
func (s *FileSessionStore) resolvePath(key SessionKey) (string, error) {
	projectDir, err := s.resolveProjectDir(key.ProjectKey)
	if err != nil {
		return "", err
	}
	if err := validateSegment("session_id", key.SessionID); err != nil {
		return "", err
	}
	if strings.ContainsRune(key.SessionID, '/') {
		return "", fmt.Errorf("session_id must not contain '/': %q", key.SessionID)
	}

	var target string
	if key.Subpath == "" {
		target = filepath.Join(projectDir, key.SessionID+".jsonl")
	} else {
		if err := validateSegment("subpath", key.Subpath); err != nil {
			return "", err
		}
		sub := key.Subpath
		if !strings.HasSuffix(sub, ".jsonl") {
			sub += ".jsonl"
		}
		target = filepath.Join(projectDir, key.SessionID, filepath.FromSlash(sub))
	}

	rel, err := filepath.Rel(projectDir, target)
	if err != nil || isParentPath(rel) {
		return "", fmt.Errorf("session key escapes project directory")
	}
	return target, nil
}

// Append mirrors a batch of transcript entries to the JSONL file.
// Entries with a non-empty "uuid" field that already exists in the file are skipped.
func (s *FileSessionStore) Append(key SessionKey, entries []SessionStoreEntry) error {
	if len(entries) == 0 {
		return nil
	}

	path, err := s.resolvePath(key)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("creating session directory: %w", err)
	}

	seen, err := s.seenUUIDs(path)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	for _, e := range entries {
		if uuid, ok := e["uuid"].(string); ok && uuid != "" {
			if _, dup := seen[uuid]; dup {
				continue
			}
			seen[uuid] = struct{}{}
		}
		line, err := json.Marshal(e)
		if err != nil {
			return fmt.Errorf("marshaling session entry: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}

	if buf.Len() == 0 {
		return nil
	}

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) // #nosec G304 -- path is validated by sessionFilePath under baseDir
	if err != nil {
		return fmt.Errorf("opening session file: %w", err)
	}
	defer func() { _ = f.Close() }()

	if _, err := f.Write(buf.Bytes()); err != nil {
		return fmt.Errorf("writing session entries: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing session file: %w", err)
	}
	if info, err := f.Stat(); err == nil {
		entry := s.cacheEntry(path)
		entry.size = info.Size()
	}

	return nil
}

// cacheEntry returns the cache entry for path, creating it if absent.
// The caller must hold s.mu.
func (s *FileSessionStore) cacheEntry(path string) *fileSeen {
	if s.seen == nil {
		s.seen = make(map[string]*fileSeen)
	}
	entry := s.seen[path]
	if entry == nil {
		entry = &fileSeen{uuids: make(map[string]struct{})}
		s.seen[path] = entry
	}
	return entry
}

// seenUUIDs returns the cached uuid set for path, rebuilding it from the file
// when the file is new, missing from the cache, or changed since the cache was
// built. The caller must hold s.mu.
func (s *FileSessionStore) seenUUIDs(path string) (map[string]struct{}, error) {
	var size int64
	if info, err := os.Stat(path); err == nil {
		size = info.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat session file: %w", err)
	}

	entry := s.cacheEntry(path)
	if entry.size == size {
		return entry.uuids, nil
	}

	uuids := make(map[string]struct{})
	if size > 0 {
		existing, err := readJSONLFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading existing session entries: %w", err)
		}
		for _, e := range existing {
			if uuid, ok := e["uuid"].(string); ok && uuid != "" {
				uuids[uuid] = struct{}{}
			}
		}
	}
	entry.uuids = uuids
	entry.size = size
	return uuids, nil
}

// Load loads all transcript entries from the session JSONL file.
// Returns nil, nil if the session file does not exist.
func (s *FileSessionStore) Load(key SessionKey) ([]SessionStoreEntry, error) {
	path, err := s.resolvePath(key)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := readJSONLFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading session file: %w", err)
	}
	return entries, nil
}

const (
	// sessionInfoHeadLines is how many leading transcript lines LoadSessionInfo
	// reads (session metadata such as cwd, git branch and the first prompt).
	sessionInfoHeadLines = 64
	// sessionInfoTailLines is how many trailing transcript lines it reads
	// (custom_title, tag and summary entries are appended at the end).
	sessionInfoTailLines = 64
	sessionInfoTailBytes = 256 << 10
)

// LoadSessionInfo reads only the head and tail of the session file, which hold
// the entries used to enrich SDKSessionInfo. It implements SessionInfoLoader.
func (s *FileSessionStore) LoadSessionInfo(key SessionKey) ([]SessionStoreEntry, error) {
	path, err := s.resolvePath(key)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	f, err := os.Open(path) // #nosec G304 -- path is validated by sessionFilePath under baseDir
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading session file: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat session file: %w", err)
	}

	entries := make([]SessionStoreEntry, 0, sessionInfoHeadLines+sessionInfoTailLines)

	reader := bufio.NewReader(f)
	for range sessionInfoHeadLines {
		line, readErr := reader.ReadBytes('\n')
		appendJSONLLine(&entries, line)
		if readErr != nil {
			break
		}
	}

	if info.Size() <= sessionInfoTailBytes {
		return entries, nil
	}
	if _, err := f.Seek(info.Size()-sessionInfoTailBytes, io.SeekStart); err != nil {
		return entries, nil
	}
	tailReader := bufio.NewReader(f)
	// The first line of the tail window is likely partial; skip it unless we
	// are exactly at the start of a line.
	first := true
	var tail [][]byte
	for {
		line, readErr := tailReader.ReadBytes('\n')
		if first {
			first = false
		} else {
			tail = append(tail, line)
		}
		if readErr != nil {
			break
		}
	}
	for _, line := range tail[max(0, len(tail)-sessionInfoTailLines):] {
		appendJSONLLine(&entries, line)
	}

	return entries, nil
}

// appendJSONLLine parses one JSONL line and appends it to entries, skipping
// blank or malformed lines.
func appendJSONLLine(entries *[]SessionStoreEntry, line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	var entry SessionStoreEntry
	if err := json.Unmarshal(trimmed, &entry); err == nil && entry != nil {
		*entries = append(*entries, entry)
	}
}

// readJSONLFile reads JSONL entries using bufio.Reader (no 64 KiB line limit),
// skipping blank lines and tolerating malformed/partial lines.
func readJSONLFile(path string) ([]SessionStoreEntry, error) {
	f, err := os.Open(path) // #nosec G304 -- path is validated by sessionFilePath under baseDir
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	reader := bufio.NewReader(f)
	var entries []SessionStoreEntry

	for {
		line, err := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var entry SessionStoreEntry
			if uErr := json.Unmarshal(trimmed, &entry); uErr == nil && entry != nil {
				entries = append(entries, entry)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
	}

	return entries, nil
}

// ListSessions lists all sessions (*.jsonl files) for a project_key.
// Returns an empty slice if the project directory does not exist.
func (s *FileSessionStore) ListSessions(projectKey string) ([]SessionStoreListEntry, error) {
	projectDir, err := s.resolveProjectDir(projectKey)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	dirEntries, err := os.ReadDir(projectDir)
	if errors.Is(err, os.ErrNotExist) {
		return []SessionStoreListEntry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading project directory: %w", err)
	}

	result := make([]SessionStoreListEntry, 0, len(dirEntries))
	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		result = append(result, SessionStoreListEntry{
			SessionID: strings.TrimSuffix(name, ".jsonl"),
			Mtime:     info.ModTime().UnixMilli(),
		})
	}

	return result, nil
}

// ListSessionSummaries returns nil because native CLI transcripts store metadata
// inline in their JSONL entries.
func (s *FileSessionStore) ListSessionSummaries(projectKey string) ([]SessionSummaryEntry, error) {
	if _, err := s.resolveProjectDir(projectKey); err != nil {
		return nil, err
	}
	return nil, nil
}

// Delete removes a session JSONL file and, when Subpath is empty, cascades to
// remove the session's subagent directory (<sessionID>/).
func (s *FileSessionStore) Delete(key SessionKey) error {
	path, err := s.resolvePath(key)
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing session file: %w", err)
	}
	delete(s.seen, path)

	if key.Subpath == "" {
		projectDir, err := s.resolveProjectDir(key.ProjectKey)
		if err != nil {
			return err
		}
		subDir := filepath.Join(projectDir, key.SessionID)
		if err := os.RemoveAll(subDir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing session subkeys directory: %w", err)
		}
		for p := range s.seen {
			if p == subDir || strings.HasPrefix(p, subDir+string(filepath.Separator)) {
				delete(s.seen, p)
			}
		}
	}

	return nil
}

// ListSubkeys lists all subpath keys (*.jsonl files) under <projectKey>/<sessionID>/.
func (s *FileSessionStore) ListSubkeys(key SessionListSubkeysKey) ([]string, error) {
	projectDir, err := s.resolveProjectDir(key.ProjectKey)
	if err != nil {
		return nil, err
	}
	if err := validateSegment("session_id", key.SessionID); err != nil {
		return nil, err
	}
	if strings.ContainsRune(key.SessionID, '/') {
		return nil, fmt.Errorf("session_id must not contain '/': %q", key.SessionID)
	}

	sessionDir := filepath.Join(projectDir, key.SessionID)

	s.mu.RLock()
	defer s.mu.RUnlock()

	if _, err := os.Stat(sessionDir); errors.Is(err, os.ErrNotExist) {
		return []string{}, nil
	} else if err != nil {
		return nil, fmt.Errorf("stat session subkeys directory: %w", err)
	}

	var subkeys []string
	err = filepath.WalkDir(sessionDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		rel, err := filepath.Rel(sessionDir, p)
		if err != nil {
			return err
		}
		sub := strings.TrimSuffix(filepath.ToSlash(rel), ".jsonl")
		subkeys = append(subkeys, sub)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walking session subkeys: %w", err)
	}

	return subkeys, nil
}
