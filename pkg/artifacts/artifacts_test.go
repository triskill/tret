package artifacts

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPutGetRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	data := []byte("hello blobs")
	ref, err := store.Put(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	if !ParseRef(ref) {
		t.Fatalf("reference %q does not parse", ref)
	}
	got, err := store.Get(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("got %q, want %q", got, data)
	}
}

func TestPutIsContentAddressedAndIdempotent(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := store.Put(ctx, []byte("same bytes"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Put(ctx, []byte("same bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("same content produced %q and %q", first, second)
	}
	other, err := store.Put(ctx, []byte("other bytes"))
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Fatal("different content produced the same reference")
	}
	entries, err := os.ReadDir(store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("store holds %d files, want 2", len(entries))
	}
}

func TestConcurrentPutOfSameContent(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const workers = 8
	var wg sync.WaitGroup
	refs := make([]string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ref, err := store.Put(ctx, []byte("shared payload"))
			if err != nil {
				t.Error(err)
				return
			}
			refs[i] = ref
		}(i)
	}
	wg.Wait()
	for _, ref := range refs {
		if ref != refs[0] {
			t.Fatalf("concurrent puts disagree: %q vs %q", ref, refs[0])
		}
	}
}

func TestGetRejectsUnknownAndMalformedReferences(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	missing := "sha256:" + strings.Repeat("a", 64)
	_, err = store.Get(ctx, missing)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing reference: %v", err)
	}
	for _, bad := range []string{
		"", "sha256:", "sha256:abc", "sha256:" + strings.Repeat("A", 64),
		"sha256:" + strings.Repeat("g", 64), "sha512:" + strings.Repeat("a", 128),
		"../escape", "sha256:" + strings.Repeat("a", 63) + "\n",
	} {
		if _, err := store.Get(ctx, bad); err == nil {
			t.Fatalf("malformed reference %q was accepted", bad)
		}
	}
	// A path traversal attempt must not create or read outside the store.
	if _, err := os.Stat(filepath.Join(store.Dir(), "..", "escape")); err == nil {
		t.Fatal("reference escaped the store directory")
	}
}

func TestOpenRejectsEmptyDir(t *testing.T) {
	if _, err := Open("  "); err == nil {
		t.Fatal("empty dir was accepted")
	}
}

func TestCancelledContext(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Put(ctx, []byte("x")); err == nil {
		t.Fatal("put succeeded on a cancelled context")
	}
	ref, err := store.Put(context.Background(), []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, ref); err == nil {
		t.Fatal("get succeeded on a cancelled context")
	}
}
