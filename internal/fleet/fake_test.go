package fleet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
)

// fakeBrain is an in-memory Brain for tests — exercises the same
// register/roster logic that runs against S3/Tigris, without any network.
type fakeBrain struct {
	mu      sync.Mutex
	objects map[string][]byte
	gets    int // GET count, for asserting cache behavior
}

func newFakeBrain() *fakeBrain { return &fakeBrain{objects: make(map[string][]byte)} }

func (f *fakeBrain) Put(_ context.Context, key string, data []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	f.objects[key] = cp
	return nil
}

func (f *fakeBrain) Get(_ context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	data, ok := f.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	return data, nil
}

func (f *fakeBrain) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objects, key)
	return nil
}

func (f *fakeBrain) List(ctx context.Context, prefix string) ([]string, error) {
	objs, err := f.ListObjects(ctx, prefix)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(objs))
	for i, o := range objs {
		keys[i] = o.Key
	}
	return keys, nil
}

func (f *fakeBrain) ListObjects(_ context.Context, prefix string) ([]ObjectInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var objs []ObjectInfo
	for k, data := range f.objects {
		if strings.HasPrefix(k, prefix) {
			sum := sha256.Sum256(data)
			objs = append(objs, ObjectInfo{Key: k, ETag: hex.EncodeToString(sum[:]), Size: int64(len(data))})
		}
	}
	// Deterministic order so tests that index into the result are stable.
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	return objs, nil
}
