// Package artifacts stores content-addressed blobs: large payloads which
// would bloat an engine row are written once to the store and referenced by
// their sha256 digest. A reference is the whole handle: "sha256:<hex>".
//
// The store is content-addressed, so putting the same bytes twice is free,
// and a reference which verifies is complete: no other metadata is needed
// to fetch it.
package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrNotFound reports a reference the store does not hold.
var ErrNotFound = errors.New("artifact not found")

// Store is a directory of content-addressed blobs on the local filesystem.
type Store struct {
	dir string
}

// Open returns the store rooted at dir, creating it if needed.
func Open(dir string) (*Store, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, errors.New("artifacts dir is required")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("artifacts dir %s: %w", dir, err)
	}
	return &Store{dir: dir}, nil
}

// Dir returns the root directory of the store.
func (s *Store) Dir() string { return s.dir }

// Put writes data to the store and returns its reference. It is idempotent:
// the same bytes always produce the same reference, and storing them again
// leaves the store unchanged.
func (s *Store) Put(ctx context.Context, data []byte) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	ref := "sha256:" + hex.EncodeToString(sum[:])
	name, err := s.path(ref)
	if err != nil {
		return "", err
	}
	// Content-addressed: a reference which is already on disk is the data.
	if _, err := os.Stat(name); err == nil {
		return ref, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("stat %s: %w", name, err)
	}
	tmp, err := os.CreateTemp(s.dir, "put-*")
	if err != nil {
		return "", fmt.Errorf("create temp artifact: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return "", fmt.Errorf("write artifact: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close artifact: %w", err)
	}
	if err := os.Rename(tmp.Name(), name); err != nil {
		return "", fmt.Errorf("store artifact: %w", err)
	}
	return ref, nil
}

// Get returns the bytes the reference names. The reference is checked before
// it touches the filesystem: a reference which arrives through an engine
// variable is untrusted input.
func (s *Store) Get(ctx context.Context, ref string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name, err := s.path(ref)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, ref)
		}
		return nil, fmt.Errorf("read artifact %s: %w", ref, err)
	}
	return data, nil
}

// path maps a reference to its file. A reference which is not exactly a
// sha256 hex digest is rejected before it touches the filesystem.
func (s *Store) path(ref string) (string, error) {
	hexPart, ok := strings.CutPrefix(ref, "sha256:")
	if !ok || !validRef(hexPart) {
		return "", fmt.Errorf("invalid artifact reference %q", ref)
	}
	return filepath.Join(s.dir, hexPart), nil
}

// ParseRef reports whether ref is a well-formed artifact reference. Workers
// use it to recognise a reference in a payload without holding a store.
func ParseRef(ref string) bool {
	hexPart, ok := strings.CutPrefix(ref, "sha256:")
	return ok && validRef(hexPart)
}

func validRef(hexPart string) bool {
	if len(hexPart) != 64 {
		return false
	}
	for _, c := range hexPart {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
