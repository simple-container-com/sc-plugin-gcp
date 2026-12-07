// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
)

// caddyPatchWait bounds how long a deploy waits for the Caddy patch. The patch itself
// times out after 15 s; the rest is waiting for the Service's applied annotation.
var caddyPatchWait = 5 * time.Minute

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
// registrar awaits URNs. The patch stays non-critical: a failure or a wait longer than
// caddyPatchWait is logged as a warning and the deploy goes on. UnsafeAwaitOutput does
// not observe cancellation, so the deadline is enforced around it.
func awaitCaddyPatch(ctx context.Context, result sdk.StringOutput, warn, info func(msg string)) {
	type awaited struct {
		state internals.UnsafeAwaitOutputResult
		err   error
	}
	done := make(chan awaited, 1)
	go func() {
		state, err := internals.UnsafeAwaitOutput(ctx, result)
		done <- awaited{state, err}
	}()

	var got awaited
	select {
	case got = <-done:
	case <-time.After(caddyPatchWait):
		warn(fmt.Sprintf("Caddy deployment patch did not finish within %s, new or changed site entries stay dormant until Caddy restarts (non-critical)", caddyPatchWait))
		return
	}
	if got.err != nil {
		warn("Caddy deployment patch failed, new or changed site entries stay dormant until Caddy restarts (non-critical): " + safePatchError(got.err))
		return
	}
	if !got.state.Known {
		return
	}
	// The value is only "<namespace>/<deployment> patched", but the output inherits the
	// kubeconfig's secret flag, so it is not printed.
	info("Caddy deployment patched")
}

// safePatchError keeps a patch error useful (forbidden, not found, timeouts) without
// echoing kubeconfig content: client-go can quote kubeconfig fields when it fails to
// build a REST config, so those errors are replaced with a fixed message.
func safePatchError(err error) string {
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "kubeconfig") || strings.Contains(lower, "rest config") {
		return "the kubeconfig could not be loaded (details withheld)"
	}
	return msg
}

// caddyPatchSkipReason says why the Caddy patch must not run, or "" when it should.
// A preview must never touch the live Caddy deployment, and a workload without a
// Service publishes no caddyfile-entry for the patched hash to point at.
func caddyPatchSkipReason(dryRun, hasService bool) string {
	switch {
	case dryRun:
		return "preview"
	case !hasService:
		return "no Service, so no Caddy entry"
	}
	return ""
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
