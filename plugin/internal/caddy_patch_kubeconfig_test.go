// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"k8s.io/client-go/tools/clientcmd"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
)

// The shape generateKubeconfig renders for a GKE cluster.
const gkeKubeconfig = `
apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Y2EtZGF0YQ==
    server: https://203.0.113.10
  name: proj_europe-north1_cluster
contexts:
- context:
    cluster: proj_europe-north1_cluster
    user: proj_europe-north1_cluster
  name: proj_europe-north1_cluster
current-context: proj_europe-north1_cluster
kind: Config
preferences: {}
users:
- name: proj_europe-north1_cluster
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: gke-gcloud-auth-plugin
      installHint: Install gke-gcloud-auth-plugin
      provideClusterInfo: true
`

const tokenKubeconfig = `
apiVersion: v1
clusters:
- cluster:
    server: https://203.0.113.11
  name: c
contexts:
- context:
    cluster: c
    user: u
  name: c
current-context: c
kind: Config
users:
- name: u
  user:
    token: existing-token
`

func TestGkeKubeconfigNeedsTheExecPluginWithoutTheFix(t *testing.T) {
	// Negative control: the kubeconfig as rendered authenticates only through the exec
	// plugin, which is what failed in the plugin process.
	rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(gkeKubeconfig))
	if err != nil {
		t.Fatal(err)
	}
	if rc.ExecProvider == nil || rc.ExecProvider.Command != gkeAuthPlugin {
		t.Fatalf("expected the exec plugin, got %+v", rc.ExecProvider)
	}
	if rc.BearerToken != "" {
		t.Fatal("expected no bearer token")
	}
}

func TestKubeconfigWithStaticTokenReplacesTheExecPlugin(t *testing.T) {
	out, err := kubeconfigWithStaticToken(gkeKubeconfig, &oauth2.Token{AccessToken: "ya29.test"})
	if err != nil {
		t.Fatal(err)
	}
	rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(out))
	if err != nil {
		t.Fatal(err)
	}
	if rc.ExecProvider != nil {
		t.Fatalf("exec plugin still configured: %+v", rc.ExecProvider)
	}
	if rc.BearerToken != "ya29.test" {
		t.Fatalf("bearer token = %q", rc.BearerToken)
	}
	if rc.Host != "https://203.0.113.10" {
		t.Fatalf("host = %q", rc.Host)
	}
	if string(rc.CAData) != "ca-data" {
		t.Fatalf("CA data not kept: %q", rc.CAData)
	}
}

func TestKubeconfigWithStaticTokenLeavesOtherAuthAlone(t *testing.T) {
	out, err := kubeconfigWithStaticToken(tokenKubeconfig, &oauth2.Token{AccessToken: "ya29.test"})
	if err != nil {
		t.Fatal(err)
	}
	if out != tokenKubeconfig {
		t.Fatal("a kubeconfig without gke-gcloud-auth-plugin must be returned unchanged")
	}
	other := strings.Replace(gkeKubeconfig, "command: gke-gcloud-auth-plugin", "command: aws", 1)
	out, err = kubeconfigWithStaticToken(other, &oauth2.Token{AccessToken: "ya29.test"})
	if err != nil {
		t.Fatal(err)
	}
	if out != other {
		t.Fatal("another exec plugin must be left alone")
	}
}

func TestKubeconfigWithStaticTokenMatchesAnAbsolutePluginPath(t *testing.T) {
	abs := strings.Replace(gkeKubeconfig, "command: gke-gcloud-auth-plugin", "command: /usr/lib/google-cloud-sdk/bin/gke-gcloud-auth-plugin", 1)
	out, err := kubeconfigWithStaticToken(abs, &oauth2.Token{AccessToken: "ya29.test"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "gke-gcloud-auth-plugin") {
		t.Fatal("absolute plugin path not replaced")
	}
}

func TestKubeconfigWithStaticTokenErrors(t *testing.T) {
	if _, err := kubeconfigWithStaticToken(gkeKubeconfig, &oauth2.Token{}); err == nil {
		t.Fatal("empty token must fail")
	}
	if _, err := kubeconfigWithStaticToken(gkeKubeconfig, nil); err == nil {
		t.Fatal("nil token must fail")
	}
	secret := "users: [ {name: x, user: {token: very-secret-value}} ] :::"
	_, err := kubeconfigWithStaticToken(secret, &oauth2.Token{AccessToken: "ya29.test"})
	if err == nil {
		t.Fatal("unparseable kubeconfig must fail")
	}
	if strings.Contains(err.Error(), "very-secret-value") {
		t.Fatalf("error echoes the input: %v", err)
	}
}

type staticTS struct {
	tok *oauth2.Token
	err error
}

func (s staticTS) Token() (*oauth2.Token, error) { return s.tok, s.err }

func await(t *testing.T, out sdk.StringOutput) (internals.UnsafeAwaitOutputResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return internals.UnsafeAwaitOutput(ctx, out)
}

func TestCaddyPatchKubeconfigMintsAfterTheHashAndIsSecret(t *testing.T) {
	prev := caddyPatchTokenSource
	t.Cleanup(func() { caddyPatchTokenSource = prev })
	var gotCreds string
	caddyPatchTokenSource = func(_ context.Context, creds string) (oauth2.TokenSource, error) {
		gotCreds = creds
		return staticTS{tok: &oauth2.Token{AccessToken: "ya29.minted"}}, nil
	}

	res, err := await(t, caddyPatchKubeconfig(context.Background(), gkeKubeconfig, "", sdk.String("hash").ToStringOutput()))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Secret {
		t.Fatal("the patch kubeconfig carries a token and must be secret")
	}
	rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(res.Value.(string)))
	if err != nil {
		t.Fatal(err)
	}
	if rc.BearerToken != "ya29.minted" || rc.ExecProvider != nil {
		t.Fatalf("token=%q exec=%+v", rc.BearerToken, rc.ExecProvider)
	}
	if gotCreds != "" {
		t.Fatalf("ambient credentials expected, got %q", gotCreds)
	}
}

func TestCaddyPatchKubeconfigMintFailureFailsThePatch(t *testing.T) {
	prev := caddyPatchTokenSource
	t.Cleanup(func() { caddyPatchTokenSource = prev })
	caddyPatchTokenSource = func(context.Context, string) (oauth2.TokenSource, error) {
		return staticTS{err: errors.New("metadata server unreachable")}, nil
	}
	_, err := await(t, caddyPatchKubeconfig(context.Background(), gkeKubeconfig, "", sdk.String("hash").ToStringOutput()))
	if err == nil || !strings.Contains(err.Error(), "could not mint a GCP access token for the Caddy patch") {
		t.Fatalf("err = %v", err)
	}
}
