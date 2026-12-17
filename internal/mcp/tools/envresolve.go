package tools

import (
	"context"
	"fmt"

	"github.com/adham90/opentrace/internal/mcp/envscope"
	"github.com/adham90/opentrace/pkg/store"
)

// ResolveEnv decides which environment a tool call should target.
//
// Resolution order (see docs/multi-env-support.md decision #3):
//
//  1. If the caller passed environment=<name>, it must be in the token's
//     scope. Out-of-scope values return an error — never silently clamp.
//  2. Otherwise, if the token covers exactly one env, that env is
//     auto-filled (the silent single-env path).
//  3. Otherwise (multi-env token, empty scope), return an error asking
//     the agent to specify environment explicitly.
//
// Tests and non-MCP callers that invoke handlers without running them
// through the HTTP/stdio transports see NO scope attached to the ctx. In
// that case we return the explicit arg (or "") so the underlying query runs
// unfiltered. Both transports always attach a scope, so this path never
// serves real MCP traffic.
func ResolveEnv(ctx context.Context, args map[string]any) (string, error) {
	scope, scopeAttached := envscope.FromOK(ctx)
	requested := ArgString(args, "environment")
	if !scopeAttached {
		return requested, nil
	}

	if requested != "" {
		if !scope.Allows(requested) {
			return "", fmt.Errorf(
				"token not authorized for environment %q (allowed: %v)",
				requested, scope.Allowed,
			)
		}
		return requested, nil
	}

	if env, ok := scope.SoleEnv(); ok {
		return env, nil
	}

	if scope.IsEmpty() {
		return "", fmt.Errorf(
			"this token has no environment scope — ask an admin to grant access",
		)
	}

	return "", fmt.Errorf(
		"environment required — choose from %v", scope.Allowed,
	)
}

// ResolveEnvStrict is ResolveEnv for writes that must target exactly one
// concrete environment, such as watch creation (decision #6): an explicit
// environment="*" is rejected even before the scope check.
func ResolveEnvStrict(ctx context.Context, args map[string]any) (string, error) {
	if ArgString(args, "environment") == store.SharedConnectorEnv {
		return "", fmt.Errorf(
			"environment cannot be %q — this action requires a specific env",
			store.SharedConnectorEnv,
		)
	}
	return ResolveEnv(ctx, args)
}
