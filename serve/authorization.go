package serve

import (
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/borg001/ipfs-filestorage/auth"
	"github.com/borg001/ipfs-filestorage/internal/auth/lua"
	"github.com/borg001/ipfs-filestorage/internal/config"
)

func configureAuthorizer(cfg config.AuthConfig, factory auth.Factory) (auth.Authorizer, error) {
	if factory != nil {
		timeout := cfg.LuaTimeoutMs
		if timeout <= 0 {
			timeout = 3000
		}
		authorizer, err := factory(auth.Settings{
			Timeout:     time.Duration(timeout) * time.Millisecond,
			TTL:         cfg.HTTPCacheTTL,
			NegativeTTL: cfg.HTTPCacheNegativeTTL,
			MaxEntries:  cfg.HTTPCacheMaxEntries,
		})
		if err != nil {
			return nil, err
		}
		if authorizer == nil {
			return nil, fmt.Errorf("custom authorizer factory returned nil")
		}
		log.Printf("[AUTH] Custom request authorizer configured")
		return authorizer, nil
	}

	if cfg.LuaScript == "" {
		log.Println("[AUTH] No Lua script configured — static API keys only")
		return nil, nil
	}
	script, err := os.ReadFile(cfg.LuaScript)
	if err != nil {
		return nil, fmt.Errorf("failed to read Lua script %q: %w", cfg.LuaScript, err)
	}
	envWhitelist := make(map[string]string)
	for _, key := range strings.Split(cfg.LuaEnvWhitelist, ",") {
		if k := strings.TrimSpace(key); k != "" {
			envWhitelist[k] = os.Getenv(k)
		}
	}
	provider := lua.NewProvider(
		string(script),
		cfg.LuaTimeoutMs,
		cfg.LuaMaxMemoryMB,
		envWhitelist,
		lua.HTTPCacheOptions{
			TTL:         cfg.HTTPCacheTTL,
			NegativeTTL: cfg.HTTPCacheNegativeTTL,
			MaxEntries:  cfg.HTTPCacheMaxEntries,
		},
		lua.VMPool{Size: cfg.LuaPoolSize},
	)
	log.Printf("[AUTH] Lua script configured (timeout=%dms, maxMemory=%dMB, pool=%d)",
		cfg.LuaTimeoutMs, cfg.LuaMaxMemoryMB, cfg.LuaPoolSize)
	if cfg.HTTPCacheTTL > 0 || cfg.HTTPCacheNegativeTTL > 0 {
		log.Printf("[AUTH] Lua request.get cache on (ttl=%s, negativeTTL=%s, maxEntries=%d)",
			cfg.HTTPCacheTTL, cfg.HTTPCacheNegativeTTL, cfg.HTTPCacheMaxEntries)
	}
	return provider, nil
}
