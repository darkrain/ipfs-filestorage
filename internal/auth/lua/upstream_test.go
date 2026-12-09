package lua

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The script used in production: a failed call is a plain false.
const quietAuthScript = `
local request = require("request")
local env = require("env")
function authorize(req)
  local resp = request.get(env.get("AUTH_SERVICE_URL") .. "/auth/me?token=" .. (req.headers["Authorization"] or ""), {})
  if not resp or resp.status ~= 200 then return false end
  return true
end`

func quietProvider(url string, timeoutMs int) *Provider {
	return NewProvider(quietAuthScript, timeoutMs, 0, map[string]string{"AUTH_SERVICE_URL": url})
}

func authorizeAs(p *Provider, ctx context.Context, token string) (bool, error) {
	r := httptest.NewRequest("GET", "/file/QmA/100x100", nil).WithContext(ctx)
	r.Header.Set("Authorization", token)
	return p.Authorize(ctx, r)
}

// A session service that times out, fails or answers 5xx did not judge the
// token. The script still says false, and that false used to become 403.
func TestAuthorizeTellsOutageFromRefusal(t *testing.T) {
	status := http.StatusOK
	var delay time.Duration
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.WriteHeader(status)
	}))
	defer server.Close()
	p := quietProvider(server.URL, 300)

	status = http.StatusUnauthorized
	if ok, err := authorizeAs(p, context.Background(), "gone"); ok || err != nil {
		t.Fatalf("refused token: ok=%v err=%v, want a plain refusal", ok, err)
	}
	status = http.StatusBadGateway
	ok, err := authorizeAs(p, context.Background(), "secret-token")
	if ok || !errors.Is(err, ErrUpstreamUnavailable) || !strings.Contains(err.Error(), "HTTP 502") {
		t.Fatalf("5xx: ok=%v err=%v", ok, err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("token leaked into the error: %v", err)
	}
	status, delay = http.StatusOK, time.Second
	ok, err = authorizeAs(p, context.Background(), "secret-token")
	if ok || !errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("timeout: ok=%v err=%v", ok, err)
	}
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("token leaked into the error: %v", err)
	}
	server.Close()
	ok, err = authorizeAs(p, context.Background(), "secret-token")
	if ok || !errors.Is(err, ErrUpstreamUnavailable) || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("refused connection: ok=%v err=%v", ok, err)
	}
}

// A viewer who left is not an outage.
func TestAuthorizeCallerGoneIsNoOutage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := authorizeAs(quietProvider(server.URL, 3000), ctx, "a"); errors.Is(err, ErrUpstreamUnavailable) {
		t.Fatalf("caller gone reported as outage: %v", err)
	}
}
