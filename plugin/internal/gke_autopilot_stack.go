// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/json"
	"fmt"

	"github.com/pkg/errors"
	sdkK8s "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/clouds/pulumi/kubernetes"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

type GkeAutopilotOutput struct {
	Provider        *sdkK8s.Provider
	Images          []*kubernetes.ContainerImage
	SimpleContainer *kubernetes.SimpleContainer
}

func GkeAutopilotStack(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if input.Descriptor.Type != gcpApi.TemplateTypeGkeAutopilot {
		return nil, errors.Errorf("unsupported template type %q", input.Descriptor.Type)
	}

	// Trap 21 (version-skew) guardrail: gke-autopilot template reads
	// parent-stack exports (kubeconfig, registry URL). If
	// params.ParentStack is nil after api #567's wire-field lands, it
	// can only mean an older SC core that pre-dates the field — SC
	// core's deploy flow (pkg/clouds/pulumi/deploy.go:220) sets
	// ParentStack unconditionally before dispatching ANY template
	// Provision, and pkg/clouds/pulumi/deploy.go:97-99 refuses a child
	// stack with no template before any dispatch. So nil here is NOT
	// "preview with no parent" — it's always version skew.
	//
	// IMPORTANT: this invariant is TEMPLATE-TIER ONLY. The resource-tier
	// Provision dispatch path builds ProvisionParams elsewhere and may
	// not share the unconditional `ParentStack =` assignment. Any
	// resource-tier (non-template) Provision that grows a
	// params.ParentStack read must re-verify the invariant before
	// copying this guard pattern.
	//
	// See forge/docs/roadmap/items/
	// sc-plugin-provisionrequest-missing-parent-info.md + the companion
	// sc-plugin-template-parentstack-nilcheck-lint item.
	if params.ParentStack == nil {
		return nil, errors.Errorf("gke-autopilot template requires a parent stack (kubeconfig + registry URL are read from parent exports); none was wired to the plugin. If you are on an older SC core, bump past api #567 which added parent_info_json to ProvisionRequest.")
	}

	gkeAutopilotInput, ok := input.Descriptor.Config.Config.(*gcpApi.GkeAutopilotInput)
	if !ok {
		return nil, errors.Errorf("failed to convert gke autopilot config for %q", input.Descriptor.Type)
	}

	clusterResource := gkeAutopilotInput.GkeAutopilotTemplate.GkeClusterResource
	registryResource := gkeAutopilotInput.GkeAutopilotTemplate.ArtifactRegistryResource

	// Fix for custom stacks: ensure input.StackParams.ParentEnv is set correctly
	environment := input.StackParams.Environment
	if params.ParentStack != nil && params.ParentStack.ParentEnv != "" && params.ParentStack.ParentEnv != environment {
		// This is a custom stack - set ParentEnv so ToResName uses parent environment for resource naming
		input.StackParams.ParentEnv = params.ParentStack.ParentEnv
		params.Log.Info(ctx.Context(), "🔧 Custom stack detected: set input.StackParams.ParentEnv to %q for resource naming", params.ParentStack.ParentEnv)
	}

	clusterName := kubernetes.ToClusterName(input, clusterResource)
	registryName := toArtifactRegistryName(input, registryResource)
	stackName := input.StackParams.StackName
	fullParentReference := params.ParentStack.FullReference

	// Debug logging for custom stacks
	params.Log.Info(ctx.Context(), "🔍 DEBUG: GKE Autopilot stack deployment")
	params.Log.Info(ctx.Context(), "🔍 DEBUG: environment=%q, stackName=%q", environment, stackName)
	params.Log.Info(ctx.Context(), "🔍 DEBUG: input.StackParams.ParentEnv=%q", input.StackParams.ParentEnv)
	params.Log.Info(ctx.Context(), "🔍 DEBUG: params.ParentStack.ParentEnv=%q", params.ParentStack.ParentEnv)
	params.Log.Info(ctx.Context(), "🔍 DEBUG: clusterResource=%q, clusterName=%q", clusterResource, clusterName)
	params.Log.Info(ctx.Context(), "🔍 DEBUG: registryResource=%q, registryName=%q", registryResource, registryName)

	if clusterResource == "" {
		return nil, errors.Errorf("`clusterResource` must be specified for gke autopilot config for %q/%q in %q", stackName, input.Descriptor.Name, environment)
	}

	if registryResource == "" {
		return nil, errors.Errorf("`artifactRegistryResource` must be specified for gke autopilot config for %q/%q in %q", stackName, input.Descriptor.Name, environment)
	}

	suffix := lo.If(params.ParentStack.DependsOnResource != nil, "--"+lo.FromPtr(params.ParentStack.DependsOnResource).Name).Else("")
	params.Log.Info(ctx.Context(), "Getting kubeconfig for %q from parent stack %q (%q)", clusterName, fullParentReference, suffix)
	kubeConfig, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-stack-kubeconfig", clusterName, suffix), fullParentReference, toKubeconfigExport(clusterName), true)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get kubeconfig from parent stack's resources")
	}
	out := &GkeAutopilotOutput{}

	kubeProvider, err := sdkK8s.NewProvider(ctx, input.ToResName(stackName), clientKubeProviderArgs(kubernetes.SecretKubeconfig(kubeConfig), kubeconfigClusterIdentifier(kubeConfig)))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to provision kubeconfig provider for %q/%q in %q", stackName, input.Descriptor.Name, environment)
	}

	out.Provider = kubeProvider

	params.Log.Info(ctx.Context(), "Getting registry url for %q from parent stack %q (%q)", registryResource, fullParentReference, suffix)
	registryURL, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-stack-registryurl", clusterName, suffix), fullParentReference, toRegistryUrlExport(registryName), false)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get registry url from parent stack's %q resources for resource %q", fullParentReference, registryResource)
	}
	if registryURL == "" {
		return nil, errors.Errorf("parent stack's registry url is empty for stack %q", stackName)
	}

	params.Log.Info(ctx.Context(), "Authenticating against registry %q for stack %q", registryURL, stackName)
	gcpCreds, err := getDockerCredentialsWithAuthToken(ctx, input)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to obtain access token for registry %q for stack %q", registryURL, stackName)
	}

	params.Log.Info(ctx.Context(), "Building and pushing images to registry %q for stack %q in %q", registryURL, stackName, environment)
	images, err := kubernetes.BuildAndPushImages(ctx, kubernetes.BuildArgs{
		RegistryURL:      registryURL,
		RegistryUsername: lo.ToPtr(gcpCreds.Username),
		RegistryPassword: lo.ToPtr(gcpCreds.Password),
		Stack:            stack,
		Input:            input,
		Params:           params,
		Deployment:       gkeAutopilotInput.Deployment,
		Opts:             []sdk.ResourceOption{},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to build and push docker images for stack %q in %q", stackName, input.StackParams.Environment)
	}
	out.Images = images

	params.Log.Info(ctx.Context(), "Configure simple container deployment for stack %q in %q", stackName, environment)

	// Safely extract domain and ephemeral size from StackConfig with nil checking
	domain := ""
	var ephemeralSize string
	if gkeAutopilotInput.Deployment.StackConfig != nil {
		domain = gkeAutopilotInput.Deployment.StackConfig.Domain
		if gkeAutopilotInput.Deployment.StackConfig.Size != nil {
			ephemeralSize = gkeAutopilotInput.Deployment.StackConfig.Size.Ephemeral
		}
	}

	// Debug logging for affinity rules
	params.Log.Info(ctx.Context(), "🔍 DEBUG: gkeAutopilotInput.Deployment.Affinity: %+v", gkeAutopilotInput.Deployment.Affinity)
	if gkeAutopilotInput.Deployment.Affinity != nil {
		params.Log.Info(ctx.Context(), "🔍 DEBUG: GKE Affinity details - NodePool: %v, ComputeClass: %v, ExclusiveNodePool: %v",
			gkeAutopilotInput.Deployment.Affinity.NodePool,
			gkeAutopilotInput.Deployment.Affinity.ComputeClass,
			gkeAutopilotInput.Deployment.Affinity.ExclusiveNodePool)
	} else {
		params.Log.Info(ctx.Context(), "🔍 DEBUG: gkeAutopilotInput.Deployment.Affinity is nil")
	}

	// UseSSL gates two SC outputs in the kubernetes.Args contract:
	//   1. `import hsts` in the per-stack Caddyfile entry → the parent
	//      Caddy's `(hsts)` snippet then sets Strict-Transport-Security
	//      site-level AND redirects HTTP→HTTPS on X-Forwarded-Proto: http.
	//   2. The `ingress.kubernetes.io/ssl-redirect: false` annotation on
	//      the Ingress (Caddy owns the redirect, so the ingress shouldn't).
	//
	// We derive it from `lbConfig.https` (a per-stack yaml field that the
	// consumer already sets when their stack is HTTPS-fronted) rather than
	// introducing a new template-level knob — same signal, fewer concepts.
	// Net behaviour: stacks declaring `lbConfig.https: true` opt into the
	// HSTS snippet; everything else stays plain HTTP and the snippet stays
	// inert (its `redir @httpReq` would otherwise loop on origins without
	// a TLS cert).
	//
	// Pre-this-fix, the field was unset on the kubernetes.Args struct, so
	// it landed at the bool zero value and `import hsts` was never added —
	// silently dropping HSTS on every GKE Autopilot deploy regardless of
	// the consumer's lbConfig.https setting.
	var useSSL bool
	if sc := gkeAutopilotInput.Deployment.StackConfig; sc != nil {
		if err := sc.LBConfig.ValidateTls(); err != nil {
			return nil, err
		}
		// No edge-wide default on this path: GKE Autopilot's front door is the
		// cloud load balancer, and the gke-autopilot resource has no `originTls`
		// to inherit from.
		useSSL = sc.LBConfig.OriginTlsEnabled(nil)
	}

	kubeArgs := kubernetes.Args{
		Input:                  input,
		Deployment:             gkeAutopilotInput.Deployment,
		Images:                 images,
		Params:                 params,
		KubeProvider:           kubeProvider,
		ComputeContext:         params.ComputeContext,
		UseSSL:                 useSSL,
		GenerateCaddyfileEntry: domain != "",
		Annotations: map[string]string{
			"pulumi.com/patchForce": "true",
		},
		NodeSelector:          gkeAutopilotInput.Deployment.NodeSelector,
		Affinity:              gkeAutopilotInput.Deployment.Affinity,
		Tolerations:           gkeAutopilotInput.Deployment.Tolerations,
		VPA:                   gkeAutopilotInput.Deployment.VPA,                   // Pass VPA configuration to Kubernetes deployment
		ReadinessProbe:        gkeAutopilotInput.Deployment.ReadinessProbe,        // Pass global readiness probe configuration
		LivenessProbe:         gkeAutopilotInput.Deployment.LivenessProbe,         // Pass global liveness probe configuration
		StartupProbe:          gkeAutopilotInput.Deployment.StartupProbe,          // Pass global startup probe configuration
		ServiceType:           gkeAutopilotInput.Deployment.ServiceType,           // Pass Service type override (e.g. LoadBalancer for UDP)
		ExternalTrafficPolicy: gkeAutopilotInput.Deployment.ExternalTrafficPolicy, // e.g. Local, required for WebRTC return media on Autopilot
		EphemeralSize:         ephemeralSize,
	}

	params.Log.Info(ctx.Context(), "🔍 DEBUG: kubeArgs.Affinity passed to DeploySimpleContainer: %+v", kubeArgs.Affinity)

	sc, err := kubernetes.DeploySimpleContainer(ctx, kubeArgs)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to provision simple container for stack %q in %q", stackName, input.StackParams.Environment)
	}
	out.SimpleContainer = sc

	if domain != "" {
		if params.Registrar == nil {
			return nil, errors.Errorf("cannot provision domain %q for stack %q in %q: registrar is not configured", domain, stackName, input.StackParams.Environment)
		}
		clusterIPAddress, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s-%s%s-ip", stackName, input.StackParams.Environment, suffix), fullParentReference, kubernetes.ToIngressIpExport(clusterName), false)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get cluster IP address from parent stack's resources")
		}

		// Determine if domain should be proxied - defaults to true if not explicitly set to false
		domainProxied := true
		if gkeAutopilotInput.Deployment.StackConfig != nil && gkeAutopilotInput.Deployment.StackConfig.DomainProxied != nil {
			domainProxied = *gkeAutopilotInput.Deployment.StackConfig.DomainProxied
		}

		_, err = params.Registrar.NewRecord(ctx, api.DnsRecord{
			Name:    domain,
			Type:    "A",
			Value:   clusterIPAddress,
			Proxied: domainProxied,
		})
		if err != nil {
			return nil, errors.Wrapf(err, "failed to provision domain %q for stack %q in %q", domain, stackName, environment)
		}

		caddyCfgExport := kubernetes.ToCaddyConfigExport(clusterName)
		params.Log.Info(ctx.Context(), "Getting caddy config from parent stack %q (%s)", fullParentReference, caddyCfgExport)
		params.Log.Debug(ctx.Context(), "🔧 DEBUG: clusterName=%q, suffix=%q", clusterName, suffix)
		caddyConfigJson, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s-%s%s-caddy-cfg", stackName, input.StackParams.Environment, suffix), fullParentReference, caddyCfgExport, false)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get caddy config from parent stack's resources")
		}
		// DEBUG: Log caddy config JSON content and length for debugging
		params.Log.Debug(ctx.Context(), "🔧 DEBUG [GKE]: Caddy config JSON content: %q", caddyConfigJson)
		params.Log.Debug(ctx.Context(), "🔧 DEBUG [GKE]: Caddy config JSON length: %d", len(caddyConfigJson))
		params.Log.Debug(ctx.Context(), "🔧 DEBUG [GKE]: Caddy config JSON as bytes: %v", []byte(caddyConfigJson))

		var caddyCfg k8s.CaddyConfig
		err = json.Unmarshal([]byte(caddyConfigJson), &caddyCfg)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to unmarshal caddy config from parent stack: JSON was %q", caddyConfigJson)
		}

		// Attempt to patch caddy deployment annotations (non-critical - skip if it fails).
		// Use deployment name override if specified, otherwise resolve via the parent-aware helper
		// so sub-env client stacks (parentEnv != stackEnv) target the parent's caddy-<parentEnv>
		// deployment instead of a non-existent caddy-<stackEnv>.
		// input.StackParams.ParentEnv is reliably populated for this code path by the
		// custom-stack fix-up at the top of this function.
		defaultDeploymentName := kubernetes.CaddyDeploymentNameForChild(input.StackParams.Environment, input.StackParams.ParentEnv)
		deploymentName := lo.If(caddyCfg.DeploymentName != nil, lo.FromPtr(caddyCfg.DeploymentName)).Else(defaultDeploymentName)
		namespace := lo.If(caddyCfg.Namespace != nil, lo.FromPtr(caddyCfg.Namespace)).Else("caddy")

		// The patch is awaited below, so it really runs: skip it where it must not.
		// A preview must never touch the live Caddy deployment (a known hash would roll
		// the edge from a dry run), and a workload with no Service publishes no
		// caddyfile-entry, so its fallback hash is one no Caddy init container can find.
		switch reason := caddyPatchSkipReason(ctx.DryRun(), sc.Service != nil); {
		case reason != "":
			params.Log.Info(ctx.Context(), "Caddy deployment %s/%s is not patched: %s", namespace, deploymentName, reason)
		default:
			updateHash := kubernetes.CaddyUpdateHash(sc.Service, sc.CaddyfileEntry)
			authCfg, _ := input.Descriptor.Config.Config.(api.AuthConfig)
			var credentials string
			if authCfg != nil {
				credentials = authCfg.CredentialsValue()
			}
			kubeConfigOutput := caddyPatchKubeconfig(ctx.Context(), kubeConfig, credentials, updateHash)
			patchResult, patchErr := kubernetes.PatchDeployment(ctx, &kubernetes.DeploymentPatchArgs{
				PatchName:    input.ToResName(stackName),
				ServiceName:  deploymentName,
				Namespace:    namespace,
				KubeProvider: kubeProvider,
				Kubeconfig:   &kubeConfigOutput,
				// caddy-update-hash goes into spec.template.metadata so Caddy pods roll only when
				// the Caddyfile actually changes. Content-hash, not wall-clock time, prevents
				// spurious restarts (and Cloudflare 521s) on every pulumi up. Taken over the
				// Service's APPLIED annotation, which is also what orders this patch after it —
				// see kubernetes.CaddyUpdateHash.
				Annotations: map[string]sdk.StringOutput{
					kubernetes.AnnotationCaddyUpdateHash: updateHash,
				},
				// Informational annotations live on deployment metadata only — no pod restarts.
				DeploymentAnnotations: map[string]sdk.StringOutput{
					"simple-container.com/caddy-updated-by": sdk.String(stackName).ToStringOutput(),
					"simple-container.com/caddy-updated-at": updateHash.ApplyT(func(hash string) string {
						return hash[:8]
					}).(sdk.StringOutput),
				},
			})
			if patchErr != nil {
				// Log warning but continue - caddy annotation patch is not critical for deployment
				params.Log.Warn(ctx.Context(), "  Failed to patch caddy deployment annotations (non-critical): %v", patchErr)
			} else if patchResult != nil {
				warn, info := caddyPatchLoggers(ctx,
					func(msg string) { params.Log.Warn(ctx.Context(), "%s", msg) },
					func(msg string) { params.Log.Info(ctx.Context(), "%s", msg) })
				awaitCaddyPatch(ctx.Context(), *patchResult, warn, info)
			}
		}
	}

	return &api.ResourceOutput{Ref: out}, nil
}

// AccessTokenCreds + getDockerCredentialsWithAuthToken live in provider.go
// (lifted there in phase 4h so docker_image.go's RemoteImagePush path can
// reuse them without a circular import). Keep the canonical definition
// there; this file is their only other caller.

// clientKubeProviderArgs: server-side apply is required for DeploymentPatch.
// UpsertExistingObjects makes a create of an object that already exists a
// server-side apply PATCH instead of a POST. The stack's Namespace is
// RetainOnDelete, so a destroy drops it from state but leaves it in the
// cluster; a deployer that may patch but not create namespaces (RBAC cannot
// narrow create by name) can then adopt it on the next deploy. A namespace
// that does not exist still needs create rights.
func clientKubeProviderArgs(kubeconfig sdk.StringInput, clusterIdentifier string) *sdkK8s.ProviderArgs {
	return &sdkK8s.ProviderArgs{
		Kubeconfig:            kubeconfig,
		ClusterIdentifier:     clusterIdentifierArg(clusterIdentifier),
		EnableServerSideApply: sdk.BoolPtr(true),
		UpsertExistingObjects: sdk.BoolPtr(true),
	}
}
