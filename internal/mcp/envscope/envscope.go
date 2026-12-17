// Package envscope holds the multi-env authorization scope that flows from
// the authenticated MCP user through the request ctx into tool handlers.
//
// It lives in its own subpackage so both the MCP server (which attaches the
// scope at auth time) and the MCP tool handlers (which read it to resolve
// the target env per call) can import it without a cycle through the
// parent mcp package.
package envscope

import (
	"context"
	"slices"

	"github.com/adham90/opentrace/pkg/store"
)

// envScopeKey is the ctx key for EnvScope. Unexported so callers go through
// With / From rather than poking at the raw value.
type envScopeKey struct{}

// EnvScope describes which environments a request is authorized to read or
// write. A zero-value EnvScope has an empty Allowed slice, which means
// "no scope granted" — tool handlers treat it as denied.
//
// Valid shapes (see pkg/store.User doc):
//   - nil / empty slice        — denied
//   - []string{"production"}   — single-env, auto-fills
//   - []string{"staging","production"} — multi-env, env arg required
//
// There is no wildcard: every environment a token may touch is listed
// explicitly, and an entry only ever matches an environment of the same name.
type EnvScope struct {
	Allowed []string

	// UserID identifies the authenticated caller. It rides along here rather
	// than in its own ctx value because both transports already build the scope
	// from the same *store.User at the same call site, and per-caller state
	// (overview.catchup's cursor) needs an identity wherever the scope reaches.
	// Empty when no user was loaded — callers must treat that as "no identity"
	// rather than as a valid key.
	UserID string
}

// FromUser builds an EnvScope from a user's AllowedEnvironments. A nil
// user yields an empty scope (denied).
func FromUser(u *store.User) EnvScope {
	if u == nil {
		return EnvScope{}
	}
	envs := append([]string(nil), u.AllowedEnvironments...)
	return EnvScope{Allowed: envs, UserID: u.ID}
}

// Allows reports whether the scope permits the given environment: the env
// must be an explicit member of Allowed.
func (s EnvScope) Allows(env string) bool {
	return slices.Contains(s.Allowed, env)
}

// SoleEnv returns the single env the scope is pinned to, if any. It returns
// (env, true) only when Allowed has exactly one entry; in every other case
// (empty or multi-element) it returns ("", false).
//
// This is the auto-fill gate: single-env tokens skip the "pick one"
// requirement; everything else must pass environment explicitly.
func (s EnvScope) SoleEnv() (string, bool) {
	if len(s.Allowed) != 1 {
		return "", false
	}
	return s.Allowed[0], true
}

// IsEmpty reports whether the scope grants access to nothing.
func (s EnvScope) IsEmpty() bool {
	return len(s.Allowed) == 0
}

// Mode returns a short label describing the scope shape. Used by
// setup:status and any other surface that reports scope to the agent.
func (s EnvScope) Mode() string {
	switch {
	case s.IsEmpty():
		return "denied"
	case len(s.Allowed) == 1:
		return "single"
	default:
		return "multi"
	}
}

// With returns ctx with the given scope attached.
func With(ctx context.Context, s EnvScope) context.Context {
	return context.WithValue(ctx, envScopeKey{}, s)
}

// From returns the scope attached via With, or an empty scope if none was
// attached. Callers that need to distinguish "no scope attached" from
// "scope explicitly empty" should use FromOK.
func From(ctx context.Context) EnvScope {
	s, _ := FromOK(ctx)
	return s
}

// FromOK returns the scope and a bool indicating whether one was actually
// attached. Useful in tests and in middleware that wants to reject requests
// reaching a handler without scope plumbing.
func FromOK(ctx context.Context) (EnvScope, bool) {
	if ctx == nil {
		return EnvScope{}, false
	}
	s, ok := ctx.Value(envScopeKey{}).(EnvScope)
	return s, ok
}
