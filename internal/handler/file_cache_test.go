package handler

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestFileCacheCompleteReadsOnly(t *testing.T) {
	c, err := newFileCache(t.TempDir(), 1024, 0)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	fetch := func() (io.ReadCloser, error) { calls.Add(1); return io.NopCloser(strings.NewReader("immutable")), nil }
	ctx := context.Background()
	r, _ := c.open(ctx, "cid/path", fetch)
	r.Read(make([]byte, 2))
	r.Close() // interrupted download must not be cached
	for i := 0; i < 2; i++ {
		r, err = c.open(ctx, "cid/path", fetch)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil || string(b) != "immutable" {
			t.Fatalf("read: %q %v", b, err)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("fetches: %d", calls.Load())
	}
	// Same directory CID but a different variant cannot reuse original bytes.
	r, _ = c.open(ctx, "cid/mask", fetch)
	io.ReadAll(r)
	r.Close()
	if calls.Load() != 3 {
		t.Fatal("variants shared a cache entry")
	}
	if c.active != 0 {
		t.Fatal("writer reservation leaked")
	}
}

type failingFile struct{ done bool }

func (f *failingFile) Read(p []byte) (int, error) {
	if !f.done {
		f.done = true
		return copy(p, "partial"), errors.New("upstream failed")
	}
	return 0, io.EOF
}
func (*failingFile) Close() error { return nil }

func TestFileCacheFailureOversizeCancellationAndRestart(t *testing.T) {
	dir := t.TempDir()
	c, _ := newFileCache(dir, 64, 0)
	for _, kind := range []string{"error", "large", "cancel"} {
		ctx, cancel := context.WithCancel(context.Background())
		fetch := func() (io.ReadCloser, error) {
			if kind == "error" {
				return &failingFile{}, nil
			}
			return io.NopCloser(strings.NewReader(strings.Repeat("x", 65))), nil
		}
		r, err := c.open(ctx, kind, fetch)
		if err != nil {
			t.Fatal(err)
		}
		if kind == "cancel" {
			cancel()
		}
		b, readErr := io.ReadAll(r)
		r.Close()
		cancel()
		if kind == "error" && readErr == nil {
			t.Fatal("upstream error lost")
		}
		if kind == "large" && len(b) != 65 {
			t.Fatal("large download truncated")
		}
		if len(c.entries) != 0 || c.active != 0 {
			t.Fatal("failed/incomplete read cached")
		}
		files, _ := os.ReadDir(dir)
		if len(files) != 0 {
			t.Fatal("partial file leaked")
		}
	}
	r, _ := c.open(context.Background(), "complete", func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("ok")), nil })
	io.ReadAll(r)
	r.Close()
	if len(c.entries) != 1 {
		t.Fatal("completed read not cached")
	}
	if _, err := newFileCache(dir, 64, 0); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 0 {
		t.Fatal("startup retained old files")
	}
}

func TestFileCacheConcurrentReadsAndDiskBudget(t *testing.T) {
	dir := t.TempDir()
	c, _ := newFileCache(dir, 256, 0)
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			want := strings.Repeat(fmt.Sprint(i%8), 64)
			for j := 0; j < 4; j++ {
				r, err := c.open(context.Background(), fmt.Sprint(i%8), func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(want)), nil })
				if err != nil {
					t.Error(err)
					return
				}
				b, err := io.ReadAll(r)
				r.Close()
				if err != nil || string(b) != want {
					t.Errorf("wrong cached body: %v", err)
				}
			}
		}(i)
	}
	wg.Wait()
	var bytes int64
	filepath.WalkDir(dir, func(_ string, f fs.DirEntry, _ error) error {
		if !f.IsDir() {
			info, _ := f.Info()
			bytes += info.Size()
		}
		return nil
	})
	if bytes > c.limit || bytes != c.bytes || c.active != 0 {
		t.Fatalf("budget: disk=%d indexed=%d active=%d", bytes, c.bytes, c.active)
	}
}

func TestFileCacheRetainsBudgetForSlowReader(t *testing.T) {
	c, _ := newFileCache(t.TempDir(), 64, 0)
	fetch := func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("small")), nil }
	r, _ := c.open(context.Background(), "a", fetch)
	io.ReadAll(r)
	r.Close()
	held, _ := c.open(context.Background(), "a", fetch)
	r, _ = c.open(context.Background(), "b", fetch)
	io.ReadAll(r)
	r.Close()
	if len(c.entries) != 1 {
		t.Fatal("evicted a file with an active reader")
	}
	b, err := io.ReadAll(held)
	held.Close()
	held.Close()
	if err != nil || string(b) != "small" {
		t.Fatalf("held file: %q %v", b, err)
	}
	r, _ = c.open(context.Background(), "b", fetch)
	io.ReadAll(r)
	r.Close()
	if len(c.entries) != 1 || c.active != 0 {
		t.Fatal("eviction/reservation broken after closing reader")
	}
}

func fillFileCache(t *testing.T, c *fileCache, key, body string) {
	t.Helper()
	r, err := c.open(context.Background(), key, func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); err != nil {
		t.Fatal(err)
	}
	r.Close()
}

func TestFileCacheEntryCap(t *testing.T) {
	// 64 MiB leaves room for the 2 MiB a writer reserves: only the cap evicts.
	c, _ := newFileCache(t.TempDir(), 64<<20, 3)
	for i := 0; i < 10; i++ {
		fillFileCache(t, c, fmt.Sprint(i), "x")
	}
	if len(c.entries) != 3 || c.lru.Len() != 3 {
		t.Fatalf("entries=%d, want the cap of 3", len(c.entries))
	}
	// The most recent three stay; the rest went least recently used first.
	for i := 7; i < 10; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprint(i)))
		if c.entries[hex.EncodeToString(digest[:])] == nil {
			t.Fatalf("recent entry %d evicted", i)
		}
	}
	if d, _ := newFileCache(t.TempDir(), 1<<20, 0); d.maxEntries != defaultFileCacheMaxEntries {
		t.Fatalf("default cap %d", d.maxEntries)
	}
}

func TestFileCacheShardsAndClearsOnStart(t *testing.T) {
	dir := t.TempDir()
	// Leftovers of the flat layout and of a crash, and a file that is not ours.
	old := strings.Repeat("ab", 32) + ".blob"
	for _, name := range []string{old, "partial-123", "keep.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("old"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := newFileCache(dir, 64<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{old, "partial-123"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("old %s kept: %v", name, err)
		}
	}
	keys := []string{"cid-a/320x320", "cid-b/fit_1024", "cid-c"}
	for _, key := range keys {
		fillFileCache(t, c, key, "body of "+key)
	}
	for _, key := range keys {
		digest := sha256.Sum256([]byte(key))
		name := hex.EncodeToString(digest[:])
		b, err := os.ReadFile(filepath.Join(dir, name[:2], name+".blob"))
		if err != nil || string(b) != "body of "+key {
			t.Fatalf("%s not in its shard: %q %v", key, b, err)
		}
	}
	// A hit reads the sharded file back.
	r, _ := c.open(context.Background(), keys[0], func() (io.ReadCloser, error) { t.Fatal("fetched a cached file"); return nil, nil })
	if _, ok := r.(*cacheHit); !ok {
		t.Fatal("no cache hit")
	}
	r.Close()

	// A restart clears the shards and keeps what is not the cache's.
	if _, err := newFileCache(dir, 1<<20, 0); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "keep.txt" {
		t.Fatalf("after restart: %v", left)
	}
}

// TestFileCacheIndexMemory reports what the in-memory index costs per entry,
// for sizing IPFS_FILE_CACHE_MAX_ENTRIES.
func TestFileCacheIndexMemory(t *testing.T) {
	const n = 200000
	c := &fileCache{entries: make(map[string]*list.Element)}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < n; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprint(i)))
		key := hex.EncodeToString(digest[:])
		c.entries[key] = c.lru.PushFront(&fileEntry{key: key, size: 100 << 10})
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	perEntry := float64(after.HeapAlloc-before.HeapAlloc) / n
	t.Logf("index of %d entries: %.1f MiB, %.0f bytes per entry", n, float64(after.HeapAlloc-before.HeapAlloc)/(1<<20), perEntry)
	if perEntry > 1024 {
		t.Fatalf("index costs %.0f bytes per entry", perEntry)
	}
	runtime.KeepAlive(c)
}
