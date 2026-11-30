// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"

	"github.com/pkg/errors"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/cloudrun"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/cloudrunv2"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/clouds/pulumi/kubernetes"
	"gopkg.in/yaml.v3"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

// Cloudrun provisions a Google Cloud Run v2 Service from a compose-style
// client stack. Supports:
//
//   - **Multi-container** revisions. Cloud Run v2 serves traffic through
//     one ingress container (the one that binds `$PORT`) and any number
//     of sidecars. The ingress mapping is derived from the compose
//     config via `k8s.FindIngressContainer`; everything else goes in as
//     a sidecar.
//   - **Image build + push** to a parent-stack `gcp-artifact-registry`
//     resource, using the same `kubernetes.BuildAndPushImages` helper
//     the gke-autopilot template uses. Operators configure the target
//     registry via the template's `artifactRegistryResource` field.
//   - **Scale knobs** from `StackConfigCompose.Scale` (min/max instance
//     count) and `MaxInstanceRequestConcurrency` (defaults to Cloud
//     Run's own 80).
//   - **Identity, secrets, knobs, schedules** via the shared
//     provisionRunService: dedicated service account, Secret Manager env
//     refs, cloudExtras knobs (ingress, invoker, scaling, resources,
//     timeout, roles, Cloud Scheduler jobs). See README "cloudrun template".
//   - **Custom domain** (optional) via the registrar's
//     ProvisionDomainForEndpoint, or a v1 DomainMapping when
//     cloudExtras.domainMapping is set. A domain without a registrar fails.
//
// Required parent-stack resources — operator sets these on the template
// config in `server.yaml`:
//
//	templates:
//	  stack-per-app:
//	    type: cloudrun
//	    config:
//	      credentials: "${auth:gcloud}"
//	      projectId: "${auth:gcloud.projectId}"
//	      region: us-central1
//	      artifactRegistryResource: smoke-registry
//
// `artifactRegistryResource` names a `type: gcp-artifact-registry`
// resource in the same parent stack; the compose images are pushed
// there before the Cloud Run service's `Image:` references them.
func Cloudrun(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if input.Descriptor.Type != gcpApi.TemplateTypeGcpCloudrun {
		return nil, errors.Errorf("unsupported template type %q", input.Descriptor.Type)
	}

	cloudrunInput, ok := input.Descriptor.Config.Config.(*gcpApi.CloudRunInput)
	if !ok {
		return nil, errors.Errorf("failed to convert cloudrun config for %q", input.Descriptor.Type)
	}
	if params.ParentStack == nil {
		return nil, errors.Errorf("cloudrun template requires a parent stack (artifact-registry is read from parent exports); none was wired to the plugin. If you are on an older SC core, bump past api #567 which added parent_info_json to ProvisionRequest.")
	}

	region := cloudrunInput.Region
	if region == "" {
		return nil, errors.Errorf("cloudrun template `region` is required (Cloud Run is a regional resource)")
	}
	registryResource := cloudrunInput.ArtifactRegistryResource
	if registryResource == "" {
		return nil, errors.Errorf("cloudrun template `artifactRegistryResource` is required: images from docker-compose are built and pushed to this registry before the Cloud Run service references them. Declare a `gcp-artifact-registry` resource in the parent stack and reference it here.")
	}
	if cloudrunInput.Deployment.StackConfig == nil {
		return nil, errors.Errorf("cloudrun stack config is nil for %q", input.Descriptor.Name)
	}
	if len(cloudrunInput.Deployment.Containers) == 0 {
		return nil, errors.Errorf("cloudrun stack %q has no containers to deploy", input.Descriptor.Name)
	}
	if cloudrunInput.Deployment.IngressContainer == nil {
		return nil, errors.Errorf("cloudrun stack %q has no ingress container (one of the compose services must bind a port)", input.Descriptor.Name)
	}

	if domain := cloudrunInput.Deployment.StackConfig.Domain; domain != "" && params.Registrar == nil {
		return nil, errors.Errorf("cloudrun stack %q declares domain %q but no registrar is wired to the plugin; declare a registrar in the parent stack or drop the domain", input.Descriptor.Name, domain)
	}

	stackName := input.StackParams.StackName
	environment := input.StackParams.Environment
	suffix := lo.If(params.ParentStack.DependsOnResource != nil, "--"+lo.FromPtr(params.ParentStack.DependsOnResource).Name).Else("")
	// Cloud Run service_id rules: lowercase letters + digits + hyphens,
	// must start with a letter, can't end with a hyphen, <50 chars. SC
	// core sets Descriptor.Name to the full stack FQN
	// (`organization/<project>/<stack>`), which has slashes and busts
	// those rules. Match GKE Autopilot's convention and build the name
	// from StackParams.StackName instead.
	serviceName := input.ToResName(stackName)

	// Validate cloudExtras, env and secrets before any image is built and
	// pushed: a typo must not cost a full build.
	if _, _, err := composeRunSpec(cloudrunInput, serviceName, stackName, environment, nil, params.ComputeContext); err != nil {
		return nil, errors.Wrapf(err, "cloudrun %q", serviceName)
	}

	// Build the GCP provider inline from the template's credentials. Same
	// shape every other GCP template uses.
	gcpProvider, err := buildCloudrunProvider(ctx, serviceName, &cloudrunInput.CloudRunTemplate)
	if err != nil {
		return nil, errors.Wrapf(err, "build gcp provider for cloudrun %q", serviceName)
	}

	// Enable the Cloud Run Admin API on the project before we try to
	// create a Service — otherwise the first provision in a fresh
	// project fails with HTTP 403 SERVICE_DISABLED. Same pattern the
	// artifactregistry, gke_autopilot and postgres bodies use for
	// their respective APIs.
	gcpServiceName := fmt.Sprintf("projects/%s/services/run.googleapis.com", cloudrunInput.ProjectId)
	if err := enableServicesAPI(ctx.Context(), &cloudrunInput.CloudRunTemplate.Credentials, gcpServiceName); err != nil {
		return nil, errors.Wrapf(err, "failed to enable %s", gcpServiceName)
	}

	// 1. Read the parent-stack artifact-registry URL. The plugin exports
	//    this under `<registryName>-url` at Provision time (see
	//    artifactregistry.go); the template consumer reads it here via
	//    the StackReference SC core already set up.
	params.Log.Info(ctx.Context(), "cloudrun %q: reading registry URL from parent %q", serviceName, params.ParentStack.FullReference)
	registryURL, err := resolveRegistryURL(ctx, input, params.ParentStack.FullReference, serviceName+suffix, registryResource)
	if err != nil {
		return nil, err
	}

	// 2. Mint a short-lived docker-push token for the registry.
	params.Log.Info(ctx.Context(), "cloudrun %q: authenticating against registry %q", serviceName, registryURL)
	dockerCreds, err := getDockerCredentialsWithAuthToken(ctx, input)
	if err != nil {
		return nil, errors.Wrapf(err, "obtain docker credentials for registry %q", registryURL)
	}

	// 3. Build and push every container image declared in the compose
	//    config. Returns `[]*kubernetes.ContainerImage` with resolved
	//    `ImageRef` outputs pointing at the pushed image in GAR.
	params.Log.Info(ctx.Context(), "cloudrun %q: building and pushing %d image(s) to %q",
		serviceName, len(cloudrunInput.Deployment.Containers), registryURL)
	images, err := kubernetes.BuildAndPushImages(ctx, kubernetes.BuildArgs{
		RegistryURL:      registryURL,
		RegistryUsername: lo.ToPtr(dockerCreds.Username),
		RegistryPassword: lo.ToPtr(dockerCreds.Password),
		Stack:            stack,
		Input:            input,
		Params:           params,
		Deployment:       cloudrunInput.Deployment,
		Opts:             []sdk.ResourceOption{},
	})
	if err != nil {
		return nil, errors.Wrapf(err, "build and push images for cloudrun %q", serviceName)
	}

	// 4. Build the containers (ingress first) and hand them to the shared
	//    provisioner: dedicated service account, Secret Manager env refs,
	//    knobs from cloudExtras, scheduler jobs.
	runSpec, dropped, err := composeRunSpec(cloudrunInput, serviceName, stackName, environment, images, params.ComputeContext)
	if err != nil {
		return nil, errors.Wrapf(err, "cloudrun %q", serviceName)
	}
	if len(dropped) > 0 {
		params.Log.Warn(ctx.Context(), "cloudrun %q: skipping empty secret(s) %v: Secret Manager rejects an empty payload", serviceName, dropped)
	}
	if host := runSpec.sharedVPCHost(); host != "" {
		params.Log.Warn(ctx.Context(), sharedVPCHint, serviceName, host, runSpec.ProjectID)
	}
	extras := runSpec.Extras
	for _, apiName := range runSpec.requiredAPIs() {
		if apiName == "run.googleapis.com" {
			continue
		}
		full := fmt.Sprintf("projects/%s/services/%s", cloudrunInput.ProjectId, apiName)
		if err := enableServicesAPI(ctx.Context(), &cloudrunInput.CloudRunTemplate.Credentials, full); err != nil {
			return nil, errors.Wrapf(err, "failed to enable %s", full)
		}
	}
	res, err := provisionRunService(ctx, runSpec, gcpProvider)
	if err != nil {
		return nil, errors.Wrapf(err, "provision cloudrun %q in %q", serviceName, environment)
	}

	// 5. Optional custom domain. Default: the registrar's
	//    ProvisionDomainForEndpoint (proxied CNAME to *.run.app plus a Host
	//    override, which Cloud Run needs to route). domainMapping: true keeps
	//    the v1 DomainMapping shape for registrars that do not proxy.
	domain := cloudrunInput.Deployment.StackConfig.Domain
	if domain != "" {
		params.Log.Info(ctx.Context(), "cloudrun %q: wiring custom domain %q", serviceName, domain)
		if extras.DomainMapping {
			if _, err := provisionCloudrunDomainMapping(ctx, serviceName, domain, region, res.Service, gcpProvider, stack, params); err != nil {
				return nil, errors.Wrapf(err, "provision domain mapping for cloudrun %q", serviceName)
			}
		} else if _, err := params.Registrar.ProvisionDomainForEndpoint(ctx, stack, pApi.DomainEndpoint{
			Name:       serviceName,
			Domain:     domain,
			TargetHost: runURIHost(res.Service.Uri),
		}); err != nil {
			return nil, errors.Wrapf(err, "provision domain %q for cloudrun %q", domain, serviceName)
		}
		ctx.Export(fmt.Sprintf("%s-cloudrun-domain", serviceName), sdk.String(domain))
	}

	return &api.ResourceOutput{Ref: res.Service}, nil
}

// composeCloudRunExtras reads Cloud Run knobs from a compose stack's
// cloudExtras and folds the legacy scale block in when the knobs are unset.
func composeCloudRunExtras(stackCfg *api.StackConfigCompose) (gcpApi.CloudRunExtras, error) {
	extras := gcpApi.CloudRunExtras{}
	if stackCfg == nil {
		return extras, nil
	}
	if stackCfg.CloudExtras != nil && *stackCfg.CloudExtras != nil {
		if err := decodeStrictYAML(*stackCfg.CloudExtras, &extras); err != nil {
			return extras, errors.Wrap(err, "cloudExtras")
		}
	}
	if scale := stackCfg.Scale; scale != nil && (scale.Min > 0 || scale.Max > 0) {
		if extras.MinInstances == nil {
			extras.MinInstances = lo.ToPtr(scale.Min)
		}
		if extras.MaxInstances == nil && scale.Max > 0 {
			extras.MaxInstances = lo.ToPtr(scale.Max)
		}
	}
	return extras, extras.Validate()
}

// decodeStrictYAML decodes in into out and fails on keys out does not
// declare, so a typo in cloudExtras is an error rather than a silent no-op.
func decodeStrictYAML(in any, out any) error {
	b, err := yaml.Marshal(in)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// composeRunSpec builds and validates the compose run spec. images may be
// nil to validate before the build; empty secrets are dropped and named.
func composeRunSpec(in *gcpApi.CloudRunInput, serviceName, stackName, environment string, images []*kubernetes.ContainerImage, computeContext pApi.ComputeContext) (runServiceSpec, []string, error) {
	extras, err := composeCloudRunExtras(in.Deployment.StackConfig)
	if err != nil {
		return runServiceSpec{}, nil, errors.Wrap(err, "cloudExtras")
	}
	containers, secrets := cloudrunContainers(in.Deployment, images, computeContext)
	dropped := dropEmptySecrets(secrets)
	spec := runServiceSpec{
		Name:        serviceName,
		ProjectID:   in.ProjectId,
		Region:      in.Region,
		Description: fmt.Sprintf("Cloud Run service for %s/%s (deployed by simple-container)", stackName, environment),
		Labels: map[string]string{
			"simple_container_com_env":   environment,
			"simple_container_com_stack": stackName,
		},
		Containers: containers,
		Secrets:    secrets,
		Extras:     extras,
		// Cloud Scheduler is missing in some Cloud Run regions (europe-north1).
		SchedulerRegion: lo.CoalesceOrEmpty(extras.SchedulerRegion, in.SchedulerRegion),
		VpcAccess:       effectiveVpcAccess(extras, in.VpcAccess),
	}
	return spec, dropped, spec.validate()
}

// resolveRegistryURL reads the artifact registry URL the parent stack
// exports for registryResource and fails with the reference named when the
// parent has no such export.
func resolveRegistryURL(ctx *sdk.Context, input api.ResourceInput, parentRef, refPrefix, registryResource string) (string, error) {
	export := toRegistryUrlExport(toArtifactRegistryName(input, registryResource))
	url, err := pApi.GetValueFromStack[string](ctx, refPrefix+"-cloudrun-registryurl", parentRef, export, false)
	if err != nil {
		return "", errors.Wrapf(err, "read artifact registry URL %q from parent stack", registryResource)
	}
	if url == "" {
		return "", errors.Errorf("cloudrun template artifactRegistryResource %q: parent stack %q has no export %q; "+
			"declare a gcp-artifact-registry resource named %q in the parent stack (and provision it) or fix the reference",
			registryResource, parentRef, export, registryResource)
	}
	return url, nil
}

// dropEmptySecrets removes empty and whitespace-only values (Secret Manager
// rejects an empty payload) and returns the removed keys, sorted.
func dropEmptySecrets(secrets map[string]string) []string {
	var dropped []string
	for k, v := range secrets {
		if strings.TrimSpace(v) == "" {
			delete(secrets, k)
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return dropped
}

// runURIHost turns the service uri output into the bare host the registrar
// wants as TargetHost.
func runURIHost(uri sdk.StringOutput) sdk.StringOutput {
	return uri.ApplyT(func(u string) (string, error) {
		if u == "" {
			return "", nil
		}
		parsed, err := url.Parse(u)
		if err != nil {
			return "", errors.Wrapf(err, "parse cloudrun uri %q", u)
		}
		return parsed.Host, nil
	}).(sdk.StringOutput)
}

// buildCloudrunProvider builds the pulumi-gcp provider for a Cloud Run
// service from the template credentials. Its project is tpl.ProjectId (the
// same embedded field), which every resource also sets explicitly.
func buildCloudrunProvider(ctx *sdk.Context, serviceName string, tpl *gcpApi.CloudRunTemplate) (sdk.ProviderResource, error) {
	stackName := serviceName + "-cloudrun"
	provOut, err := Provider(ctx, api.Stack{Name: stackName}, api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type:   gcpApi.ProviderType,
			Name:   stackName,
			Config: api.Config{Config: &tpl.Credentials},
		},
		StackParams: &api.StackParams{StackName: stackName},
	}, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		return nil, errors.Wrap(err, "build gcp provider")
	}
	p, ok := provOut.Ref.(sdk.ProviderResource)
	if !ok {
		return nil, errors.Errorf("gcp Provider returned %T, not sdk.ProviderResource", provOut.Ref)
	}
	return p, nil
}

// cloudrunContainers maps the compose-derived containers to runContainers,
// ingress first. Env merges the compose service's own environment with the
// `uses:` env (compose wins), then client.yaml `env` on top. Secret env
// (`uses:` plus client.yaml `secrets`, which wins) is returned separately
// so it lands in Secret Manager, not in plain env.
func cloudrunContainers(deployment k8s.DeploymentConfig, images []*kubernetes.ContainerImage, computeContext pApi.ComputeContext) ([]runContainer, map[string]string) {
	imageByName := map[string]sdk.StringOutput{}
	for _, img := range images {
		imageByName[img.Container.Name] = img.ImageName
	}

	ingressName := ""
	if deployment.IngressContainer != nil {
		ingressName = deployment.IngressContainer.Name
	}

	ordered := make([]k8s.CloudRunContainer, 0, len(deployment.Containers))
	if ingressName != "" {
		for _, c := range deployment.Containers {
			if c.Name == ingressName {
				ordered = append(ordered, c)
				break
			}
		}
	}
	for _, c := range deployment.Containers {
		if c.Name != ingressName {
			ordered = append(ordered, c)
		}
	}

	secrets := map[string]string{}
	if computeContext != nil {
		for _, e := range computeContext.SecretEnvVariables() {
			if _, ok := secrets[e.Name]; !ok {
				secrets[e.Name] = e.Value
			}
		}
	}
	// client.yaml env/secrets beat compose and uses: values, as on gke-autopilot.
	var stackEnv map[string]string
	if deployment.StackConfig != nil {
		stackEnv = deployment.StackConfig.Env
		for k, v := range deployment.StackConfig.Secrets {
			secrets[k] = v
		}
	}

	result := make([]runContainer, 0, len(ordered))
	for _, c := range ordered {
		container := &cloudrunv2.ServiceTemplateContainerArgs{
			Name:  sdk.String(c.Name),
			Image: imageByName[c.Name],
		}
		if len(c.Command) > 0 {
			container.Commands = sdk.ToStringArray(c.Command)
		}
		if len(c.Args) > 0 {
			container.Args = sdk.ToStringArray(c.Args)
		}
		envMap := make(map[string]string, len(c.Env))
		for k, v := range c.Env {
			envMap[k] = v
		}
		if computeContext != nil {
			for _, e := range computeContext.EnvVariables() {
				if _, ok := envMap[e.Name]; !ok {
					envMap[e.Name] = e.Value
				}
			}
		}
		for k, v := range stackEnv {
			envMap[k] = v
		}
		if c.Name == ingressName {
			if c.MainPort != nil {
				container.Ports = &cloudrunv2.ServiceTemplateContainerPortsArgs{
					ContainerPort: sdk.IntPtr(*c.MainPort),
				}
			} else if len(c.Ports) > 0 {
				container.Ports = &cloudrunv2.ServiceTemplateContainerPortsArgs{
					ContainerPort: sdk.IntPtr(c.Ports[0].Port),
				}
			}
		}
		result = append(result, runContainer{Args: container, Env: envMap})
	}
	return result, secrets
}

// provisionCloudrunDomainMapping attaches a custom hostname to the Cloud
// Run service via Cloud Run v1's DomainMapping (the v2 SDK does not
// expose it), then points a CNAME at the mapping's `ghs.googlehosted.com`
// target through the plugin's registrar bridge.
func provisionCloudrunDomainMapping(ctx *sdk.Context, serviceName, domain, region string, service *cloudrunv2.Service, provider sdk.ProviderResource, stack api.Stack, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if params.Registrar == nil {
		return nil, errors.Errorf("cloudrun %q: domain %q needs a registrar, none is wired", serviceName, domain)
	}
	mapping, err := cloudrun.NewDomainMapping(ctx, fmt.Sprintf("%s-domain-mapping", serviceName), &cloudrun.DomainMappingArgs{
		Location: sdk.String(region),
		Name:     sdk.String(domain),
		Metadata: &cloudrun.DomainMappingMetadataArgs{
			Namespace: service.Project,
		},
		Spec: &cloudrun.DomainMappingSpecArgs{
			RouteName: service.Name,
		},
	}, sdk.Provider(provider))
	if err != nil {
		return nil, errors.Wrapf(err, "create domain mapping for %q → %q", domain, serviceName)
	}

	// Cloud Run DomainMapping returns `ghs.googlehosted.com` as the CNAME
	// target once the ResourceRecords[] field resolves. Create the CNAME
	// through the registrar bridge with the resolved target.
	cnameTarget := mapping.Statuses.ApplyT(func(statuses []cloudrun.DomainMappingStatus) string {
		for _, s := range statuses {
			for _, r := range s.ResourceRecords {
				if r.Type != nil && *r.Type == "CNAME" && r.Rrdata != nil {
					return *r.Rrdata
				}
			}
		}
		return "ghs.googlehosted.com"
	}).(sdk.StringOutput)
	dnsRecord, err := params.Registrar.NewRecord(ctx, api.DnsRecord{
		Name:     domain,
		Type:     "CNAME",
		ValueOut: cnameTarget,
		Proxied:  true,
	})
	if err != nil {
		return nil, errors.Wrapf(err, "create CNAME %q for cloudrun %q", domain, serviceName)
	}

	ctx.Export(fmt.Sprintf("%s-cloudrun-domain", serviceName), sdk.String(domain))
	ctx.Export(fmt.Sprintf("%s-cloudrun-domain-mapping", serviceName), mapping.Name)
	return dnsRecord, nil
}
