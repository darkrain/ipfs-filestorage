package lua

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const authMeScript = `
local request = require("request")
local env = require("env")
local json = require("json")
function authorize(req)
  local token = req.headers["Authorization"]
  if not token or token == "" then return false end
  local resp, err = request.get(env.get("AUTH_SERVICE_URL") .. "/auth/me", {headers = {Authorization = token}})
  if not resp then error(err) end
  if resp.status ~= 200 then return false end
  local data = json.decode(resp.body)
  return data and data.id ~= nil
end`

// fakeAuth answers /auth/me: 200 for "Bearer ok-*", 401 for revoked tokens,
// 500 for "Bearer broken".
type fakeAuth struct {
	calls   atomic.Int64
	delay   time.Duration
	revoked sync.Map
	server  *httptest.Server
}

func newFakeAuth(t testing.TB, delay time.Duration) *fakeAuth {
	f := &fakeAuth{delay: delay}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		token := r.Header.Get("Authorization")
		if token == "Bearer broken" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if _, gone := f.revoked.Load(token); gone || token == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"id":1}`)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeAuth) provider(o HTTPCacheOptions) *Provider {
	return NewProvider(authMeScript, 3000, 0, map[string]string{"AUTH_SERVICE_URL": f.server.URL}, o)
}

func authorizeToken(t testing.TB, p *Provider, token string) bool {
	t.Helper()
	r := httptest.NewRequest("GET", "/file/link/1/100x100", nil)
	r.Header.Set("Authorization", token)
	ok, err := p.Authorize(context.Background(), r)
	if err != nil {
		t.Fatalf("authorize %q: %v", token, err)
	}
	return ok
}

type fakeClock struct{ now atomic.Int64 }

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.now.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.now.Add(int64(d)) }

func withClock(p *Provider) *fakeClock {
	clock := &fakeClock{}
	clock.now.Store(time.Now().UnixNano())
	p.cache.entries.Now = clock.Now
	return clock
}

func TestHTTPCacheOffByDefault(t *testing.T) {
	auth := newFakeAuth(t, 0)
	p := auth.provider(HTTPCacheOptions{})
	if p.cache != nil {
		t.Fatal("zero options must leave the cache off")
	}
	for i := 0; i < 3; i++ {
		if !authorizeToken(t, p, "Bearer ok-1") {
			t.Fatal("valid token refused")
		}
	}
	if auth.calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", auth.calls.Load())
	}
}

func TestHTTPCacheHitMissAndExpiry(t *testing.T) {
	auth := newFakeAuth(t, 0)
	p := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second})
	clock := withClock(p)

	for i := 0; i < 5; i++ {
		if !authorizeToken(t, p, "Bearer ok-1") {
			t.Fatal("valid token refused")
		}
	}
	if auth.calls.Load() != 1 {
		t.Fatalf("same token: calls=%d, want 1", auth.calls.Load())
	}
	if !authorizeToken(t, p, "Bearer ok-2") || auth.calls.Load() != 2 {
		t.Fatalf("another token must miss: calls=%d", auth.calls.Load())
	}

	// Revoked upstream, still cached: the accepted delay.
	auth.revoked.Store("Bearer ok-1", true)
	clock.Advance(9 * time.Second)
	if !authorizeToken(t, p, "Bearer ok-1") || auth.calls.Load() != 2 {
		t.Fatalf("entry within TTL must be served: calls=%d", auth.calls.Load())
	}
	clock.Advance(time.Second)
	if authorizeToken(t, p, "Bearer ok-1") {
		t.Fatal("revoked token accepted after TTL")
	}
	if auth.calls.Load() != 3 {
		t.Fatalf("expired entry must go upstream: calls=%d", auth.calls.Load())
	}
}

func TestHTTPCacheNegative(t *testing.T) {
	auth := newFakeAuth(t, 0)
	auth.revoked.Store("Bearer gone", true)

	off := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second})
	for i := 0; i < 3; i++ {
		if authorizeToken(t, off, "Bearer gone") {
			t.Fatal("revoked token accepted")
		}
	}
	if auth.calls.Load() != 3 {
		t.Fatalf("401 without NegativeTTL must not be cached: calls=%d", auth.calls.Load())
	}

	auth.calls.Store(0)
	on := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second, NegativeTTL: time.Second})
	clock := withClock(on)
	for i := 0; i < 3; i++ {
		authorizeToken(t, on, "Bearer gone")
	}
	if auth.calls.Load() != 1 {
		t.Fatalf("401 within NegativeTTL: calls=%d, want 1", auth.calls.Load())
	}
	// The session comes back (e.g. a new login reusing nothing but the key):
	// the negative entry expires after NegativeTTL, not TTL.
	auth.revoked.Delete("Bearer gone")
	clock.Advance(time.Second)
	if !authorizeToken(t, on, "Bearer gone") || auth.calls.Load() != 2 {
		t.Fatalf("negative entry must expire after NegativeTTL: calls=%d", auth.calls.Load())
	}
}

func TestHTTPCacheSkipsErrorsAndOtherStatuses(t *testing.T) {
	auth := newFakeAuth(t, 0)
	p := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second, NegativeTTL: 10 * time.Second})
	for i := 0; i < 3; i++ {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Authorization", "Bearer broken")
		if ok, err := p.Authorize(context.Background(), r); ok || !errors.Is(err, ErrUpstreamUnavailable) {
			t.Fatalf("5xx from the session service: ok=%v err=%v", ok, err)
		}
	}
	if auth.calls.Load() != 3 {
		t.Fatalf("5xx must not be cached: calls=%d", auth.calls.Load())
	}
	if p.cache.entries.Len() != 0 {
		t.Fatalf("cache holds %d entries after 5xx", p.cache.entries.Len())
	}

	// A transport error is not cached either.
	auth.server.Close()
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Authorization", "Bearer ok-1")
	if ok, _ := p.Authorize(context.Background(), r); ok {
		t.Fatal("unreachable upstream accepted")
	}
	if p.cache.entries.Len() != 0 {
		t.Fatal("transport error cached")
	}
}

func TestHTTPCacheOnlyBodilessGet(t *testing.T) {
	var calls atomic.Int64
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, `{"id":1}`)
	}))
	defer auth.Close()
	p := NewProvider(`
local request = require("request")
local env = require("env")
function authorize(req)
  local url = env.get("AUTH_SERVICE_URL")
  local a = request.post(url .. "/check", {headers = {Authorization = "Bearer x"}})
  local b = request.get(url .. "/check", {headers = {Authorization = "Bearer x"}, body = "payload"})
  return a.status == 200 and b.status == 200
end`, 3000, map[string]string{"AUTH_SERVICE_URL": auth.URL}, HTTPCacheOptions{TTL: time.Minute})
	for i := 0; i < 3; i++ {
		ok, err := p.Authorize(context.Background(), httptest.NewRequest("GET", "/", nil))
		if !ok || err != nil {
			t.Fatalf("authorize: %v %v", ok, err)
		}
	}
	if calls.Load() != 6 {
		t.Fatalf("POST and GET with body must not be cached: calls=%d", calls.Load())
	}
}

func TestHTTPCacheKeyIncludesURLAndHeaders(t *testing.T) {
	base := func(url string, headers map[string]string) [32]byte {
		r, _ := http.NewRequest("GET", url, nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return cacheKey(r)
	}
	a := base("http://auth/me", map[string]string{"Authorization": "Bearer a"})
	if a != base("http://auth/me", map[string]string{"authorization": "Bearer a"}) {
		t.Fatal("header name case must not change the key")
	}
	for name, other := range map[string][32]byte{
		"token":  base("http://auth/me", map[string]string{"Authorization": "Bearer b"}),
		"url":    base("http://auth/other", map[string]string{"Authorization": "Bearer a"}),
		"header": base("http://auth/me", map[string]string{"Authorization": "Bearer a", "X-Site": "1"}),
	} {
		if other == a {
			t.Fatalf("different %s gave the same key", name)
		}
	}
}

func TestHTTPCacheSingleflight(t *testing.T) {
	auth := newFakeAuth(t, 100*time.Millisecond)
	p := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second})
	var wg sync.WaitGroup
	var refused atomic.Int64
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if !authorizeToken(t, p, "Bearer ok-burst") {
				refused.Add(1)
			}
		}()
	}
	wg.Wait()
	if refused.Load() != 0 || auth.calls.Load() != 1 {
		t.Fatalf("concurrent identical calls: refused=%d upstream=%d, want 0 and 1", refused.Load(), auth.calls.Load())
	}
}

func TestHTTPCacheCanceledCallerDoesNotFailOthers(t *testing.T) {
	auth := newFakeAuth(t, 200*time.Millisecond)
	p := auth.provider(HTTPCacheOptions{TTL: 10 * time.Second})

	leader, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	first := httptest.NewRequest("GET", "/", nil)
	first.Header.Set("Authorization", "Bearer ok-1")
	done := make(chan error, 1)
	go func() {
		_, err := p.Authorize(leader, first)
		done <- err
	}()
	time.Sleep(10 * time.Millisecond)
	if !authorizeToken(t, p, "Bearer ok-1") {
		t.Fatal("follower refused after the leader gave up")
	}
	if err := <-done; err == nil {
		t.Fatal("leader must stop at its own deadline")
	}
	if auth.calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", auth.calls.Load())
	}
}

func TestHTTPCacheBounded(t *testing.T) {
	auth := newFakeAuth(t, 0)
	p := auth.provider(HTTPCacheOptions{TTL: time.Minute, MaxEntries: 2})
	authorizeToken(t, p, "Bearer ok-1")
	authorizeToken(t, p, "Bearer ok-2")
	authorizeToken(t, p, "Bearer ok-1") // ok-1 becomes the most recent
	authorizeToken(t, p, "Bearer ok-3") // evicts ok-2
	if p.cache.entries.Len() != 2 {
		t.Fatalf("cache holds %d entries, want 2", p.cache.entries.Len())
	}
	before := auth.calls.Load()
	authorizeToken(t, p, "Bearer ok-1")
	authorizeToken(t, p, "Bearer ok-3")
	if auth.calls.Load() != before {
		t.Fatal("recent entries must stay cached")
	}
	authorizeToken(t, p, "Bearer ok-2")
	if auth.calls.Load() != before+1 {
		t.Fatal("least recently used entry must have been evicted")
	}
}

// BenchmarkAuthorizeAuthLatency measures Authorize against an auth service
// that answers in 20 ms, with 1000 distinct sessions, at 32 concurrent
// callers (below CPU saturation) and at 300 (the media burst of the 300-user
// load test).
//
//	go test ./internal/auth/lua -run '^$' -bench AuthorizeAuthLatency -benchtime 5s
func BenchmarkAuthorizeAuthLatency(b *testing.B) {
	for _, callers := range []int{32, 300} {
		for _, tc := range []struct {
			name string
			opts HTTPCacheOptions
		}{
			{"cache-off", HTTPCacheOptions{}},
			{"cache-10s", HTTPCacheOptions{TTL: 10 * time.Second, MaxEntries: 50000}},
		} {
			b.Run(fmt.Sprintf("callers-%d/%s", callers, tc.name), func(b *testing.B) {
				benchmarkAuthorize(b, callers, tc.opts)
			})
		}
	}
}

func benchmarkAuthorize(b *testing.B, callers int, opts HTTPCacheOptions) {
	auth := newFakeAuth(b, 20*time.Millisecond)
	p := auth.provider(opts)
	p.httpClient.Transport.(*http.Transport).MaxIdleConnsPerHost = 512
	var next atomic.Int64
	var mu sync.Mutex
	var latencies []time.Duration
	b.SetParallelism(max(1, callers/runtime.GOMAXPROCS(0)))
	b.ResetTimer()
	start := time.Now()
	b.RunParallel(func(pb *testing.PB) {
		local := make([]time.Duration, 0, 1024)
		r := httptest.NewRequest("GET", "/file/link/1/100x100", nil)
		for pb.Next() {
			r.Header.Set("Authorization", fmt.Sprintf("Bearer ok-%d", next.Add(1)%1000))
			t0 := time.Now()
			if ok, err := p.Authorize(context.Background(), r); !ok || err != nil {
				b.Errorf("authorize: %v %v", ok, err)
				return
			}
			local = append(local, time.Since(t0))
		}
		mu.Lock()
		latencies = append(latencies, local...)
		mu.Unlock()
	})
	elapsed := time.Since(start)
	b.StopTimer()
	n := len(latencies)
	if n == 0 {
		return
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	var total time.Duration
	for _, l := range latencies {
		total += l
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	b.ReportMetric(float64(n)/elapsed.Seconds(), "auth/s")
	b.ReportMetric(ms(total/time.Duration(n)), "mean-ms")
	b.ReportMetric(ms(latencies[n/2]), "p50-ms")
	b.ReportMetric(ms(latencies[n*99/100]), "p99-ms")
	b.ReportMetric(float64(auth.calls.Load())/float64(n), "upstream/op")
}
