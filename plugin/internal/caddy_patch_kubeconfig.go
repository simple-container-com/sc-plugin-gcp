// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"path/filepath"

	"github.com/pkg/errors"
	"golang.org/x/oauth2"
	"k8s.io/client-go/tools/clientcmd"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

const gkeAuthPlugin = "gke-gcloud-auth-plugin"

// caddyPatchTokenSource is swapped in tests. GKE names the caller by email only
// when the token carries the userinfo.email scope; without it the caller is the
// service account's numeric ID and RBAC bound to the email does not match.
var caddyPatchTokenSource = func(ctx context.Context, credentials string) (oauth2.TokenSource, error) {
	return tokenSource(ctx, credentials, cloudPlatformScope, userinfoEmailScope)
}

// caddyPatchKubeconfig returns the kubeconfig the Caddy patch connects with: the
// cluster kubeconfig with gke-gcloud-auth-plugin replaced by an access token minted
// from the stack's own GCP credentials.
//
// The cluster kubeconfig asks gke-gcloud-auth-plugin for a token, and the plugin asks
// gcloud. In GitHub Actions gcloud is signed in only in the private configuration that
// InitStateStore hands back to SC core as CLOUDSDK_CONFIG. The Kubernetes provider is
// started by core and sees it; the Caddy patch runs in this plugin's own process, which
// does not, so the auth plugin exited 1 and every patch failed. The token is minted the
// way image pushes already authenticate, and only after the Service is applied, so it is
// fresh when the patch runs. The kubeconfig of the Kubernetes provider is not changed.
func caddyPatchKubeconfig(goCtx context.Context, kubeconfig, credentials string, after sdk.StringOutput) sdk.StringOutput {
	out := after.ApplyTWithContext(goCtx, func(ctx context.Context, _ string) (string, error) {
		ts, err := caddyPatchTokenSource(ctx, credentials)
		if err != nil {
			return "", errors.Wrap(err, "could not get a GCP token source for the Caddy patch")
		}
		token, err := ts.Token()
		if err != nil {
			return "", errors.Wrap(err, "could not mint a GCP access token for the Caddy patch")
		}
		return kubeconfigWithStaticToken(kubeconfig, token)
	}).(sdk.StringOutput)
	return sdk.ToSecret(out).(sdk.StringOutput)
}

// kubeconfigWithStaticToken replaces every gke-gcloud-auth-plugin user with the given
// bearer token. A kubeconfig with no such user is returned unchanged.
func kubeconfigWithStaticToken(kubeconfig string, token *oauth2.Token) (string, error) {
	if token == nil || token.AccessToken == "" {
		return "", errors.New("the GCP access token for the Caddy patch is empty")
	}
	cfg, err := clientcmd.Load([]byte(kubeconfig))
	if err != nil {
		// clientcmd can quote the input in its error; never pass it on.
		return "", errors.New("the cluster kubeconfig could not be parsed (details withheld)")
	}
	replaced := 0
	for _, user := range cfg.AuthInfos {
		if user == nil || user.Exec == nil || filepath.Base(user.Exec.Command) != gkeAuthPlugin {
			continue
		}
		user.Exec = nil
		user.Token = token.AccessToken
		replaced++
	}
	if replaced == 0 {
		return kubeconfig, nil
	}
	data, err := clientcmd.Write(*cfg)
	if err != nil {
		return "", errors.New("the Caddy patch kubeconfig could not be written (details withheld)")
	}
	return string(data), nil
}
