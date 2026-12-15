package lua

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	lua "github.com/yuin/gopher-lua"
	"github.com/yuin/gopher-lua/parse"
)

// Provider executes a sandboxed Lua script to validate requests.
// If no script is configured, Authorize always returns (false, nil).
type Provider struct {
	script       string
	timeoutMs    int
	envWhitelist map[string]string
	httpClient   *http.Client
	proto        *lua.FunctionProto
	compileErr   error
	// cache answers request.get calls when HTTPCacheOptions enable it; nil
	// sends every call upstream.
	cache *responseCache
	// vms keeps prepared Lua states between requests (VMPool).
	vms *vmPool
}

// NewProvider creates a new Lua auth provider.
// script is the Lua source code; empty string means disabled.
// timeoutMs is the max execution time in milliseconds (0 -> 3000).
// Optional args preserve compatibility with older call sites:
//
//	NewProvider(script, timeoutMs, envWhitelist)
//	NewProvider(script, timeoutMs, maxMemoryMB, envWhitelist)
//	NewProvider(script, timeoutMs, maxMemoryMB, envWhitelist, HTTPCacheOptions{...})
//	NewProvider(script, timeoutMs, maxMemoryMB, envWhitelist, HTTPCacheOptions{...}, VMPool{Size: n})
func NewProvider(script string, timeoutMs int, args ...interface{}) *Provider {
	if timeoutMs <= 0 {
		timeoutMs = 3000
	}
	envWhitelist := map[string]string(nil)
	cacheOptions := HTTPCacheOptions{}
	poolSize := defaultVMPoolSize()
	for _, arg := range args {
		switch value := arg.(type) {
		case map[string]string:
			envWhitelist = value
		case HTTPCacheOptions:
			cacheOptions = value
		case VMPool:
			poolSize = value.Size
		}
	}
	// Media arrives in parallel bursts. Keep their auth connections reusable.
	// Lua request state is never shared; only upstream answers may be, and
	// only when HTTPCacheOptions turn the cache on.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A burst of new sessions asks for that many sessions at once: 32 idle
	// connections closed most of them after each burst.
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 128
	p := &Provider{
		script:       script,
		timeoutMs:    timeoutMs,
		envWhitelist: envWhitelist,
		httpClient: &http.Client{
			Timeout:   time.Duration(timeoutMs) * time.Millisecond,
			Transport: transport,
		},
		cache: newResponseCache(cacheOptions),
		vms:   newVMPool(poolSize),
	}
	if script != "" {
		chunk, err := parse.Parse(strings.NewReader(script), "auth.lua")
		if err == nil {
			p.proto, err = lua.Compile(chunk, "auth.lua")
		}
		p.compileErr = err
	}
	return p
}

// Enabled returns true when a Lua script is configured.
func (p *Provider) Enabled() bool {
	return p != nil && p.script != ""
}

// Authorize runs the Lua script with the request data.
// Returns (true, nil) when the script returns true,
// (false, nil) when it returns false,
// (false, err) on timeout or execution error.
func (p *Provider) Authorize(ctx context.Context, r *http.Request) (bool, error) {
	if !p.Enabled() {
		return false, nil
	}
	if p.compileErr != nil {
		return false, fmt.Errorf("lua script error: %w", p.compileErr)
	}

	timeout := time.Duration(p.timeoutMs) * time.Millisecond
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	v := p.vms.get(p)
	L := v.L
	upstream := &upstreamFailure{}
	v.upstream = upstream
	// VM will check context on every loop iteration and abort on cancel
	L.SetContext(ctx)
	clean := false
	defer func() {
		L.RemoveContext()
		v.upstream = nil
		// A VM goes back to the pool only after a call that ended normally
		// and left nothing behind (vm.reset); after an error, a timeout or
		// a write outside its globals it is closed.
		if clean && v.reset() {
			p.vms.put(v)
			return
		}
		L.Close()
	}()

	// Build req table and set as global
	reqTable := buildReqTable(L, r)
	L.SetGlobal("req", reqTable)

	// Execute the script (defines authorize function)
	L.Push(L.NewFunctionFromProto(p.proto))
	if err := L.PCall(0, lua.MultRet, nil); err != nil {
		log.Printf("[AUTH-LUA] Script parse error: %v", err)
		return false, fmt.Errorf("lua script error: %w", err)
	}
	L.SetTop(0)

	// Call authorize(req)
	authFn := L.GetGlobal("authorize")
	if authFn.Type() != lua.LTFunction {
		return false, fmt.Errorf("lua script must define authorize(req) function")
	}

	L.Push(authFn)
	L.Push(reqTable)
	if err := L.PCall(1, 1, nil); err != nil {
		log.Printf("[AUTH-LUA] authorize() execution error: %v", err)
		// The script ran out of time waiting on its own call: the session was
		// not checked.
		if ctx.Err() != nil && r.Context().Err() == nil {
			return false, fmt.Errorf("%w: lua authorize() did not finish in %s", ErrUpstreamUnavailable, timeout)
		}
		return false, fmt.Errorf("lua authorize() error: %w", err)
	}

	result := L.Get(-1)
	L.Pop(1)
	clean = true

	if result.Type() == lua.LTBool {
		allowed := bool(result.(lua.LBool))
		if !allowed && upstream.err != nil && r.Context().Err() == nil {
			return false, fmt.Errorf("%w: %v", ErrUpstreamUnavailable, upstream.err)
		}
		return allowed, nil
	}
	return false, fmt.Errorf("lua authorize() must return boolean, got %s", result.Type())
}

func buildReqTable(L *lua.LState, r *http.Request) *lua.LTable {
	req := L.NewTable()

	L.SetField(req, "method", lua.LString(r.Method))
	L.SetField(req, "path", lua.LString(r.URL.Path))

	// Headers — last value wins (consistent with r.Header.Get)
	headers := L.NewTable()
	for k, vs := range r.Header {
		if len(vs) > 0 {
			L.SetField(headers, k, lua.LString(vs[len(vs)-1]))
		}
	}
	L.SetField(req, "headers", headers)

	// Query params — last value wins
	query := L.NewTable()
	for k, vs := range r.URL.Query() {
		if len(vs) > 0 {
			L.SetField(query, k, lua.LString(vs[len(vs)-1]))
		}
	}
	L.SetField(req, "query", query)

	L.SetField(req, "remote_addr", lua.LString(r.RemoteAddr))

	return req
}
