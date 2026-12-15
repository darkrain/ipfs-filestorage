// Package auth defines the authorization hook for a custom Storage command.
package auth

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Authorizer evaluates the request after Storage normalizes its credential.
type Authorizer interface {
	Authorize(context.Context, *http.Request) (bool, error)
}

// ErrUpstreamUnavailable marks a failure to reach a decision. Storage
// responds with 503 so the client can distinguish it from an access denial.
var ErrUpstreamUnavailable = errors.New("auth upstream unavailable")

// Settings carries the authorization timeout and cache policy configured for
// this Storage instance. The authorizer decides how to apply that policy.
type Settings struct {
	Timeout     time.Duration
	TTL         time.Duration
	NegativeTTL time.Duration
	MaxEntries  int
}

// Factory constructs an authorizer when the server loads its configuration.
type Factory func(Settings) (Authorizer, error)
