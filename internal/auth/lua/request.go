package lua

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/borg001/ipfs-filestorage/auth"
	lua "github.com/yuin/gopher-lua"
)

// registerRequestLib exposes request.get/post/put/del inside the Lua VM.
// All HTTP requests are validated for SSRF protection — private IPs and
// cloud metadata endpoints are blocked.
// upstream names where the current authorization keeps its failed calls; a
// pooled VM serves one authorization at a time and swaps it per request.
func (p *Provider) registerRequestLib(L *lua.LState, upstream func() *upstreamFailure) {
	mod := L.NewTable()

	methods := []struct {
		name   string
		method string
	}{
		{"get", "GET"},
		{"post", "POST"},
		{"put", "PUT"},
		{"del", "DELETE"},
	}

	for _, m := range methods {
		name := m.name
		method := m.method
		L.SetField(mod, name, L.NewFunction(func(L *lua.LState) int {
			rawURL := L.CheckString(1)
			opts := L.OptTable(2, L.NewTable())

			if err := p.validateURL(rawURL); err != nil {
				// SSRF attempt — raise error so it propagates to Authorize()
				L.RaiseError("url blocked: %s", err.Error())
				return 0
			}

			resp, err := p.doRequest(L.Context(), method, rawURL, opts)
			if err != nil {
				upstream().note(err)
				L.Push(lua.LNil)
				L.Push(lua.LString(err.Error()))
				return 2
			}
			if resp.status >= http.StatusInternalServerError {
				upstream().note(fmt.Errorf("%s %s answered HTTP %d", method, withoutQuery(rawURL), resp.status))
			}
			L.Push(respToTable(L, resp))
			return 1
		}))
	}

	L.SetGlobal("request", mod)
}

// validateURL blocks SSRF attempts: private IPs, link-local, loopback, cloud metadata.
func (p *Provider) validateURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid url: %w", err)
	}

	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("empty host")
	}

	// Block cloud metadata endpoint
	if host == "169.254.169.254" {
		return fmt.Errorf("cloud metadata access blocked")
	}

	if p.isTrustedAuthHost(host) {
		return nil
	}

	// Resolve hostname to IP
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("dns resolution failed for %s", host)
	}

	for _, ip := range ips {
		if isPrivateIP(ip) {
			return fmt.Errorf("private ip access blocked: %s", ip)
		}
	}

	return nil
}

func (p *Provider) isTrustedAuthHost(host string) bool {
	if p == nil || p.envWhitelist == nil {
		return false
	}

	authURL := p.envWhitelist["AUTH_SERVICE_URL"]
	if authURL == "" {
		return false
	}

	u, err := url.Parse(authURL)
	if err != nil {
		return false
	}
	return u.Hostname() == host
}

// isPrivateIP checks if an IP is in a private/reserved range.
func isPrivateIP(ip net.IP) bool {
	privateRanges := []struct {
		cidr string
	}{
		{"10.0.0.0/8"},
		{"172.16.0.0/12"},
		{"192.168.0.0/16"},
		{"127.0.0.0/8"},
		{"169.254.0.0/16"},
		{"::1/128"},
		{"fc00::/7"},
		{"fe80::/10"},
	}

	for _, r := range privateRanges {
		_, network, err := net.ParseCIDR(r.cidr)
		if err != nil {
			continue
		}
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

func (p *Provider) doRequest(ctx context.Context, method, rawURL string, opts *lua.LTable) (*httpResponse, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid url: %w", err)
	}

	// Read headers from opts.headers
	if ht, ok := opts.RawGetString("headers").(*lua.LTable); ok {
		ht.ForEach(func(k, v lua.LValue) {
			req.Header.Set(lua.LVAsString(k), lua.LVAsString(v))
		})
	}

	// Read body from opts.body (string)
	if body := lua.LVAsString(opts.RawGetString("body")); body != "" && body != "nil" {
		req.Body = io.NopCloser(newLuaStringReader(body))
		req.ContentLength = int64(len(body))
	}

	// Only a bodiless GET is answered from the cache.
	if p.cache != nil && method == http.MethodGet && req.Body == nil {
		return p.cache.fetch(ctx, req, p.send)
	}
	return p.send(req)
}

// send performs the request and reads the whole answer.
func (p *Provider) send(req *http.Request) (*httpResponse, error) {
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &httpResponse{status: resp.StatusCode, body: body, header: resp.Header}, nil
}

func respToTable(L *lua.LState, resp *httpResponse) *lua.LTable {
	t := L.NewTable()

	L.SetField(t, "status", lua.LNumber(resp.status))
	L.SetField(t, "body", lua.LString(string(resp.body)))

	headers := L.NewTable()
	for k, vs := range resp.header {
		for _, v := range vs {
			L.RawSet(headers, lua.LString(k), lua.LString(v))
		}
	}
	L.SetField(t, "headers", headers)

	return t
}

// luaStringReader wraps a string as an io.ReadCloser
type luaStringReader struct {
	data []byte
	pos  int
}

func newLuaStringReader(s string) *luaStringReader {
	return &luaStringReader{data: []byte(s)}
}

func (r *luaStringReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *luaStringReader) Close() error {
	return nil
}

// ErrUpstreamUnavailable means the script refused a request after a call it
// made failed: a timeout, a refused connection or a 5xx answer. The session
// was never checked, so the refusal is an outage and not a verdict on the
// credential.
var ErrUpstreamUnavailable = auth.ErrUpstreamUnavailable

// upstreamFailure keeps the first failed call of one authorization.
type upstreamFailure struct{ err error }

func (u *upstreamFailure) note(err error) {
	if u == nil || u.err != nil {
		return
	}
	// A script may put a token in the address: the log gets the address
	// without its query.
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = fmt.Errorf("%s %s: %w", urlErr.Op, withoutQuery(urlErr.URL), urlErr.Err)
	}
	u.err = err
}

func withoutQuery(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		return raw[:i]
	}
	return raw
}
