// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"fmt"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
)

// awaitCaddyPatch blocks until the Caddy deployment patch has run and reports how it went.
//
// kubernetes.PatchDeployment registers no resource: the patch is a side effect inside an
// ApplyT, and its result was only ever observed by another ApplyT that logged it. Inside a
// plugin an orphan ApplyT is dead-stripped when the handler returns (TRAPS.md trap 15), so
// the patch never ran, logged nothing and failed nothing. Caddy then kept serving the
// Caddyfile it had rendered at its last restart, and new or changed site entries only went
// live when something else happened to restart the Caddy pods.
//
// Awaiting the output here makes the handler wait for the patch, the same way the
// registrar awaits URNs. The patch stays non-critical: a failure is logged as a warning
// and the deploy goes on. In a preview the hash is unknown and nothing runs.
func awaitCaddyPatch(ctx context.Context, result sdk.StringOutput, warn, info func(msg string)) {
	state, err := internals.UnsafeAwaitOutput(ctx, result)
	if err != nil {
		warn(fmt.Sprintf("Caddy deployment patch failed, new or changed site entries stay dormant until Caddy restarts (non-critical): %v", err))
		return
	}
	if !state.Known {
		return
	}
	info(fmt.Sprintf("Caddy deployment patched: %v", state.Value))
}

// caddyPatchLoggers routes awaitCaddyPatch's messages to the Pulumi engine log, which
// reaches the deploy output, and to the SC logger.
func caddyPatchLoggers(ctx *sdk.Context, scWarn, scInfo func(string)) (warn, info func(string)) {
	warn = func(msg string) {
		_ = ctx.Log.Warn(msg, nil)
		scWarn(msg)
	}
	info = func(msg string) {
		_ = ctx.Log.Info(msg, nil)
		scInfo(msg)
	}
	return warn, info
}
