package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// SessionMeta is lightweight metadata for the session list in the UI. The
// transcript itself (the source of truth) lives in Claude's .jsonl; this is
// just titles/timestamps. Persisted as JSON so the list survives restarts.
type SessionMeta struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	LastMessage   string `json:"lastMessage"`
	CreatedAt     int64  `json:"createdAt"`
	LastMessageAt int64  `json:"lastMessageAt"`
	Model         string `json:"model,omitempty"`      // chosen model ("" = CLI default)
	Pinned        bool   `json:"pinned,omitempty"`     // human pinned this chat to the top of the list (per-sprite)
	NoBackup      bool   `json:"noBackup,omitempty"`   // opt this scratch chat OUT of transcript backup to the brain
	NameLocked    bool   `json:"nameLocked,omitempty"` // a chosen title: auto-retitling leaves it alone
}

// metaStore is an in-memory, JSON-file-backed session metadata store.
type metaStore struct {
	path string
	mu   sync.Mutex
	byID map[string]*SessionMeta
}

func newMetaStore(path string) *metaStore {
	s := &metaStore{path: path, byID: make(map[string]*SessionMeta)}
	s.load()
	return s
}

func (s *metaStore) load() {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var list []*SessionMeta
	if json.Unmarshal(data, &list) != nil {
		return
	}
	for _, m := range list {
		s.byID[m.ID] = m
	}
}

// saveLocked persists the store; caller holds the lock.
func (s *metaStore) saveLocked() {
	list := make([]*SessionMeta, 0, len(s.byID))
	for _, m := range s.byID {
		list = append(list, m)
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return
	}
	if data, err := json.MarshalIndent(list, "", "  "); err == nil {
		tmp := s.path + ".tmp"
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = os.Rename(tmp, s.path)
		}
	}
}

// List returns sessions, newest activity first.
func (s *metaStore) List() []*SessionMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]*SessionMeta, 0, len(s.byID))
	for _, m := range s.byID {
		cp := *m
		list = append(list, &cp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].LastMessageAt > list[j].LastMessageAt })
	return list
}

// Create makes a new session with a generated UUID id (used as --session-id).
func (s *metaStore) Create(name string) *SessionMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	if name == "" {
		name = "New chat"
	}
	m := &SessionMeta{ID: newUUID(), Name: name, CreatedAt: now, LastMessageAt: now}
	s.byID[m.ID] = m
	s.saveLocked()
	return m
}

// Rename sets a session's display name (creating the entry if missing).
func (s *metaStore) Rename(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	if m == nil {
		now := time.Now().UnixMilli()
		m = &SessionMeta{ID: id, CreatedAt: now, LastMessageAt: now}
		s.byID[id] = m
	}
	if name != "" {
		m.Name = name
	}
	s.saveLocked()
}

// SetModel records the chosen model for a session (creating the entry if
// missing), so the UI's selector re-initializes correctly across reloads.
func (s *metaStore) SetModel(id, model string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	if m == nil {
		now := time.Now().UnixMilli()
		m = &SessionMeta{ID: id, CreatedAt: now, LastMessageAt: now}
		s.byID[id] = m
	}
	m.Model = model
	s.saveLocked()
}

// SetPinned pins/unpins a session (creating the entry if missing), so it floats to
// the top of this sprite's chat list and survives reloads.
func (s *metaStore) SetPinned(id string, pinned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	if m == nil {
		now := time.Now().UnixMilli()
		m = &SessionMeta{ID: id, CreatedAt: now, LastMessageAt: now}
		s.byID[id] = m
	}
	m.Pinned = pinned
	s.saveLocked()
}

// SetNameLocked marks a session's name as chosen (true) or open to auto-retitling.
func (s *metaStore) SetNameLocked(id string, locked bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.byID[id]; m != nil {
		m.NameLocked = locked
		s.saveLocked()
	}
}

// LockedName returns a session's name when it was chosen, not generated.
func (s *metaStore) LockedName(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.byID[id]; m != nil && m.NameLocked {
		return m.Name, true
	}
	return "", false
}

// SetNoBackup opts a session in/out of transcript backup (creating the entry if
// missing). true = this scratch chat is NOT mirrored to the brain.
func (s *metaStore) SetNoBackup(id string, noBackup bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	if m == nil {
		now := time.Now().UnixMilli()
		m = &SessionMeta{ID: id, CreatedAt: now, LastMessageAt: now}
		s.byID[id] = m
	}
	m.NoBackup = noBackup
	s.saveLocked()
}

// IsBackedUp reports whether a session's transcript should be mirrored to the brain:
// a KNOWN chat (one this sprite tracks / shows in the UI) that hasn't opted out. This
// scopes backup to actual chats — the per-cwd transcript dirs — and excludes Claude's
// subagent / Task-tool and terminal transcripts (which aren't in the store and would
// otherwise 10× the backup with internal noise), as well as chats the human deleted
// (their metadata is gone). A subagent's conclusions live in its parent chat, which is
// backed up, so nothing meaningful is lost.
func (s *metaStore) IsBackedUp(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	return m != nil && !m.NoBackup
}

// Delete removes a session's metadata (transcript is left on disk).
func (s *metaStore) Delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, id)
	s.saveLocked()
}

// EnsureNamed creates the session entry if missing and sets its name (used to
// give dispatched sessions a readable title). Idempotent; won't clobber an
// existing non-empty name with the same value.
func (s *metaStore) EnsureNamed(id, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	m := s.byID[id]
	if m == nil {
		m = &SessionMeta{ID: id, CreatedAt: now, LastMessageAt: now}
		s.byID[id] = m
	}
	if name != "" {
		m.Name = name
	}
	s.saveLocked()
}

// Has reports whether the store already tracks this session id.
func (s *metaStore) Has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.byID[id]
	return ok
}

// Touch updates last-message preview/time, creating the entry if missing.
func (s *metaStore) Touch(id, preview string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byID[id]
	if m == nil {
		now := time.Now().UnixMilli()
		m = &SessionMeta{ID: id, Name: "New chat", CreatedAt: now}
		s.byID[id] = m
	}
	if preview != "" {
		m.LastMessage = preview
	}
	m.LastMessageAt = time.Now().UnixMilli()
	s.saveLocked()
}
