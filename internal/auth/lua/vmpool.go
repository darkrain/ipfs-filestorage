package lua

import (
	"runtime"

	lua "github.com/yuin/gopher-lua"
)

// VMPool is a NewProvider option: how many prepared Lua states to keep
// between requests. 0 builds a new state for every request, as before 1.4.2.
type VMPool struct {
	Size int
}

func defaultVMPoolSize() int {
	return runtime.GOMAXPROCS(0) * 4
}

// Building a state (opening the libraries, registering request, json and
// env) took about 20% of the storage's CPU under load (prod, 09.12). A pool
// keeps built states. Isolation stays what it was with a fresh state:
//
//   - the script's chunk runs again for every request, so its locals and
//     functions are new each time;
//   - after the call the globals are put back as they were when the state
//     was built (req, authorize and anything the script set go away);
//   - every other table reachable from the globals, the loaded modules and
//     the string metatable, the metatables of those tables and the
//     environments of their functions are compared with that snapshot: a
//     state where the script changed any of them is closed, not reused;
//   - a state whose call ended with an error, a timeout or a cancellation is
//     closed as well.
type vmPool struct {
	free chan *vm
}

func newVMPool(size int) *vmPool {
	if size <= 0 {
		return &vmPool{}
	}
	return &vmPool{free: make(chan *vm, size)}
}

func (p *vmPool) get(provider *Provider) *vm {
	if p != nil && p.free != nil {
		select {
		case v := <-p.free:
			return v
		default:
		}
	}
	return provider.newVM()
}

func (p *vmPool) put(v *vm) {
	if p != nil && p.free != nil {
		select {
		case p.free <- v:
			return
		default:
		}
	}
	v.L.Close()
}

type vm struct {
	L *lua.LState
	// upstream collects the failed calls of the authorization in progress.
	upstream *upstreamFailure
	snap     vmSnapshot
}

type tableEntry struct {
	key, value lua.LValue
}

type tableSnapshot struct {
	table   *lua.LTable
	meta    lua.LValue
	entries map[lua.LValue]lua.LValue
}

type vmSnapshot struct {
	env, global *lua.LTable
	globalMeta  lua.LValue
	stringMeta  lua.LValue
	globals     []tableEntry
	globalSet   map[lua.LValue]lua.LValue
	tables      []tableSnapshot
	functions   []*lua.LFunction
	functionEnv []*lua.LTable
}

func (p *Provider) newVM() *vm {
	L := lua.NewState(lua.Options{
		SkipOpenLibs:        true,
		RegistrySize:        256,
		RegistryMaxSize:     lua.RegistrySize,
		MinimizeStackMemory: true,
	})
	v := &vm{L: L}

	// Open only safe standard libraries
	for _, pair := range []struct {
		name string
		open lua.LGFunction
	}{
		{"base", lua.OpenBase},
		{"math", lua.OpenMath},
		{"string", lua.OpenString},
		{"table", lua.OpenTable},
	} {
		L.Push(L.NewFunction(pair.open))
		L.Push(lua.LString(pair.name))
		L.Call(1, 0)
	}

	// Override dangerous base functions with no-ops
	L.SetGlobal("dofile", L.NewFunction(func(L *lua.LState) int { return 0 }))
	L.SetGlobal("loadfile", L.NewFunction(func(L *lua.LState) int { return 0 }))
	L.SetGlobal("load", L.NewFunction(func(L *lua.LState) int {
		L.RaiseError("load() is disabled in sandbox")
		return 0
	}))

	// Register sandboxed libraries
	p.registerRequestLib(L, func() *upstreamFailure { return v.upstream })
	registerJSONLib(L)
	registerEnvLib(L, p.envWhitelist)

	// Register modules in package.loaded so require() works
	loaded := L.GetField(L.Get(lua.RegistryIndex), "_LOADED")
	L.SetField(loaded, "request", L.GetGlobal("request"))
	L.SetField(loaded, "json", L.GetGlobal("json"))
	L.SetField(loaded, "env", L.GetGlobal("env"))

	v.snap = takeSnapshot(L, loaded)
	return v
}

func takeSnapshot(L *lua.LState, loaded lua.LValue) vmSnapshot {
	s := vmSnapshot{
		env:        L.Env,
		global:     L.G.Global,
		globalMeta: L.GetMetatable(L.G.Global),
		stringMeta: L.GetMetatable(lua.LString("")),
		globalSet:  map[lua.LValue]lua.LValue{},
	}
	seen := map[*lua.LTable]bool{L.G.Global: true}
	seenFn := map[*lua.LFunction]bool{}
	var visit func(lua.LValue)
	visit = func(value lua.LValue) {
		switch value := value.(type) {
		case *lua.LTable:
			if seen[value] {
				return
			}
			seen[value] = true
			ts := tableSnapshot{table: value, meta: L.GetMetatable(value), entries: map[lua.LValue]lua.LValue{}}
			var children []lua.LValue
			value.ForEach(func(k, v lua.LValue) {
				ts.entries[k] = v
				children = append(children, k, v)
			})
			s.tables = append(s.tables, ts)
			children = append(children, ts.meta)
			for _, child := range children {
				visit(child)
			}
		case *lua.LFunction:
			if seenFn[value] {
				return
			}
			seenFn[value] = true
			s.functions = append(s.functions, value)
			s.functionEnv = append(s.functionEnv, value.Env)
			if value.Env != nil {
				visit(value.Env)
			}
		}
	}
	L.G.Global.ForEach(func(k, v lua.LValue) {
		s.globals = append(s.globals, tableEntry{k, v})
		s.globalSet[k] = v
	})
	for _, e := range s.globals {
		visit(e.key)
		visit(e.value)
	}
	visit(loaded)
	visit(s.stringMeta)
	visit(s.globalMeta)
	return s
}

// reset puts the globals back and reports whether the state is fit for
// another request.
func (v *vm) reset() bool {
	L, s := v.L, &v.snap
	L.SetTop(0)
	if L.Env != s.env || L.G.Global != s.global ||
		L.GetMetatable(s.global) != s.globalMeta || L.GetMetatable(lua.LString("")) != s.stringMeta {
		return false
	}
	var extra []lua.LValue
	s.global.ForEach(func(k, value lua.LValue) {
		if _, ok := s.globalSet[k]; !ok {
			extra = append(extra, k)
		}
	})
	for _, k := range extra {
		s.global.RawSet(k, lua.LNil)
	}
	for _, e := range s.globals {
		if s.global.RawGet(e.key) != e.value {
			s.global.RawSet(e.key, e.value)
		}
	}
	for i := range s.tables {
		t := &s.tables[i]
		if L.GetMetatable(t.table) != t.meta {
			return false
		}
		n, same := 0, true
		t.table.ForEach(func(k, value lua.LValue) {
			n++
			if same {
				if want, ok := t.entries[k]; !ok || want != value {
					same = false
				}
			}
		})
		if !same || n != len(t.entries) {
			return false
		}
	}
	for i, fn := range s.functions {
		if fn.Env != s.functionEnv[i] {
			return false
		}
	}
	return true
}
