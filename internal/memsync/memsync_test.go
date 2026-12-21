package memsync

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// countingStore is an in-memory memsync.Store that records how many GETs happen,
// so a test can assert that unchanged files are not re-fetched.
type countingStore struct {
	data map[string][]byte
	etag map[string]string
	gets int
}

func newCountingStore() *countingStore {
	return &countingStore{data: map[string][]byte{}, etag: map[string]string{}}
}

func (s *countingStore) set(key, etag string, body string) {
	s.data[key] = []byte(body)
	s.etag[key] = etag
}

func (s *countingStore) List(_ context.Context, prefix string) ([]string, error) {
	objs, _ := s.ListObjects(context.Background(), prefix)
	keys := make([]string, len(objs))
	for i, o := range objs {
		keys[i] = o.Key
	}
	return keys, nil
}

func (s *countingStore) ListObjects(_ context.Context, prefix string) ([]ObjectInfo, error) {
	var objs []ObjectInfo
	for k, d := range s.data {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			objs = append(objs, ObjectInfo{Key: k, ETag: s.etag[k], Size: int64(len(d))})
		}
	}
	return objs, nil
}

func (s *countingStore) Get(_ context.Context, key string) ([]byte, error) {
	s.gets++
	d, ok := s.data[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	return d, nil
}

func (s *countingStore) Put(_ context.Context, key string, data []byte) error {
	s.data[key] = append([]byte(nil), data...)
	return nil
}

func (s *countingStore) Delete(_ context.Context, key string) error {
	delete(s.data, key)
	delete(s.etag, key)
	return nil
}

func TestPullOnceSkipsUnchanged(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := newCountingStore()
	// Two peer files and one of our own (which must never be pulled).
	store.set(brainPrefix+"peerA/note.md", "e1", "alpha")
	store.set(brainPrefix+"peerB/note.md", "e1", "beta")
	store.set(brainPrefix+"self/mine.md", "e1", "should-not-pull")

	pulled := map[string]string{}

	// First pull: both peer files are new -> 2 GETs, own namespace skipped.
	if changed := pullOnce(ctx, store, dir, "self", pulled); !changed {
		t.Fatal("first pull should report a change")
	}
	if store.gets != 2 {
		t.Fatalf("first pull: want 2 GETs, got %d", store.gets)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "peerA", "note.md")); err != nil || string(b) != "alpha" {
		t.Fatalf("peerA not written correctly: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "self", "mine.md")); !os.IsNotExist(err) {
		t.Fatal("own namespace must not be pulled from the brain")
	}

	// Second pull with nothing changed: zero GETs.
	store.gets = 0
	if changed := pullOnce(ctx, store, dir, "self", pulled); changed {
		t.Fatal("unchanged pull should report no change")
	}
	if store.gets != 0 {
		t.Fatalf("unchanged pull: want 0 GETs, got %d", store.gets)
	}

	// Change one peer file (new ETag): exactly one GET.
	store.set(brainPrefix+"peerA/note.md", "e2", "alpha-v2")
	store.gets = 0
	if changed := pullOnce(ctx, store, dir, "self", pulled); !changed {
		t.Fatal("pull after an edit should report a change")
	}
	if store.gets != 1 {
		t.Fatalf("after one edit: want 1 GET, got %d", store.gets)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "peerA", "note.md")); string(b) != "alpha-v2" {
		t.Fatalf("peerA not updated: %q", b)
	}

	// Delete a peer file from the brain: its ETag is forgotten (no GET), and if a
	// same-named key reappears it is pulled fresh.
	store.Delete(ctx, brainPrefix+"peerB/note.md")
	store.gets = 0
	pullOnce(ctx, store, dir, "self", pulled)
	if _, ok := pulled[brainPrefix+"peerB/note.md"]; ok {
		t.Fatal("deleted key should be dropped from the pulled cache")
	}
	store.set(brainPrefix+"peerB/note.md", "e3", "beta-again")
	store.gets = 0
	pullOnce(ctx, store, dir, "self", pulled)
	if store.gets != 1 {
		t.Fatalf("reappeared key: want 1 GET, got %d", store.gets)
	}
}
