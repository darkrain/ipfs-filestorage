package main

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"strings"

	"github.com/borg001/ipfs-filestorage/internal/auth/lua"
	"github.com/borg001/ipfs-filestorage/internal/config"
	"github.com/borg001/ipfs-filestorage/internal/handler"
	"github.com/borg001/ipfs-filestorage/internal/middleware"
	"github.com/borg001/ipfs-filestorage/internal/publicmedia"
)

func main() {
	fmt.Println("ipfs-filestorage starting...")
	// Opt-in, reachable only in this container's network namespace. Never
	// register diagnostic handlers in the public file router.
	if os.Getenv("IAMFREE_DIAGNOSTICS") == "1" {
		listener, err := net.Listen("tcp", "127.0.0.1:6062")
		if err != nil {
			log.Fatal(err)
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		for _, name := range []string{"heap", "allocs", "goroutine"} {
			mux.Handle("/debug/pprof/"+name, pprof.Handler(name))
		}
		go func() { _ = http.Serve(listener, mux) }()
	}

	cfg := config.Load()
	handlers := handler.NewHandler(cfg)

	// Initialize Lua auth provider if configured
	var luaProvider *lua.Provider
	if cfg.Auth.LuaScript != "" {
		script, err := os.ReadFile(cfg.Auth.LuaScript)
		if err != nil {
			log.Fatalf("[AUTH] failed to read Lua script %q: %v", cfg.Auth.LuaScript, err)
		}

		envWhitelist := make(map[string]string)
		for _, key := range strings.Split(cfg.Auth.LuaEnvWhitelist, ",") {
			if k := strings.TrimSpace(key); k != "" {
				envWhitelist[k] = os.Getenv(k)
			}
		}
		luaProvider = lua.NewProvider(
			string(script),
			cfg.Auth.LuaTimeoutMs,
			cfg.Auth.LuaMaxMemoryMB,
			envWhitelist,
			lua.HTTPCacheOptions{
				TTL:         cfg.Auth.HTTPCacheTTL,
				NegativeTTL: cfg.Auth.HTTPCacheNegativeTTL,
				MaxEntries:  cfg.Auth.HTTPCacheMaxEntries,
			},
			lua.VMPool{Size: cfg.Auth.LuaPoolSize},
		)
		log.Printf("[AUTH] Lua script configured (timeout=%dms, maxMemory=%dMB, pool=%d)",
			cfg.Auth.LuaTimeoutMs, cfg.Auth.LuaMaxMemoryMB, cfg.Auth.LuaPoolSize)
		if cfg.Auth.HTTPCacheTTL > 0 || cfg.Auth.HTTPCacheNegativeTTL > 0 {
			log.Printf("[AUTH] Lua request.get cache on (ttl=%s, negativeTTL=%s, maxEntries=%d)",
				cfg.Auth.HTTPCacheTTL, cfg.Auth.HTTPCacheNegativeTTL, cfg.Auth.HTTPCacheMaxEntries)
		}
	} else {
		log.Println("[AUTH] No Lua script configured — static API keys only")
	}
	if cfg.MediaAccess.LinkCacheTTL > 0 || cfg.MediaAccess.CIDCacheTTL > 0 {
		log.Printf("[MEDIA] policy cache on (link ttl=%s, cid ttl=%s, maxEntries=%d)",
			cfg.MediaAccess.LinkCacheTTL, cfg.MediaAccess.CIDCacheTTL, cfg.MediaAccess.LinkCacheMaxEntries)
	}

	mux := http.NewServeMux()

	// File upload/download handlers
	mux.HandleFunc("POST /upload", handlers.HandleUpload)
	mux.HandleFunc("POST /upload-multiple", handlers.HandleUploadMultiple)
	mux.HandleFunc("GET /file/link/", handlers.HandleFileLink)
	mux.HandleFunc("GET /file/", handlers.HandleFile)
	mux.HandleFunc("DELETE /file/", handlers.HandleDelete)
	mux.HandleFunc("POST /admin/face-masks/refresh", handlers.HandleRefreshFaceMasks)
	mux.HandleFunc("GET /config", handlers.HandleConfig)

	// Video streaming handlers
	mux.HandleFunc("POST /upload-video", handlers.HandleUploadVideo)
	mux.HandleFunc("GET /stream/link/", handlers.HandleStreamLink)
	mux.HandleFunc("GET /stream/", handlers.HandleStreamMaster)
	mux.HandleFunc("GET /stream/segment/", handlers.HandleStreamSegment)

	// Default
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprintf(w, `{"error":"Not found"}`)
	})

	wrapped := middleware.Chain(
		mux,
		middleware.CORS(cfg.CORS.AllowedOrigins, cfg.CORS.AllowedHeaders),
		middleware.PanicRecovery(),
		middleware.SecurityHeaders(),
		middleware.RateLimit(middleware.RateLimitConfig{
			RPS:   cfg.RateLimit.RPS,
			Burst: cfg.RateLimit.Burst,
		}),
		middleware.AuthMiddlewareWithOptions(cfg.API.Keys, luaProvider, middleware.AuthOptions{
			MediaSessions: handlers.MediaSessions(),
			QueryTokens:   cfg.MediaGrants.QueryTokens,
		}),
	)

	// Public media packages (films of the platform's own sites) answer
	// /public/ ahead of authentication, with their own CORS and rate limit;
	// every other path goes to the authenticated router unchanged.
	var root http.Handler = wrapped
	public, err := publicmedia.New(publicmedia.Config{
		Packages:      cfg.PublicMedia.Packages,
		Origins:       cfg.PublicMedia.Origins,
		LinkTTL:       cfg.PublicMedia.LinkTTL,
		SigningKey:    cfg.PublicMedia.SigningKey,
		AllowNoOrigin: cfg.PublicMedia.AllowNoOrigin,
	}, handlers.Cluster())
	if err != nil {
		log.Fatalf("[PUBLIC] %v", err)
	}
	if public != nil {
		root = public.Mount(wrapped,
			middleware.PanicRecovery(),
			middleware.RateLimit(middleware.RateLimitConfig{
				RPS:   cfg.PublicMedia.RateLimit.RPS,
				Burst: cfg.PublicMedia.RateLimit.Burst,
			}),
		)
		log.Printf("[PUBLIC] media packages: %s", strings.Join(public.Names(), ", "))
	}

	port := os.Getenv("SERVER_PORT")
	if port == "" {
		port = cfg.Server.Port
	}

	log.Printf("Server listening on :%s", port)
	// The health check is answered ahead of the rate limit and authentication.
	if err := http.ListenAndServe(":"+port, handler.WithHealth(middleware.ServerErrorLog()(root))); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}
