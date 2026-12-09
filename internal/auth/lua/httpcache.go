package lua

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sort"
	"time"

	"github.com/borg001/ipfs-filestorage/internal/ttlcache"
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
const DefaultHTTPCacheMaxEntries = ttlcache.DefaultMaxEntries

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

// responseCache keeps upstream answers keyed by a hash of the method, the URL
// and the headers the script sent. Keys never hold the token itself.
type responseCache struct {
	ttl         time.Duration
	negativeTTL time.Duration
	entries     *ttlcache.Cache[*httpResponse]
}

func newResponseCache(o HTTPCacheOptions) *responseCache {
	if o.TTL <= 0 && o.NegativeTTL <= 0 {
		return nil
	}
	return &responseCache{
		ttl:         max(o.TTL, 0),
		negativeTTL: max(o.NegativeTTL, 0),
		entries:     ttlcache.New[*httpResponse](o.MaxEntries),
	}
}

// cacheKey hashes the method, URL and every header value in a fixed order.
func cacheKey(req *http.Request) ttlcache.Key {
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
	var key ttlcache.Key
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

// fetch answers from the cache or sends req once for every concurrent caller
// with the same key.
func (c *responseCache) fetch(ctx context.Context, req *http.Request, send func(*http.Request) (*httpResponse, error)) (*httpResponse, error) {
	return c.entries.Fetch(ctx, cacheKey(req), func(detached context.Context) (*httpResponse, time.Duration, error) {
		resp, err := send(req.WithContext(detached))
		if err != nil {
			return nil, 0, err
		}
		return resp, c.ttlFor(resp), nil
	})
}
