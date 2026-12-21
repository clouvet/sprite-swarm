package fleet

import "context"

// Object is a key/value pair in the brain.
type Object struct {
	Key  string
	Data []byte
}

// ObjectInfo is a listed object's key plus the cheap change-detection metadata the
// S3 ListObjectsV2 response already carries (ETag + Size). It lets callers skip a
// GET for an object whose content hasn't changed since they last fetched it, at no
// extra request cost — the metadata rides along on the LIST we already do.
type ObjectInfo struct {
	Key  string
	ETag string // S3 entity tag; changes iff the object's bytes change
	Size int64
}

// Brain is the storage capability the fleet needs: write your own keys, read
// any key, list a prefix. Kept as an interface so the roster/registration logic
// is testable against an in-memory fake and the live S3/Tigris client is one
// swappable implementation (DESIGN §4: derive-the-index over per-writer keys).
type Brain interface {
	Put(ctx context.Context, key string, data []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	List(ctx context.Context, prefix string) ([]string, error)
	// ListObjects is List with per-object ETag/Size, so callers can skip GETs for
	// unchanged objects without a second round trip.
	ListObjects(ctx context.Context, prefix string) ([]ObjectInfo, error)
	Delete(ctx context.Context, key string) error
}
