// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/pkg/errors"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/cloudrunv2"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/cloudscheduler"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/projects"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/secretmanager"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/serviceaccount"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/storage"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

// componentEndpointURLKey mirrors pApi.ComponentEndpointURLKey: SC core reads
// it after a Component dispatch to wire ingress.hostname through the parent
// registrar.
const componentEndpointURLKey = "_endpoint_url"

const (
	secretAccessorRole             = "roles/secretmanager.secretAccessor"
	serviceAccountTokenCreatorRole = "roles/iam.serviceAccountTokenCreator"
)

// serviceIgnoredFields are read back by the API with values the template never
// sets (scaling: manualInstanceCount 0, scalingMode ""), which would otherwise
// show an update on every no-change deploy.
var serviceIgnoredFields = []string{"scaling"}

// reservedCloudRunEnv are set by Cloud Run itself; a revision declaring them
// is rejected by the API.
var reservedCloudRunEnv = map[string]bool{
	"PORT": true, "K_SERVICE": true, "K_REVISION": true, "K_CONFIGURATION": true,
	"CLOUD_RUN_JOB": true, "CLOUD_RUN_EXECUTION": true, "CLOUD_RUN_TASK_INDEX": true,
	"CLOUD_RUN_TASK_ATTEMPT": true, "CLOUD_RUN_TASK_COUNT": true,
}

var (
	nonServiceNameChars = regexp.MustCompile(`[^a-z0-9-]+`)
	nonSecretIDChars    = regexp.MustCompile(`[^A-Za-z0-9_-]+`)
	nonLabelChars       = regexp.MustCompile(`[^a-z0-9_-]+`)
	nonSlugChars        = regexp.MustCompile(`[^a-z0-9]+`)
)

type runContainer struct {
	Args *cloudrunv2.ServiceTemplateContainerArgs
	Env  map[string]string
}

// runServiceSpec is everything provisionRunService needs, shared by the
// compose path and the Component path.
type runServiceSpec struct {
	Name        string
	ProjectID   string
	Region      string
	Description string
	Labels      map[string]string
	// Containers[0] is the ingress container; resource limits apply to it.
	Containers      []runContainer
	Secrets         map[string]string
	Extras          gcpApi.CloudRunExtras
	PublishEndpoint bool
	// SchedulerRegion is where Cloud Scheduler jobs live; empty means Region.
	SchedulerRegion string
	// VpcAccess is the effective Direct VPC egress block; nil leaves the
	// template without vpcAccess.
	VpcAccess *gcpApi.CloudRunVpcAccess
}

type runServiceResult struct {
	Service        *cloudrunv2.Service
	ServiceAccount *serviceaccount.Account
	Jobs           []*cloudscheduler.Job
}

// requiredAPIs lists the Service Usage APIs the spec needs enabled.
func (s *runServiceSpec) requiredAPIs() []string {
	apis := []string{"run.googleapis.com", "iam.googleapis.com"}
	if len(s.Secrets) > 0 {
		apis = append(apis, "secretmanager.googleapis.com")
	}
	if len(s.Extras.Schedules) > 0 {
		apis = append(apis, "cloudscheduler.googleapis.com")
	}
	return apis
}

func (s *runServiceSpec) validate() error {
	if s.Name == "" {
		return errors.New("cloudrun service name is empty")
	}
	if len(s.Containers) == 0 || s.Containers[0].Args == nil {
		return errors.Errorf("cloudrun %q has no containers", s.Name)
	}
	for _, c := range s.Containers {
		for k := range c.Env {
			if reservedCloudRunEnv[k] {
				return errors.Errorf("cloudrun %q: env %q is reserved by Cloud Run", s.Name, k)
			}
		}
	}
	for k := range s.Secrets {
		if reservedCloudRunEnv[k] {
			return errors.Errorf("cloudrun %q: secret env %q is reserved by Cloud Run", s.Name, k)
		}
	}
	if err := s.Extras.Validate(); err != nil {
		return err
	}
	if s.VpcAccess != nil {
		if _, err := s.VpcAccess.Resolve(s.ProjectID, s.Region); err != nil {
			return errors.Wrapf(err, "cloudrun %q", s.Name)
		}
	}
	return nil
}

// vpcAccessArgs maps the resolved block to Direct VPC egress; nil when unset.
func (s *runServiceSpec) vpcAccessArgs() (*cloudrunv2.ServiceTemplateVpcAccessArgs, error) {
	if s.VpcAccess == nil {
		return nil, nil
	}
	ni, err := s.VpcAccess.Resolve(s.ProjectID, s.Region)
	if err != nil {
		return nil, err
	}
	iface := &cloudrunv2.ServiceTemplateVpcAccessNetworkInterfaceArgs{Subnetwork: sdk.String(ni.Subnetwork)}
	if ni.Network != "" {
		iface.Network = sdk.String(ni.Network)
	}
	if tags := sortedUnique(ni.Tags); len(tags) > 0 {
		iface.Tags = sdk.ToStringArray(tags)
	}
	return &cloudrunv2.ServiceTemplateVpcAccessArgs{
		Egress:            sdk.String(ni.Egress),
		NetworkInterfaces: cloudrunv2.ServiceTemplateVpcAccessNetworkInterfaceArray{iface},
	}, nil
}

// sharedVPCHost returns the subnetwork's project when it is not the service
// project (shared VPC), else "".
func (s *runServiceSpec) sharedVPCHost() string {
	if s.VpcAccess == nil {
		return ""
	}
	ni, err := s.VpcAccess.Resolve(s.ProjectID, s.Region)
	if err != nil || ni.Project == s.ProjectID {
		return ""
	}
	return ni.Project
}

const sharedVPCHint = "cloudrun %q: Direct VPC egress into shared VPC host project %q; the Cloud Run service agent " +
	"(service-<PROJECT_NUMBER>@serverless-robot-prod.iam.gserviceaccount.com of %q) needs roles/compute.networkUser on the subnetwork. " +
	"The plugin does not grant it across projects."

// effectiveVpcAccess is the per-service block when set, else the template one.
func effectiveVpcAccess(extras gcpApi.CloudRunExtras, tpl *gcpApi.CloudRunVpcAccess) *gcpApi.CloudRunVpcAccess {
	if extras.VpcAccess != nil {
		return extras.VpcAccess
	}
	return tpl
}

// provisionRunService registers the dedicated service account, its grants,
// Secret Manager secrets, the Cloud Run v2 service, invoker bindings and
// Cloud Scheduler jobs.
func provisionRunService(ctx *sdk.Context, spec runServiceSpec, provider sdk.ProviderResource) (*runServiceResult, error) {
	if err := spec.validate(); err != nil {
		return nil, err
	}
	opts := []sdk.ResourceOption{sdk.Provider(provider)}
	ingress, err := spec.Extras.IngressValue()
	if err != nil {
		return nil, err
	}
	labels := sanitizeLabels(spec.Labels)

	sa, err := serviceaccount.NewAccount(ctx, spec.Name+"-sa", &serviceaccount.AccountArgs{
		AccountId:   sdk.String(serviceAccountID(spec.Name)),
		Project:     sdk.String(spec.ProjectID),
		DisplayName: sdk.String(truncate(spec.Name, 100)),
		Description: sdk.String(fmt.Sprintf("Cloud Run runtime identity for %s (simple-container)", spec.Name)),
	}, opts...)
	if err != nil {
		return nil, errors.Wrapf(err, "create service account for cloudrun %q", spec.Name)
	}

	var grantDeps []sdk.Resource
	if spec.Extras.SelfTokenCreator {
		m, err := serviceaccount.NewIAMMember(ctx, spec.Name+"-sa-self-token-creator", &serviceaccount.IAMMemberArgs{
			ServiceAccountId: sa.Name,
			Role:             sdk.String(serviceAccountTokenCreatorRole),
			Member:           sa.Member,
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "grant self token creator to cloudrun %q", spec.Name)
		}
		grantDeps = append(grantDeps, m)
	}
	for _, role := range sortedUnique(spec.Extras.Roles) {
		m, err := projects.NewIAMMember(ctx, fmt.Sprintf("%s-sa-%s", spec.Name, slug(role)), &projects.IAMMemberArgs{
			Project: sdk.String(spec.ProjectID),
			Role:    sdk.String(role),
			Member:  sa.Member,
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "grant %s to cloudrun %q", role, spec.Name)
		}
		grantDeps = append(grantDeps, m)
	}
	for _, br := range uniqueBucketRoles(spec.Extras.BucketRoles) {
		m, err := storage.NewBucketIAMMember(ctx, fmt.Sprintf("%s-sa-bucket-%s-%s", spec.Name, shortHash(br.Bucket), slug(br.Role)), &storage.BucketIAMMemberArgs{
			Bucket: sdk.String(br.Bucket),
			Role:   sdk.String(br.Role),
			Member: sa.Member,
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "grant %s on bucket %q to cloudrun %q", br.Role, br.Bucket, spec.Name)
		}
		grantDeps = append(grantDeps, m)
	}

	secretEnvs := cloudrunv2.ServiceTemplateContainerEnvArray{}
	secretNames := sortedKeys(spec.Secrets)
	for _, envName := range secretNames {
		value := spec.Secrets[envName]
		id := secretID(spec.Name, envName)
		sec, err := secretmanager.NewSecret(ctx, id, &secretmanager.SecretArgs{
			SecretId:    sdk.String(id),
			Project:     sdk.String(spec.ProjectID),
			Labels:      sdk.ToStringMap(labels),
			Replication: &secretmanager.SecretReplicationArgs{Auto: &secretmanager.SecretReplicationAutoArgs{}},
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "create secret %q", id)
		}
		ver, err := secretmanager.NewSecretVersion(ctx, id+"-version", &secretmanager.SecretVersionArgs{
			Secret:     sec.ID(),
			SecretData: sdk.ToSecret(sdk.String(value)).(sdk.StringOutput),
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "create secret version for %q", id)
		}
		acc, err := secretmanager.NewSecretIamMember(ctx, id+"-accessor", &secretmanager.SecretIamMemberArgs{
			Project:  sdk.String(spec.ProjectID),
			SecretId: sec.SecretId,
			Role:     sdk.String(secretAccessorRole),
			Member:   sa.Member,
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "grant accessor on secret %q", id)
		}
		grantDeps = append(grantDeps, ver, acc)
		secretEnvs = append(secretEnvs, &cloudrunv2.ServiceTemplateContainerEnvArgs{
			Name: sdk.String(envName),
			ValueSource: &cloudrunv2.ServiceTemplateContainerEnvValueSourceArgs{
				SecretKeyRef: &cloudrunv2.ServiceTemplateContainerEnvValueSourceSecretKeyRefArgs{
					Secret:  sec.SecretId,
					Version: ver.Version,
				},
			},
		})
	}

	containers := make(cloudrunv2.ServiceTemplateContainerArray, 0, len(spec.Containers))
	for i, c := range spec.Containers {
		envs := cloudrunv2.ServiceTemplateContainerEnvArray{}
		for _, k := range sortedKeys(c.Env) {
			if _, isSecret := spec.Secrets[k]; isSecret {
				continue
			}
			envs = append(envs, &cloudrunv2.ServiceTemplateContainerEnvArgs{Name: sdk.String(k), Value: sdk.String(c.Env[k])})
		}
		envs = append(envs, secretEnvs...)
		if len(envs) > 0 {
			c.Args.Envs = envs
		}
		if i == 0 {
			if res := containerResources(spec.Extras); res != nil {
				c.Args.Resources = res
			}
		}
		containers = append(containers, c.Args)
	}

	tmpl := &cloudrunv2.ServiceTemplateArgs{
		Containers:     containers,
		Labels:         sdk.ToStringMap(labels),
		ServiceAccount: sa.Email,
	}
	if spec.Extras.MinInstances != nil || spec.Extras.MaxInstances != nil {
		scaling := &cloudrunv2.ServiceTemplateScalingArgs{}
		if spec.Extras.MinInstances != nil {
			scaling.MinInstanceCount = sdk.Int(*spec.Extras.MinInstances)
		}
		if spec.Extras.MaxInstances != nil {
			scaling.MaxInstanceCount = sdk.Int(*spec.Extras.MaxInstances)
		}
		tmpl.Scaling = scaling
	}
	if spec.Extras.Concurrency != nil {
		tmpl.MaxInstanceRequestConcurrency = sdk.Int(*spec.Extras.Concurrency)
	}
	if spec.Extras.Timeout != nil {
		tmpl.Timeout = sdk.String(fmt.Sprintf("%ds", *spec.Extras.Timeout))
	}
	vpc, err := spec.vpcAccessArgs()
	if err != nil {
		return nil, err
	}
	if vpc != nil {
		tmpl.VpcAccess = vpc
	}

	serviceArgs := &cloudrunv2.ServiceArgs{
		Name:               sdk.String(spec.Name),
		Project:            sdk.String(spec.ProjectID),
		Location:           sdk.String(spec.Region),
		Ingress:            sdk.String(ingress),
		Template:           tmpl,
		Labels:             sdk.ToStringMap(labels),
		DeletionProtection: sdk.BoolPtr(false),
		Description:        sdk.StringPtr(spec.Description),
	}
	if spec.Extras.InvokerIAMDisabled() {
		serviceArgs.InvokerIamDisabled = sdk.BoolPtr(true)
	}
	service, err := cloudrunv2.NewService(ctx, spec.Name, serviceArgs, append(opts, sdk.DependsOn(grantDeps), sdk.IgnoreChanges(serviceIgnoredFields))...)
	if err != nil {
		return nil, errors.Wrapf(err, "create cloudrun service %q", spec.Name)
	}

	if spec.Extras.IsPublic() {
		if _, err := cloudrunv2.NewServiceIamMember(ctx, spec.Name+"-invoker", &cloudrunv2.ServiceIamMemberArgs{
			Name:     service.Name,
			Project:  service.Project,
			Location: service.Location,
			Role:     sdk.String("roles/run.invoker"),
			Member:   sdk.String("allUsers"),
		}, opts...); err != nil {
			return nil, errors.Wrapf(err, "grant public invoker on cloudrun %q", spec.Name)
		}
	}
	for _, m := range sortedUnique(spec.Extras.InvokerMembers) {
		if _, err := cloudrunv2.NewServiceIamMember(ctx, fmt.Sprintf("%s-invoker-%s", spec.Name, shortHash(m)), &cloudrunv2.ServiceIamMemberArgs{
			Name:     service.Name,
			Project:  service.Project,
			Location: service.Location,
			Role:     sdk.String("roles/run.invoker"),
			Member:   sdk.String(m),
		}, opts...); err != nil {
			return nil, errors.Wrapf(err, "grant invoker %q on cloudrun %q", m, spec.Name)
		}
	}

	result := &runServiceResult{Service: service, ServiceAccount: sa}
	if len(spec.Extras.Schedules) > 0 {
		selfInvoker, err := cloudrunv2.NewServiceIamMember(ctx, spec.Name+"-sa-invoker", &cloudrunv2.ServiceIamMemberArgs{
			Name:     service.Name,
			Project:  service.Project,
			Location: service.Location,
			Role:     sdk.String("roles/run.invoker"),
			Member:   sa.Member,
		}, opts...)
		if err != nil {
			return nil, errors.Wrapf(err, "grant scheduler invoker on cloudrun %q", spec.Name)
		}
		for _, s := range spec.Extras.Schedules {
			job, err := newScheduleJob(ctx, spec, s, service, sa, append(opts, sdk.DependsOn([]sdk.Resource{selfInvoker}))...)
			if err != nil {
				return nil, err
			}
			result.Jobs = append(result.Jobs, job)
		}
	}

	ctx.Export(fmt.Sprintf("%s-cloudrun-url", spec.Name), service.Uri)
	ctx.Export(fmt.Sprintf("%s-cloudrun-name", spec.Name), service.Name)
	ctx.Export(fmt.Sprintf("%s-cloudrun-location", spec.Name), service.Location)
	ctx.Export(fmt.Sprintf("%s-cloudrun-service-account", spec.Name), sa.Email)
	if spec.PublishEndpoint {
		ctx.Export(componentEndpointURLKey, service.Uri)
	}
	return result, nil
}

func newScheduleJob(ctx *sdk.Context, spec runServiceSpec, s gcpApi.CloudRunSchedule, service *cloudrunv2.Service, sa *serviceaccount.Account, opts ...sdk.ResourceOption) (*cloudscheduler.Job, error) {
	method := strings.ToUpper(s.Method)
	if method == "" {
		method = "POST"
	}
	tz := s.TimeZone
	if tz == "" {
		tz = gcpApi.CloudRunDefaultScheduleTimeZone
	}
	headers := sdk.StringMap{}
	hasContentType := false
	for _, k := range sortedKeys(s.Headers) {
		headers[k] = sdk.String(s.Headers[k])
		if strings.EqualFold(k, "Content-Type") {
			hasContentType = true
		}
	}
	if s.Body != "" && !hasContentType {
		headers["Content-Type"] = sdk.String("application/json")
	}
	if tok := strings.TrimSpace(s.AppToken); tok != "" {
		headers[gcpApi.AppTokenHeader] = sdk.ToSecret(sdk.String("Bearer " + strings.TrimPrefix(tok, "Bearer "))).(sdk.StringOutput)
	}
	path := s.Path
	uri := service.Uri.ApplyT(func(u string) string {
		return strings.TrimRight(u, "/") + path
	}).(sdk.StringOutput)

	target := &cloudscheduler.JobHttpTargetArgs{
		Uri:        uri,
		HttpMethod: sdk.String(method),
		OidcToken: &cloudscheduler.JobHttpTargetOidcTokenArgs{
			ServiceAccountEmail: sa.Email,
			Audience:            service.Uri,
		},
	}
	if len(headers) > 0 {
		target.Headers = headers
	}
	if s.Body != "" {
		target.Body = sdk.String(base64.StdEncoding.EncodeToString([]byte(s.Body)))
	}
	jobName := fmt.Sprintf("%s-%s", spec.Name, s.Name)
	job, err := cloudscheduler.NewJob(ctx, jobName, &cloudscheduler.JobArgs{
		Name:            sdk.String(jobName),
		Project:         sdk.String(spec.ProjectID),
		Region:          sdk.String(lo.CoalesceOrEmpty(spec.SchedulerRegion, spec.Region)),
		Schedule:        sdk.String(strings.TrimSpace(s.Cron)),
		TimeZone:        sdk.String(tz),
		AttemptDeadline: sdk.String(fmt.Sprintf("%ds", scheduleDeadline(s, spec.Extras))),
		RetryConfig:     scheduleRetryConfig(s.RetryCount),
		HttpTarget:      target,
		Description:     sdk.String(fmt.Sprintf("simple-container schedule %q for %s", s.Name, spec.Name)),
	}, opts...)
	if err != nil {
		return nil, errors.Wrapf(err, "create scheduler job %q", jobName)
	}
	return job, nil
}

// schedulerDefaultMinBackoff is Cloud Scheduler's own default minBackoffDuration.
const schedulerDefaultMinBackoff = "5s"

// scheduleRetryConfig: the provider drops a zero retryCount and sends
// retryConfig {}, which Cloud Scheduler stores as no retryConfig, so state never
// matches the input and every provision plans "+ retryConfig". For 0 the block
// carries minBackoffDuration at its server default: it round-trips, and an
// N -> 0 change still rewrites retryConfig without retryCount.
func scheduleRetryConfig(retryCount *int) *cloudscheduler.JobRetryConfigArgs {
	if n := lo.FromPtr(retryCount); n > 0 {
		return &cloudscheduler.JobRetryConfigArgs{RetryCount: sdk.Int(n)}
	}
	return &cloudscheduler.JobRetryConfigArgs{
		RetryCount:         sdk.Int(0),
		MinBackoffDuration: sdk.String(schedulerDefaultMinBackoff),
	}
}

// scheduleDeadline defaults to the service request timeout, clamped to the
// Cloud Scheduler HTTP target range.
func scheduleDeadline(s gcpApi.CloudRunSchedule, extras gcpApi.CloudRunExtras) int {
	d := gcpApi.CloudRunDefaultTimeoutSeconds
	if extras.Timeout != nil {
		d = *extras.Timeout
	}
	if s.AttemptDeadline != nil {
		d = *s.AttemptDeadline
	}
	if d < 15 {
		d = 15
	}
	if d > 1800 {
		d = 1800
	}
	return d
}

func containerResources(e gcpApi.CloudRunExtras) *cloudrunv2.ServiceTemplateContainerResourcesArgs {
	limits := map[string]string{}
	if e.CPU != "" {
		limits["cpu"] = e.CPU
	}
	if e.Memory != "" {
		limits["memory"] = e.Memory
	}
	if len(limits) == 0 && e.CPUIdle == nil {
		return nil
	}
	res := &cloudrunv2.ServiceTemplateContainerResourcesArgs{}
	if len(limits) > 0 {
		res.Limits = sdk.ToStringMap(limits)
	}
	if e.CPUIdle != nil {
		res.CpuIdle = sdk.BoolPtr(*e.CPUIdle)
	}
	return res
}

// serviceAccountID is deterministic per service and fits the 6..30 char
// account id rule regardless of the service name length.
func serviceAccountID(serviceName string) string {
	return "sc-" + hashHex(serviceName, 10)
}

// secretID is <service>-<ENV_NAME>, restricted to Secret Manager's charset.
func secretID(serviceName, envName string) string {
	id := nonSecretIDChars.ReplaceAllString(serviceName+"-"+envName, "-")
	if len(id) > 255 {
		id = id[:246] + "-" + hashHex(id, 8)
	}
	return id
}

// cloudRunServiceName builds a Cloud Run service id: lowercase letters,
// digits and hyphens, starting with a letter, not ending with a hyphen, at
// most 49 characters.
func cloudRunServiceName(parts ...string) string {
	raw := strings.ToLower(strings.Join(parts, "-"))
	name := strings.Trim(nonServiceNameChars.ReplaceAllString(raw, "-"), "-")
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}
	if name == "" || name[0] < 'a' || name[0] > 'z' {
		name = "sc-" + name
	}
	if len(name) > 49 {
		name = strings.TrimRight(name[:40], "-") + "-" + hashHex(raw, 8)
	}
	return strings.TrimRight(name, "-")
}

func sanitizeLabels(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		v = nonLabelChars.ReplaceAllString(strings.ToLower(v), "-")
		out[k] = truncate(v, 63)
	}
	return out
}

func slug(s string) string {
	return strings.Trim(nonSlugChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func shortHash(s string) string { return hashHex(s, 8) }

func hashHex(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// uniqueBucketRoles drops repeated (bucket, role) pairs, which would
// otherwise register two IAM members under one URN.
func uniqueBucketRoles(in []gcpApi.CloudRunBucketRole) []gcpApi.CloudRunBucketRole {
	seen := map[gcpApi.CloudRunBucketRole]bool{}
	out := make([]gcpApi.CloudRunBucketRole, 0, len(in))
	for _, br := range in {
		if seen[br] {
			continue
		}
		seen[br] = true
		out = append(out, br)
	}
	return out
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
