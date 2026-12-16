package mediagrant

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/redis/go-redis/v9"
)

func TestGrantRedisPoolDefaults(t *testing.T) {
	state, err := NewState("redis://127.0.0.1:6379/0", "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	opts := state.client.Options()
	if opts.PoolSize != 64 || opts.PoolTimeout != 200*time.Millisecond || opts.MaxRetries != 0 || !opts.ContextTimeoutEnabled {
		t.Fatalf("unexpected media grant Redis configuration: pool=%d wait=%v retries=%d contextTimeout=%v", opts.PoolSize, opts.PoolTimeout, opts.MaxRetries, opts.ContextTimeoutEnabled)
	}
}

func TestGrantCheckCancelsStalledRedis(t *testing.T) {
	for _, tt := range []struct {
		name    string
		parent  time.Duration
		wantMax time.Duration
	}{
		{"own budget", 5 * time.Second, 2 * time.Second},
		{"shorter request budget", 100 * time.Millisecond, 700 * time.Millisecond},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := redis.NewClient(&redis.Options{
				Addr:                  "127.0.0.1:6379",
				ContextTimeoutEnabled: true,
				MaxRetries:            -1,
				Dialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				},
			})
			t.Cleanup(func() { client.Close() })
			state := &State{client: client, prefix: "media-grants:{test}:"}
			ctx, cancel := context.WithTimeout(context.Background(), tt.parent)
			defer cancel()
			started := time.Now()
			if err := state.Check(ctx, Claims{AssetID: 1}); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("want a deadline error, got %v", err)
			}
			if elapsed := time.Since(started); elapsed >= tt.wantMax {
				t.Fatalf("timed out after %v, expected less than %v", elapsed, tt.wantMax)
			}
		})
	}
}

func TestGrantCheckRetriesPoolTimeout(t *testing.T) {
	address := os.Getenv("MEDIA_REDIS_TEST_URL")
	if address == "" {
		t.Skip("set MEDIA_REDIS_TEST_URL")
	}
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	options := parsed.Query()
	options.Set("pool_size", "1")
	options.Set("pool_timeout", "100ms")
	parsed.RawQuery = options.Encode()
	namespace, err := randomVersion()
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewState(parsed.String(), namespace)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	defer state.Close()
	defer state.client.Del(ctx, state.prefix+"epoch")
	if err := state.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := state.Snapshot(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	claims := testClaims()
	claims.Epoch = snapshot.Epoch
	conn := state.client.Conn()
	defer conn.Close()
	if err := conn.Ping(ctx).Err(); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- state.Check(ctx, claims) }()
	deadline := time.Now().Add(500 * time.Millisecond)
	for state.client.PoolStats().Timeouts == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if state.client.PoolStats().Timeouts == 0 {
		t.Fatal("check did not wait on the occupied pool")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil || state.poolRetries.Load() == 0 {
		t.Fatalf("check did not recover after a pool timeout: %v", err)
	}
}

func TestRedisRevocationAndMutationRaces(t *testing.T) {
	address := os.Getenv("MEDIA_REDIS_TEST_URL")
	if address == "" {
		t.Skip("set MEDIA_REDIS_TEST_URL")
	}
	namespace, err := randomVersion()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewState(address, namespace)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer s.Close()
	defer func() {
		keys, err := s.client.Keys(ctx, s.prefix+"*").Result()
		if err == nil && len(keys) > 0 {
			s.client.Del(ctx, keys...)
		}
	}()
	if _, err := s.Snapshot(ctx, nil); err == nil {
		t.Fatal("missing epoch must fail closed")
	}
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	claim := testClaims()
	asset, file := AssetResource(claim.AssetID), FileResource(claim.SourceCID)
	before, err := s.Snapshot(ctx, []string{asset, file})
	if err != nil {
		t.Fatal(err)
	}
	claim.Epoch = before.Epoch
	claim.AssetVersion = before.Versions[asset]
	claim.FileVersion = before.Versions[file]
	if err := s.Check(ctx, claim); err != nil {
		t.Fatal(err)
	}
	finish, err := s.Begin(ctx, asset)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Begin(ctx, asset); err == nil {
		t.Fatal("concurrent writer acquired the same guard")
	}
	if err := s.Check(ctx, claim); err == nil {
		t.Fatal("download accepted during mutation")
	}
	locked, err := s.Snapshot(ctx, []string{asset, file})
	if err != nil {
		t.Fatal(err)
	}
	if locked.Blocked[asset] == "" || locked.Blocked[file] != "" {
		t.Fatal("mutation did not isolate the affected resource")
	}
	if err := finish(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, claim); !errors.Is(err, ErrRevoked) {
		t.Fatalf("old grant: %v", err)
	}
	after, err := s.Snapshot(ctx, []string{asset, file})
	if err != nil {
		t.Fatal(err)
	}
	if after.Versions[asset] == before.Versions[asset] {
		t.Fatal("mutation failed to advance version")
	}
	claim.AssetVersion = after.Versions[asset]
	if err := s.Check(ctx, claim); err != nil {
		t.Fatal(err)
	}
	if err := s.client.Del(ctx, s.prefix+"epoch").Err(); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, claim); err == nil {
		t.Fatal("state loss authorized old grant")
	}
	if err := s.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Check(ctx, claim); !errors.Is(err, ErrRevoked) {
		t.Fatalf("epoch reset: %v", err)
	}
	if err := s.Revoke(ctx, file); err != nil {
		t.Fatal(err)
	}
	if err := s.Revoke(ctx, file); err != nil {
		t.Fatal("delete must be idempotent", err)
	}
	deleted, err := s.Snapshot(ctx, []string{file})
	if err != nil {
		t.Fatal(err)
	}
	if deleted.Blocked[file] != "deleted" {
		t.Fatal("deleted file became grantable")
	}
}

func TestRevocationUsesCanonicalCID(t *testing.T) {
	v0 := "QmYwAPJzv5CZsnAzt8auVTLk23ktbJzdDdekkjbuWAvLRG"
	parsed, err := cid.Decode(v0)
	if err != nil {
		t.Fatal(err)
	}
	v1 := cid.NewCidV1(parsed.Type(), parsed.Hash()).String()
	if v0 == v1 || FileResource(v0) != FileResource(v1) {
		t.Fatal("CID aliases must share revocation state")
	}
}
