// Package blob is the platform's object-storage seam: opaque bytes at string
// keys, behind the one interface every backend must satisfy (AGENTS.md:
// backend variability lives behind an interface with one shared contract
// suite — internal/blob/blobtest). The first consumer is the skills registry
// (docs/plan/06_skills.md), which stores canonical skill-version archives at
// `skills/{skill_id}/{version}.zip`; the key namespace deliberately leaves
// room for later surfaces (the deferred Files API) to share the store.
package blob

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
)

// ErrNotFound reports a Get of a key that has no object. Implementations wrap
// it so callers can errors.Is across backends.
var ErrNotFound = errors.New("blob: object not found")

// FilesKey is the object-storage key a new Files-API file's bytes are written
// at — the `files/{file_id}` namespace this package's doc reserves. It lives
// here, not in a feature package (unlike skills' own BlobKey), because it has
// no home package: the api registry, the executor's outputs harvest and the
// dream runner all write files objects.
//
// It names where a writer puts bytes, never where a reader finds them. Since
// #578 a session's copy of an upload is a files row of its own that names the
// upload's key in object_key, so every reader reads store.FileObjectKeySQL,
// which spells this same layout in SQL for every row that owns its object.
func FilesKey(id string) string { return "files/" + id }

// NewSessionCheckpointKey allocates one immutable upload. The marker names
// the winning version. Migration 0090 retires superseded versions.
func NewSessionCheckpointKey(sessionID string) string {
	return "workspace/" + sessionID + "/checkpoints/" + rand.Text() + ".tar.gz"
}

// SessionCheckpointKey names the legacy reusable object. Session deletion
// continues to sweep this key, including uploads made by older executors.
func SessionCheckpointKey(sessionID string) string {
	return "workspace/" + sessionID + "/checkpoint.tar.gz"
}

// Store is the object-storage contract. Keys are opaque non-empty strings;
// "/" separators are conventional namespacing, not directories.
type Store interface {
	// Put stores exactly size bytes from r at key, overwriting any existing
	// object: a reader with fewer bytes than size is an error, and bytes
	// beyond size are never read. contentType is stored as object metadata
	// for HTTP consumers.
	Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error

	// Get returns the object's bytes and size. A missing key is ErrNotFound
	// from Get itself, never deferred to the first Read. The caller closes
	// the reader.
	Get(ctx context.Context, key string) (io.ReadCloser, int64, error)

	// Delete removes the object at key. Deleting a missing key is not an
	// error: a crashed-and-retried delete must converge, not flap.
	Delete(ctx context.Context, key string) error
}
