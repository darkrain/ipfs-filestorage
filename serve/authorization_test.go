package serve

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/borg001/ipfs-filestorage/auth"
	"github.com/borg001/ipfs-filestorage/internal/config"
)

type testAuthorizer struct{}

func (testAuthorizer) Authorize(context.Context, *http.Request) (bool, error) {
	return true, nil
}

func TestConfigureCustomAuthorizer(t *testing.T) {
	cfg := config.AuthConfig{
		LuaScript:            "/unused-lua-script",
		HTTPCacheTTL:         3 * time.Second,
		HTTPCacheNegativeTTL: time.Second,
		HTTPCacheMaxEntries:  32,
	}
	want := auth.Settings{
		Timeout: 3 * time.Second, TTL: 3 * time.Second, NegativeTTL: time.Second, MaxEntries: 32,
	}
	adapter := testAuthorizer{}
	actual, err := configureAuthorizer(cfg, func(settings auth.Settings) (auth.Authorizer, error) {
		if settings != want {
			t.Fatalf("factory settings = %+v, want %+v", settings, want)
		}
		return adapter, nil
	})
	if err != nil || actual != adapter {
		t.Fatalf("authorizer = %v, error = %v", actual, err)
	}
	if _, err := configureAuthorizer(cfg, nil); err == nil {
		t.Fatal("default configuration did not try to read the configured Lua script")
	}
}
