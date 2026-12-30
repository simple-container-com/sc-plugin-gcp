// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/json"
	"fmt"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"

	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

// clusterIdentifierExtensionName is the kubeconfig context extension that carries
// a cluster identity independent of the endpoint in use.
//
// pulumi-kubernetes replaces its provider, and with it every object the provider
// manages, when the kubeconfig's active cluster entry (server, CA) changes. The
// exception is a clusterIdentifier that is already in state and stays the same.
// Consumer stacks only see the kubeconfig, so the identity travels inside it, in
// the context rather than the cluster entry: adding it there is an update.
const clusterIdentifierExtensionName = "simple-container.com/cluster-identifier"

type clusterIdentifierPayload struct {
	ID string `json:"id"`
}

// gkeClusterIdentifier is empty without a controlPlaneAccess block, which keeps
// the kubeconfig and the providers of every other cluster as they were.
func gkeClusterIdentifier(gkeInput *gcpApi.GkeAutopilotResource, clusterName string) string {
	if gkeInput.ControlPlaneAccess == nil {
		return ""
	}
	return fmt.Sprintf("projects/%s/locations/%s/clusters/%s", gkeInput.ProjectId, gkeInput.Location, clusterName)
}

func clusterIdentifierExtension(id string) string {
	if id == "" {
		return ""
	}
	return fmt.Sprintf("    extensions:\n    - name: %s\n      extension:\n        id: %q\n", clusterIdentifierExtensionName, id)
}

// kubeconfigClusterIdentifier reads the identity back, "" when there is none.
func kubeconfigClusterIdentifier(kubeconfig string) string {
	cfg, err := clientcmd.Load([]byte(kubeconfig))
	if err != nil {
		return ""
	}
	kubeCtx := cfg.Contexts[cfg.CurrentContext]
	if kubeCtx == nil {
		return ""
	}
	ext, ok := kubeCtx.Extensions[clusterIdentifierExtensionName].(*runtime.Unknown)
	if !ok {
		return ""
	}
	var payload clusterIdentifierPayload
	if err := json.Unmarshal(ext.Raw, &payload); err != nil {
		return ""
	}
	return payload.ID
}

// clusterIdentifierArg leaves the provider input unset for an empty identity.
func clusterIdentifierArg(id string) sdk.StringPtrInput {
	if id == "" {
		return nil
	}
	return sdk.String(id)
}

func validateControlPlaneAccess(gkeInput *gcpApi.GkeAutopilotResource) error {
	cfg := gkeInput.ControlPlaneAccess
	if err := cfg.Validate(); err != nil {
		return err
	}
	// SC core's DeployCaddyService creates its own Kubernetes provider and has no
	// way to take a cluster identifier. Switching its server address would delete
	// and recreate the ingress, load balancer address included.
	if cfg.KubeconfigUsesDns() && gkeInput.Caddy != nil && !gkeInput.Adopt {
		return errors.New("controlPlaneAccess: the kubeconfig cannot use the DNS endpoint on a cluster that declares caddy: " +
			"the server address change would replace the Caddy deployment and its load balancer. " +
			"Keep ipEndpoint on and kubeconfigEndpoint unset until SC core can pass a cluster identifier to the Caddy provider")
	}
	return nil
}
