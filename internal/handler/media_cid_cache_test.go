package handler

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/config"
)

func resolveCIDAs(r *mediaAccessResolver, token, cid string) (mediaDeliveryDecision, error) {
	source := httptest.NewRequest(http.MethodGet, "/file/"+cid+"/100x100", nil)
	source.Header.Set("Authorization", token)
	return r.Resolve(context.Background(), source, cid)
}

func cidResolver(p *linkPolicy, linkTTL, cidTTL time.Duration) *mediaAccessResolver {
	return newMediaAccessResolver(config.MediaAccessConfig{
		URL: p.server.URL + "/list", LinkURL: p.server.URL, TimeoutMs: 2000,
		LinkCacheTTL: linkTTL, CIDCacheTTL: cidTTL,
	})
}

func TestMediaCIDCacheOnlyWithItsTTL(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "original")
	r := cidResolver(policy, 10*time.Second, 0)
	for i := 0; i < 3; i++ {
		if _, err := resolveCIDAs(r, "Bearer a", "QmA"); err != nil {
			t.Fatal(err)
		}
	}
	if policy.calls.Load() != 3 {
		t.Fatalf("link TTL alone must not cache CID answers: calls=%d", policy.calls.Load())
	}
}

func TestMediaCIDCacheHitMissAndExpiry(t *testing.T) {
	policy := newLinkPolicy(t, 0)
	policy.set("Bearer a", "original")
	policy.set("Bearer b", "blur")
	r := cidResolver(policy, 0, 10*time.Second)
	clock := clockFor(r)
	for i := 0; i < 4; i++ {
		if d, err := resolveCIDAs(r, "Bearer a", "QmA"); err != nil || d.Mode != mediaDeliveryOriginal {
			t.Fatalf("%+v %v", d, err)
		}
	}
	if policy.calls.Load() != 1 {
		t.Fatalf("same CID and token: calls=%d, want 1", policy.calls.Load())
	}
	if d, _ := resolveCIDAs(r, "Bearer b", "QmA"); d.Mode != mediaDeliveryBlur {
		t.Fatalf("another viewer got %q", d.Mode)
	}
	resolveCIDAs(r, "Bearer a", "QmB")
	if policy.calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", policy.calls.Load())
	}
	policy.set("Bearer a", "")
	clock.Advance(10 * time.Second)
	if _, err := resolveCIDAs(r, "Bearer a", "QmA"); !errors.Is(err, errMediaAccessDenied) {
		t.Fatalf("after TTL: %v, want denial", err)
	}
	policy.set("Bearer d", "deny")
	for i := 0; i < 2; i++ {
		if _, err := resolveCIDAs(r, "Bearer d", "QmA"); !errors.Is(err, errMediaAccessDenied) {
			t.Fatalf("deny: %v", err)
		}
	}
	if policy.calls.Load() != 6 {
		t.Fatalf("refusals must not be cached: calls=%d, want 6", policy.calls.Load())
	}
}

// A burst of policy calls reuses its connections. The standard client kept
// two idle ones, so after a burst nearly every call dialled again.
func TestMediaPolicyReusesConnections(t *testing.T) {
	policy := newLinkPolicy(t, 20*time.Millisecond)
	policy.set("Bearer a", "original")
	var dials atomic.Int64
	tracked := policy.server.Config.ConnState
	policy.server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		tracked(conn, state)
		if state == http.StateNew {
			dials.Add(1)
		}
	}
	r := cidResolver(policy, 0, 0)
	burst := func() {
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := resolveCIDAs(r, "Bearer a", "QmA"); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	burst()
	first := dials.Load()
	time.Sleep(50 * time.Millisecond) // the first burst's connections settle as idle
	burst()
	// With two idle connections kept, the second burst dialled about as many
	// connections as the first. Timing under emulation lets a few through.
	if again := dials.Load() - first; again*4 > first {
		t.Fatalf("second burst opened %d new connections after the first opened %d", again, first)
	}
}
