package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestLockedNameSurvivesRetitleAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	s := &Server{store: newMetaStore(path)}
	s.store.EnsureNamed("s1", "Spriteshift work")
	s.store.SetNameLocked("s1", true)

	// Retitle returns the chosen name without generating one.
	rec := httptest.NewRecorder()
	s.retitle(rec, httptest.NewRequest(http.MethodPost, "/api/sessions/s1/retitle", nil), "s1")
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got["name"] != "Spriteshift work" {
		t.Fatalf("retitle = %d %q, want the locked name", rec.Code, rec.Body.String())
	}

	if name, ok := newMetaStore(path).LockedName("s1"); !ok || name != "Spriteshift work" {
		t.Fatalf("lock did not persist across reload: %q %v", name, ok)
	}

	s.store.SetNameLocked("s1", false)
	if _, ok := s.store.LockedName("s1"); ok {
		t.Fatalf("unlocked name still reported as locked")
	}
}
