package lua

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// poolProvider has one pooled state, so every request after the first one
// would get the state the previous request left behind.
func poolProvider(t testing.TB, script string, size int) *Provider {
	t.Helper()
	p := NewProvider(script, 300, 0, map[string]string{}, VMPool{Size: size})
	if p.compileErr != nil {
		t.Fatal(p.compileErr)
	}
	return p
}

func authorizeWith(t testing.TB, p *Provider, token string) (bool, error) {
	t.Helper()
	r := httptest.NewRequest("GET", "/file/QmA", nil)
	r.Header.Set("Authorization", token)
	return p.Authorize(context.Background(), r)
}

func pooled(p *Provider) int {
	return len(p.vms.free)
}

// Each of these scripts allows a request only when nothing is left from the
// one before, then leaves something for the next.
func TestPooledStateLeavesNothingForTheNextRequest(t *testing.T) {
	scripts := map[string]string{
		"global": `function authorize(req)
  if seen then return false end
  seen = req.headers["Authorization"]
  return true
end`,
		"chunk local": `local seen
function authorize(req)
  if seen then return false end
  seen = req.headers["Authorization"]
  return true
end`,
		"library table": `function authorize(req)
  if string.seen then return false end
  string.seen = req.headers["Authorization"]
  return true
end`,
		"replaced library function": `function authorize(req)
  if string.upper("a") ~= "A" then return false end
  string.upper = function() return req.headers["Authorization"] end
  return true
end`,
		"global replaced": `function authorize(req)
  if type(tostring) ~= "function" then return false end
  tostring = req.headers["Authorization"]
  return true
end`,
		"module table": `local json = require("json")
function authorize(req)
  if json.seen then return false end
  json.seen = req.headers["Authorization"]
  return true
end`,
		"globals metatable": `function authorize(req)
  if getmetatable(_G) then return false end
  setmetatable(_G, {__index = function() return req.headers["Authorization"] end})
  return true
end`,
		"string metatable": `function authorize(req)
  if getmetatable("").seen then return false end
  getmetatable("").seen = req.headers["Authorization"]
  return true
end`,
		"library metatable": `function authorize(req)
  if getmetatable(math) then return false end
  setmetatable(math, {seen = req.headers["Authorization"]})
  return true
end`,
		"function environment": `function authorize(req)
  local ok, env = pcall(getfenv, tostring)
  if ok and env and rawget(env, "seen") then return false end
  pcall(setfenv, tostring, {seen = req.headers["Authorization"]})
  return true
end`,
		"thread environment": `function authorize(req)
  if rawget(_G, "seen") then return false end
  setfenv(0, setmetatable({seen = req.headers["Authorization"]}, {__index = _G}))
  return true
end`,
	}
	for name, script := range scripts {
		t.Run(name, func(t *testing.T) {
			p := poolProvider(t, script, 1)
			for i := 0; i < 3; i++ {
				ok, err := authorizeWith(t, p, fmt.Sprintf("Bearer token-%d", i))
				if err != nil || !ok {
					t.Fatalf("request %d saw the previous one: ok=%v err=%v", i, ok, err)
				}
			}
		})
	}
}

// A script that only reads keeps its state in the pool: one state serves
// every request in turn.
func TestPooledStateIsReused(t *testing.T) {
	p := poolProvider(t, `local json = require("json")
function authorize(req) local x = string.upper(req.headers["Authorization"]) return #x > 0 end`, 2)
	first := p.vms.get(p)
	p.vms.put(first)
	for i := 0; i < 5; i++ {
		if ok, err := authorizeWith(t, p, "Bearer a"); !ok || err != nil {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
		if pooled(p) != 1 {
			t.Fatalf("pool holds %d states, want the one reused", pooled(p))
		}
	}
	got := p.vms.get(p)
	if got != first {
		t.Fatal("the pooled state was replaced although the script changed nothing")
	}
}

func TestPooledStateClosedAfterErrorAndTimeout(t *testing.T) {
	p := poolProvider(t, `function authorize(req)
  local token = req.headers["Authorization"]
  if token == "Bearer boom" then error("boom") end
  if token == "Bearer slow" then while true do end end
  if marker then return false end
  marker = true
  return true
end`, 1)
	for _, token := range []string{"Bearer boom", "Bearer slow"} {
		if _, err := authorizeWith(t, p, token); err == nil {
			t.Fatalf("%s: no error", token)
		}
		if pooled(p) != 0 {
			t.Fatalf("%s: the state went back to the pool", token)
		}
		if ok, err := authorizeWith(t, p, "Bearer ok"); !ok || err != nil {
			t.Fatalf("after %s: ok=%v err=%v", token, ok, err)
		}
	}
}

func TestPooledStateCancelledCallerIsClosed(t *testing.T) {
	p := poolProvider(t, `function authorize(req) while true do end end`, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
	if _, err := p.Authorize(ctx, r); err == nil {
		t.Fatal("no error after cancel")
	}
	if pooled(p) != 0 {
		t.Fatal("a cancelled state went back to the pool")
	}
}

// Parallel requests with different tokens each get their own answer, and
// none sees another's request table or upstream failure.
func TestPooledStatesInParallel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.Header.Get("Authorization")
		switch {
		case strings.HasPrefix(token, "Bearer ok-"):
			fmt.Fprintf(w, `{"token":%q}`, token)
		case strings.HasPrefix(token, "Bearer down-"):
			w.WriteHeader(http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer server.Close()
	p := NewProvider(`
local request = require("request")
local json = require("json")
local env = require("env")
function authorize(req)
  local token = req.headers["Authorization"]
  local resp = request.get(env.get("AUTH_SERVICE_URL") .. "/auth/me", {headers = {Authorization = token}})
  if not resp or resp.status ~= 200 then return false end
  return json.decode(resp.body).token == token
end`, 2000, 0, map[string]string{"AUTH_SERVICE_URL": server.URL}, VMPool{Size: 4})
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				kind := []string{"ok", "bad", "down"}[(i+j)%3]
				ok, err := authorizeWith(t, p, fmt.Sprintf("Bearer %s-%d-%d", kind, i, j))
				switch kind {
				case "ok":
					if !ok || err != nil {
						t.Errorf("%d/%d ok: %v %v", i, j, ok, err)
					}
				case "bad":
					if ok || err != nil {
						t.Errorf("%d/%d refused token: %v %v", i, j, ok, err)
					}
				case "down":
					if ok || err == nil {
						t.Errorf("%d/%d upstream down: %v %v", i, j, ok, err)
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestVMPoolOffBuildsEveryTime(t *testing.T) {
	p := poolProvider(t, `function authorize(req) seen = true return true end`, 0)
	for i := 0; i < 3; i++ {
		if ok, err := authorizeWith(t, p, "Bearer a"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if p.vms.free != nil {
		t.Fatal("size 0 must keep no states")
	}
}

const benchScript = `
local request = require("request")
local json = require("json")
local env = require("env")
function authorize(req)
  local token = req.headers["Authorization"]
  if not token or token == "" then return false end
  return #token > 7
end`

func benchmarkPooledAuthorize(b *testing.B, size int) {
	p := NewProvider(benchScript, 3000, 0, map[string]string{}, VMPool{Size: size})
	r := httptest.NewRequest("GET", "/file/link/1/fit_1024?grant=x", nil)
	r.Header.Set("Authorization", "Bearer token-token")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if ok, err := p.Authorize(context.Background(), r); !ok || err != nil {
			b.Fatal(ok, err)
		}
	}
}

func BenchmarkAuthorizeFreshState(b *testing.B)  { benchmarkPooledAuthorize(b, 0) }
func BenchmarkAuthorizePooledState(b *testing.B) { benchmarkPooledAuthorize(b, 8) }
