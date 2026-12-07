// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

type recorder struct{ warns, infos []string }

func (r *recorder) warn(m string) { r.warns = append(r.warns, m) }
func (r *recorder) info(m string) { r.infos = append(r.infos, m) }
func (r *recorder) all() string   { return strings.Join(append(r.warns, r.infos...), "\n") }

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
	if len(r.warns) != 0 || len(r.infos) != 1 || r.infos[0] != "Caddy deployment patched" {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}

func TestAwaitCaddyPatchDoesNotPrintASecretValue(t *testing.T) {
	out := sdk.ToSecret(sdk.String("SECRET-MARKER")).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if strings.Contains(r.all(), "SECRET-MARKER") || len(r.infos) != 1 {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}

func TestAwaitCaddyPatchFailureIsAWarningNotAnError(t *testing.T) {
	out := sdk.String("x").ToStringOutput().ApplyT(func(string) (string, error) {
		return "", errors.New(`deployments.apps "caddy-production" is forbidden`)
	}).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if len(r.infos) != 0 || len(r.warns) != 1 || !strings.Contains(r.warns[0], "is forbidden") || !strings.Contains(r.warns[0], "dormant") {
		t.Fatalf("warns=%q infos=%q", r.warns, r.infos)
	}
}

func TestAwaitCaddyPatchWithholdsKubeconfigErrors(t *testing.T) {
	out := sdk.String("x").ToStringOutput().ApplyT(func(string) (string, error) {
		return "", errors.New("failed to create REST config: invalid proxy-url https://user:SECRET-MARKER@proxy")
	}).(sdk.StringOutput)
	r := &recorder{}
	awaitCaddyPatch(context.Background(), out, r.warn, r.info)
	if len(r.warns) != 1 || strings.Contains(r.all(), "SECRET-MARKER") || !strings.Contains(r.warns[0], "details withheld") {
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

func TestAwaitCaddyPatchGivesUpOnAPendingOutput(t *testing.T) {
	old := caddyPatchWait
	caddyPatchWait = 50 * time.Millisecond
	defer func() { caddyPatchWait = old }()
	pending, _, _ := sdk.NewOutput()
	r := &recorder{}
	start := time.Now()
	awaitCaddyPatch(context.Background(), pending.ApplyT(func(v any) string { return "never" }).(sdk.StringOutput), r.warn, r.info)
	if time.Since(start) > 5*time.Second || len(r.warns) != 1 || !strings.Contains(r.warns[0], "did not finish") {
		t.Fatalf("took %s, warns=%q infos=%q", time.Since(start), r.warns, r.infos)
	}
}

func TestCaddyPatchSkipReason(t *testing.T) {
	for _, c := range []struct {
		dryRun, hasService bool
		skip               bool
	}{
		{dryRun: true, hasService: true, skip: true},
		{dryRun: true, hasService: false, skip: true},
		{dryRun: false, hasService: false, skip: true},
		{dryRun: false, hasService: true, skip: false},
	} {
		if got := caddyPatchSkipReason(c.dryRun, c.hasService) != ""; got != c.skip {
			t.Errorf("dryRun=%v hasService=%v: skip=%v, want %v", c.dryRun, c.hasService, got, c.skip)
		}
	}
}
