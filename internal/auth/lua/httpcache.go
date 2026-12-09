package lua

import (
	"container/list"
	"context"
	"crypto/sha256"
	"net/http"
	"sort"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// HTTPCacheOptions turns on a short-lived cache for the GET calls the script
// makes through request.get. Pass it to NewProvider among the optional
// arguments. A zero TTL and a zero NegativeTTL leave the cache off: every
// request.get then reaches the upstream, as before.
//
// The cache trades revocation delay for load: a session that the upstream
// stops accepting keeps getting the cached answer until its entry expires.
type HTTPCacheOptions struct {
	// TTL keeps 2xx responses.
	TTL time.Duration
	// NegativeTTL keeps 401 and 403 responses. Zero does not cache them.
	NegativeTTL time.Duration
	// MaxEntries bounds the cache; the least recently used entry goes first.
	// Zero or less means DefaultHTTPCacheMaxEntries.
	MaxEntries int
}

// DefaultHTTPCacheMaxEntries applies when HTTPCacheOptions.MaxEntries is unset.
const DefaultHTTPCacheMaxEntries = 10000

// maxCachedBody skips caching larger responses: an auth answer is small, and
// the bound keeps MaxEntries a memory bound too.
const maxCachedBody = 64 << 10

// httpResponse is a fully read upstream answer. Cached values are shared
// between callers and must not be changed.
type httpResponse struct {
	status int
	body   []byte
	header http.Header
}

type cacheEntry struct {
	key     [sha256.Size]byte
	resp    *httpResponse
	expires time.Time
}

// responseCache is an LRU of upstream answers keyed by a hash of the method,
// the URL and the headers the script sent. Keys never hold the token itself.
type responseCache struct {
	ttl         time.Duration
	negativeTTL time.Duration
	maxEntries  int
	now         func() time.Time

	mu    sync.Mutex
	items map[[sha256.Size]byte]*list.Element
	order *list.List // front: most recently used

	flight singleflight.Group
}

func newResponseCache(o HTTPCacheOptions) *responseCache {
	if o.TTL <= 0 && o.NegativeTTL <= 0 {
		return nil
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = DefaultHTTPCacheMaxEntries
	}
	return &responseCache{
		ttl:         max(o.TTL, 0),
		negativeTTL: max(o.NegativeTTL, 0),
		maxEntries:  o.MaxEntries,
		now:         time.Now,
		items:       make(map[[sha256.Size]byte]*list.Element),
		order:       list.New(),
	}
}

// cacheKey hashes the method, URL and every header value in a fixed order.
func cacheKey(req *http.Request) [sha256.Size]byte {
	h := sha256.New()
	h.Write([]byte(req.Method))
	h.Write([]byte{0})
	h.Write([]byte(req.URL.String()))
	names := make([]string, 0, len(req.Header))
	for name := range req.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		h.Write([]byte{0})
		h.Write([]byte(name))
		for _, value := range req.Header[name] {
			h.Write([]byte{1})
			h.Write([]byte(value))
		}
	}
	var key [sha256.Size]byte
	h.Sum(key[:0])
	return key
}

func (c *responseCache) ttlFor(resp *httpResponse) time.Duration {
	if len(resp.body) > maxCachedBody {
		return 0
	}
	switch {
	case resp.status >= 200 && resp.status < 300:
		return c.ttl
	case resp.status == http.StatusUnauthorized || resp.status == http.StatusForbidden:
		return c.negativeTTL
	}
	return 0
}

func (c *responseCache) get(key [sha256.Size]byte) (*httpResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*cacheEntry)
	if !c.now().Before(entry.expires) {
		c.order.Remove(elem)
		delete(c.items, key)
		return nil, false
	}
	c.order.MoveToFront(elem)
	return entry.resp, true
}

func (c *responseCache) put(key [sha256.Size]byte, resp *httpResponse, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	expires := c.now().Add(ttl)
	if elem, ok := c.items[key]; ok {
		entry := elem.Value.(*cacheEntry)
		entry.resp, entry.expires = resp, expires
		c.order.MoveToFront(elem)
		return
	}
	c.items[key] = c.order.PushFront(&cacheEntry{key: key, resp: resp, expires: expires})
	for c.order.Len() > c.maxEntries {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, oldest.Value.(*cacheEntry).key)
	}
}

func (c *responseCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// fetch returns a fresh cached answer or calls fetch once for all concurrent
// callers with the same key. The shared call runs detached from the first
// caller's cancellation (the HTTP client timeout still bounds it), so one
// caller giving up does not fail the others; each caller still stops waiting
// when its own context ends.
func (c *responseCache) fetch(ctx context.Context, req *http.Request, do func(*http.Request) (*httpResponse, error)) (*httpResponse, error) {
	key := cacheKey(req)
	if resp, ok := c.get(key); ok {
		return resp, nil
	}
	ch := c.flight.DoChan(string(key[:]), func() (any, error) {
		if resp, ok := c.get(key); ok {
			return resp, nil
		}
		resp, err := do(req.WithContext(context.WithoutCancel(ctx)))
		if err != nil {
			return nil, err
		}
		if ttl := c.ttlFor(resp); ttl > 0 {
			c.put(key, resp, ttl)
		}
		return resp, nil
	})
	select {
	case result := <-ch:
		if result.Err != nil {
			return nil, result.Err
		}
		return result.Val.(*httpResponse), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
