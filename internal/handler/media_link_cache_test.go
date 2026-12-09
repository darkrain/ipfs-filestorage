package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/config"
)

// linkPolicy answers /view/id/<link>: the mode per token comes from modes,
// an unknown token is refused with 403, "Bearer broken" gets a 500.
type linkPolicy struct {
	calls  atomic.Int64
	delay  time.Duration
	mu     sync.Mutex
	modes  map[string]string
	server *httptest.Server
}

func newLinkPolicy(t *testing.T, delay time.Duration) *linkPolicy {
	p := &linkPolicy{delay: delay, modes: map[string]string{}}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.calls.Add(1)
		if p.delay > 0 {
			time.Sleep(p.delay)
		}
		token := r.Header.Get("Authorization")
		if token == "Bearer broken" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		p.mu.Lock()
		mode, ok := p.modes[token]
		p.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		link := strings.TrimPrefix(r.URL.Path, "/view/id/")
		_ = json.NewEncoder(w).Encode(map[string]any{"item": map[string]any{
			"delivery_mode": mode, "storage_uri": "ipfs://cid-of-" + link,
		}})
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *linkPolicy) set(token, mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if mode == "" {
		delete(p.modes, token)
		return
	}
	p.modes[token] = mode
}

func (p *linkPolicy) resolver(ttl time.Duration, maxEntries int) *mediaAccessResolver {
	return newMediaAccessResolver(config.MediaAccessConfig{
		URL: p.server.URL + "/list", LinkURL: p.server.URL, TimeoutMs: 2000,
		LinkCacheTTL: ttl, LinkCacheMaxEntries: maxEntries,
	})
}

func resolveLinkAs(r *mediaAccessResolver, token, link string) (mediaDeliveryDecision, error) {
	source := httptest.NewRequest(http.MethodGet, "/file/link/"+link+"/320x320", nil)
	source.Header.Set("Authorization", token)
	return r.ResolveLink(context.Background(), source, link)
}

type testClock struct{ now atomic.Int64 }

func (c *testClock) Now() time.Time          { return time.Unix(0, c.now.Load()) }
func (c *testClock) Advance(d time.Duration) { c.now.Add(int64(d)) }

func clockFor(r *mediaAccessResolver) *testClock {
	clock := &testClock{}
	clock.now.Store(time.Now().UnixNano())
	r.decisionCache.Now = clock.Now
	return clock
}

func TestMediaLinkCacheOffByDefault(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "original")
	r := policy.resolver(0, 0)
	if r.decisionCache != nil {
		t.Fatal("zero TTL must leave the cache off")
	}
	for i := 0; i < 3; i++ {
		if _, err := resolveLinkAs(r, "Bearer a", "7"); err != nil {
			t.Fatal(err)
		}
	}
	if policy.calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", policy.calls.Load())
	}
}

func TestMediaLinkCacheHitMissAndExpiry(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "blur")
	policy.set("Bearer b", "original")
	r := policy.resolver(10*time.Second, 0)
	clock := clockFor(r)

	for i := 0; i < 5; i++ {
		decision, err := resolveLinkAs(r, "Bearer a", "7")
		if err != nil || decision.Mode != mediaDeliveryBlur || decision.SourceCID != "cid-of-7" {
			t.Fatalf("decision %+v %v", decision, err)
		}
	}
	if policy.calls.Load() != 1 {
		t.Fatalf("same link and token: calls=%d, want 1", policy.calls.Load())
	}
	// Another viewer, another link: each is its own answer.
	if d, _ := resolveLinkAs(r, "Bearer b", "7"); d.Mode != mediaDeliveryOriginal {
		t.Fatalf("another token got %q", d.Mode)
	}
	if d, _ := resolveLinkAs(r, "Bearer a", "8"); d.SourceCID != "cid-of-8" {
		t.Fatalf("another link got %q", d.SourceCID)
	}
	if policy.calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", policy.calls.Load())
	}

	// The viewer loses access: the cached answer lives out its TTL, no longer.
	policy.set("Bearer a", "")
	clock.Advance(9 * time.Second)
	if _, err := resolveLinkAs(r, "Bearer a", "7"); err != nil {
		t.Fatalf("within TTL: %v", err)
	}
	clock.Advance(time.Second)
	if _, err := resolveLinkAs(r, "Bearer a", "7"); !errors.Is(err, errMediaAccessDenied) {
		t.Fatalf("after TTL: %v, want denial", err)
	}
}

func TestMediaLinkCacheKeepsNoRefusal(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	r := policy.resolver(10*time.Second, 0)
	for i := 0; i < 2; i++ {
		if _, err := resolveLinkAs(r, "Bearer a", "7"); !errors.Is(err, errMediaAccessDenied) {
			t.Fatalf("refusal: %v", err)
		}
	}
	// A purchase opens the picture: the next request sees it at once.
	policy.set("Bearer a", "original")
	if d, err := resolveLinkAs(r, "Bearer a", "7"); err != nil || d.Mode != mediaDeliveryOriginal {
		t.Fatalf("after unlock: %+v %v", d, err)
	}
	policy.set("Bearer d", "deny")
	for i := 0; i < 2; i++ {
		if d, _ := resolveLinkAs(r, "Bearer d", "7"); d.Mode != mediaDeliveryDeny {
			t.Fatalf("deny mode: %q", d.Mode)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := resolveLinkAs(r, "Bearer broken", "7"); err == nil || errors.Is(err, errMediaAccessDenied) {
			t.Fatalf("5xx must stay an error: %v", err)
		}
	}
	if policy.calls.Load() != 7 {
		t.Fatalf("refusals, deny and 5xx must not be cached: calls=%d, want 7", policy.calls.Load())
	}
	if r.decisionCache.Len() != 1 {
		t.Fatalf("cache holds %d entries, want only the allowed one", r.decisionCache.Len())
	}
}

func TestMediaLinkCacheKeyedByCallerProof(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "blur")
	r := policy.resolver(10*time.Second, 0)
	resolveLinkAs(r, "Bearer a", "7")
	r.callerProof = func() string { return "sealed" }
	resolveLinkAs(r, "Bearer a", "7")
	if policy.calls.Load() != 2 {
		t.Fatalf("an answer without the storage proof must not stand for one with it: calls=%d", policy.calls.Load())
	}
	r.callerProof = func() string { return "renewed" }
	resolveLinkAs(r, "Bearer a", "7")
	if policy.calls.Load() != 2 {
		t.Fatalf("a renewed proof is the same caller: calls=%d", policy.calls.Load())
	}
}

func TestMediaLinkCacheSingleflight(t *testing.T) {
	policy := newLinkPolicy(t, 100*time.Millisecond)
	policy.set("Bearer a", "original")
	r := policy.resolver(10*time.Second, 0)
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := resolveLinkAs(r, "Bearer a", "7"); err != nil {
				failed.Add(1)
			}
		}()
	}
	wg.Wait()
	if failed.Load() != 0 || policy.calls.Load() != 1 {
		t.Fatalf("failed=%d calls=%d, want 0 and 1", failed.Load(), policy.calls.Load())
	}
}

func TestMediaLinkCacheBounded(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "original")
	r := policy.resolver(time.Minute, 2)
	for _, link := range []string{"1", "2", "1", "3"} { // 2 is least recent when 3 arrives
		resolveLinkAs(r, "Bearer a", link)
	}
	before := policy.calls.Load()
	resolveLinkAs(r, "Bearer a", "1")
	resolveLinkAs(r, "Bearer a", "3")
	if policy.calls.Load() != before {
		t.Fatal("recent entries must stay cached")
	}
	resolveLinkAs(r, "Bearer a", "2")
	if policy.calls.Load() != before+1 {
		t.Fatal("least recently used link must have been evicted")
	}
}
