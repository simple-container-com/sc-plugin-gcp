// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"errors"
	"strings"
	"testing"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

type recorder struct{ warns, infos []string }

func (r *recorder) warn(m string) { r.warns = append(r.warns, m) }
func (r *recorder) info(m string) { r.infos = append(r.infos, m) }

func TestAwaitCaddyPatchRunsThePatchAndReportsIt(t *testing.T) {
	ran := false
	out := sdk.String("caddy/caddy-production").ToStringOutput().ApplyT(func(s string) string {
		ran = true
		return s + " patched"
	}).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if !ran {
		t.Fatal("the patch apply did not run before awaitCaddyPatch returned")
	}
	if len(r.warns) != 0 || len(r.infos) != 1 || !strings.Contains(r.infos[0], "caddy/caddy-production patched") {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}

func TestAwaitCaddyPatchFailureIsAWarningNotAnError(t *testing.T) {
	out := sdk.String("x").ToStringOutput().ApplyT(func(string) (string, error) {
		return "", errors.New("deployments.apps \"caddy-production\" is forbidden")
	}).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if len(r.infos) != 0 || len(r.warns) != 1 || !strings.Contains(r.warns[0], "is forbidden") || !strings.Contains(r.warns[0], "dormant") {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}

func TestAwaitCaddyPatchUnknownInPreviewIsSilent(t *testing.T) {
	out := sdk.UnsafeUnknownOutput(nil).ApplyT(func(v any) string { return "never" }).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if len(r.warns)+len(r.infos) != 0 {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}
