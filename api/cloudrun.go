// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"regexp"
	"strings"

	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/clouds/compose"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
)

// TemplateTypeGcpCloudrun is the parent-template discriminator for the
// GCP Cloud Run compose-style template.
const TemplateTypeGcpCloudrun = "cloudrun"

// AlertsConfig holds the alerting knobs a Cloud Run deployment exposes.
// Carried from in-tree verbatim — no plugin consumes or validates these
// yet, but they shape the parent YAML operators already have on disk.
type AlertsConfig struct {
	MaxErrors MaxErrorConfig
	Discord   DiscordCfg
	Telegram  TelegramCfg
}

type TelegramCfg struct {
	DefaultChatId string
}

type DiscordCfg struct {
	WebhookId string
}

type MaxErrorConfig struct {
	ErrorLogMessageRegexp string
	MaxErrorCount         int
}

// CloudRunTemplate is the template config for `type: cloudrun`. Extends
// the base `TemplateConfig` (Credentials) with:
//
//   - `ArtifactRegistryResource` — name of a parent-stack
//     `gcp-artifact-registry` resource. Images from the client stack's
//     docker-compose are built and pushed there before the Cloud Run
//     service references them. Required: Cloud Run pulls images from GAR,
//     not from arbitrary registries.
//   - `Region` — Cloud Run deployment region (e.g. `us-central1`).
//     Required: Cloud Run is a regional resource.
//
// Operators who used the stub body of this template (phase 4e lift from
// in-tree) will find the stub never declared either field; they are new
// to this slice and the Provision body now requires both. Operators who
// never went past the stub have no state to carry forward.
type CloudRunTemplate struct {
	TemplateConfig           `json:",inline" yaml:",inline"`
	ArtifactRegistryResource string `json:"artifactRegistryResource,omitempty" yaml:"artifactRegistryResource,omitempty"`
	Region                   string `json:"region,omitempty" yaml:"region,omitempty"`
	// SchedulerRegion hosts Cloud Scheduler jobs when Region has no Cloud
	// Scheduler (e.g. europe-north1). Empty means Region.
	SchedulerRegion string `json:"schedulerRegion,omitempty" yaml:"schedulerRegion,omitempty"`
	// VpcAccess applies Direct VPC egress to every service of this template
	// unless a service sets its own.
	VpcAccess *CloudRunVpcAccess `json:"vpcAccess,omitempty" yaml:"vpcAccess,omitempty"`
}

// Cloud Run knob values.
const (
	CloudRunIngressAll                = "all"
	CloudRunIngressInternal           = "internal"
	CloudRunIngressInternalAndCloudLB = "internal-and-cloud-load-balancing"

	CloudRunInvokerPublic        = "public"
	CloudRunInvokerAuthenticated = "authenticated"
	// CloudRunInvokerPublicIAMDisabled serves unauthenticated traffic by turning
	// off the invoker IAM check instead of binding allUsers, which Domain
	// Restricted Sharing (iam.allowedPolicyMemberDomains) rejects.
	CloudRunInvokerPublicIAMDisabled = "public-iam-disabled"

	CloudRunComponentDefaultMaxInstances = 1
	CloudRunDefaultConcurrency           = 80
	CloudRunDefaultCPU                   = "1"
	CloudRunDefaultMemory                = "512Mi"
	CloudRunDefaultTimeoutSeconds        = 300
	CloudRunDefaultScheduleTimeZone      = "Etc/UTC"
)

// CloudRunExtras are the per-service Cloud Run knobs. A compose client stack
// sets them under `cloudExtras:`; a Component sets them under its top-level
// `cloudrun:` block (see CONTRACT.md of sc-components-gcp). Pointer fields
// distinguish "unset" from zero.
type CloudRunExtras struct {
	MaxInstances   *int                 `json:"maxInstances,omitempty" yaml:"maxInstances,omitempty"`
	MinInstances   *int                 `json:"minInstances,omitempty" yaml:"minInstances,omitempty"`
	Concurrency    *int                 `json:"concurrency,omitempty" yaml:"concurrency,omitempty"`
	CPU            string               `json:"cpu,omitempty" yaml:"cpu,omitempty"`
	Memory         string               `json:"memory,omitempty" yaml:"memory,omitempty"`
	CPUIdle        *bool                `json:"cpuIdle,omitempty" yaml:"cpuIdle,omitempty"`
	Timeout        *int                 `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Ingress        string               `json:"ingress,omitempty" yaml:"ingress,omitempty"`
	Invoker        string               `json:"invoker,omitempty" yaml:"invoker,omitempty"`
	InvokerMembers []string             `json:"invokerMembers,omitempty" yaml:"invokerMembers,omitempty"`
	Roles          []string             `json:"roles,omitempty" yaml:"roles,omitempty"`
	BucketRoles    []CloudRunBucketRole `json:"bucketRoles,omitempty" yaml:"bucketRoles,omitempty"`
	Schedules      []CloudRunSchedule   `json:"schedules,omitempty" yaml:"schedules,omitempty"`
	// SelfTokenCreator grants the runtime service account
	// roles/iam.serviceAccountTokenCreator on itself only, so it can sign blobs
	// (GCS signed URLs) without a key and without a project-wide grant.
	SelfTokenCreator bool `json:"selfTokenCreator,omitempty" yaml:"selfTokenCreator,omitempty"`
	// SchedulerRegion overrides the template's schedulerRegion for this service.
	SchedulerRegion string `json:"schedulerRegion,omitempty" yaml:"schedulerRegion,omitempty"`
	// DomainMapping keeps the v1 DomainMapping + CNAME to ghs.googlehosted.com
	// for a compose stack `domain:`. Off by default: the registrar's
	// ProvisionDomainForEndpoint (proxied CNAME + Host override to *.run.app)
	// is used instead, which works behind the Cloudflare proxy.
	DomainMapping bool `json:"domainMapping,omitempty" yaml:"domainMapping,omitempty"`
	// VpcAccess replaces the template's vpcAccess for this service.
	VpcAccess *CloudRunVpcAccess `json:"vpcAccess,omitempty" yaml:"vpcAccess,omitempty"`
}

// CloudRunBucketRole grants the service account a role on one GCS bucket.
type CloudRunBucketRole struct {
	Bucket string `json:"bucket" yaml:"bucket"`
	Role   string `json:"role" yaml:"role"`
}

// CloudRunSchedule is one Cloud Scheduler job calling the service over HTTP.
// The job authenticates with a Google OIDC token for the service's own
// account (Authorization header) and, when AppToken is set, sends the
// component app JWT as `X-SC-Authorization: Bearer <AppToken>`.
type CloudRunSchedule struct {
	Name            string            `json:"name" yaml:"name"`
	Cron            string            `json:"cron" yaml:"cron"`
	TimeZone        string            `json:"timeZone,omitempty" yaml:"timeZone,omitempty"`
	Path            string            `json:"path" yaml:"path"`
	Method          string            `json:"method,omitempty" yaml:"method,omitempty"`
	Body            string            `json:"body,omitempty" yaml:"body,omitempty"`
	Headers         map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	AppToken        string            `json:"appToken,omitempty" yaml:"appToken,omitempty"`
	AttemptDeadline *int              `json:"attemptDeadline,omitempty" yaml:"attemptDeadline,omitempty"`
	RetryCount      *int              `json:"retryCount,omitempty" yaml:"retryCount,omitempty"`
}

// AppTokenHeader carries the component app JWT on scheduler calls, because
// Cloud Scheduler puts its OIDC token in Authorization.
const AppTokenHeader = "X-SC-Authorization"

var (
	scheduleNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,28}[a-z0-9])?$`)
	cronFieldsRe   = regexp.MustCompile(`^[0-9*,/-]+(\s+[0-9*,/?LW-]+){2}(\s+[0-9A-Za-z*,/-]+){2}$`)
	validMethods   = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}
)

// IngressValue maps the knob to the Cloud Run v2 ingress enum.
func (e *CloudRunExtras) IngressValue() (string, error) {
	switch e.Ingress {
	case "", CloudRunIngressAll:
		return "INGRESS_TRAFFIC_ALL", nil
	case CloudRunIngressInternal:
		return "INGRESS_TRAFFIC_INTERNAL_ONLY", nil
	case CloudRunIngressInternalAndCloudLB:
		return "INGRESS_TRAFFIC_INTERNAL_LOAD_BALANCER", nil
	default:
		return "", errors.Errorf("cloudrun ingress %q: want %s, %s or %s", e.Ingress, CloudRunIngressAll, CloudRunIngressInternal, CloudRunIngressInternalAndCloudLB)
	}
}

// IsPublic reports whether allUsers gets run.invoker.
func (e *CloudRunExtras) IsPublic() bool {
	return e.Invoker == "" || e.Invoker == CloudRunInvokerPublic
}

// InvokerIAMDisabled reports whether the service skips the invoker IAM check.
func (e *CloudRunExtras) InvokerIAMDisabled() bool {
	return e.Invoker == CloudRunInvokerPublicIAMDisabled
}

// Validate refuses knob values Cloud Run or Cloud Scheduler would reject late,
// or that would silently change the security shape.
func (e *CloudRunExtras) Validate() error {
	if e == nil {
		return nil
	}
	if _, err := e.IngressValue(); err != nil {
		return err
	}
	switch e.Invoker {
	case "", CloudRunInvokerPublic, CloudRunInvokerAuthenticated, CloudRunInvokerPublicIAMDisabled:
	default:
		return errors.Errorf("cloudrun invoker %q: want %s, %s or %s", e.Invoker, CloudRunInvokerPublic, CloudRunInvokerAuthenticated, CloudRunInvokerPublicIAMDisabled)
	}
	if e.MaxInstances != nil && *e.MaxInstances < 1 {
		return errors.Errorf("cloudrun maxInstances %d: must be >= 1", *e.MaxInstances)
	}
	if e.MinInstances != nil && *e.MinInstances < 0 {
		return errors.Errorf("cloudrun minInstances %d: must be >= 0", *e.MinInstances)
	}
	if e.MinInstances != nil && e.MaxInstances != nil && *e.MinInstances > *e.MaxInstances {
		return errors.Errorf("cloudrun minInstances %d > maxInstances %d", *e.MinInstances, *e.MaxInstances)
	}
	if e.Concurrency != nil && (*e.Concurrency < 1 || *e.Concurrency > 1000) {
		return errors.Errorf("cloudrun concurrency %d: must be 1..1000", *e.Concurrency)
	}
	if e.Timeout != nil && (*e.Timeout < 1 || *e.Timeout > 3600) {
		return errors.Errorf("cloudrun timeout %d: must be 1..3600 seconds", *e.Timeout)
	}
	for _, m := range e.InvokerMembers {
		if !strings.Contains(m, ":") || strings.HasPrefix(m, "allUsers") || strings.HasPrefix(m, "allAuthenticatedUsers") {
			return errors.Errorf("cloudrun invokerMembers %q: want a typed member like serviceAccount:x@p.iam.gserviceaccount.com (use invoker: public for allUsers)", m)
		}
	}
	for _, r := range e.Roles {
		if err := validateRole(r); err != nil {
			return err
		}
	}
	for i, br := range e.BucketRoles {
		if strings.TrimSpace(br.Bucket) == "" {
			return errors.Errorf("cloudrun bucketRoles[%d]: bucket is required", i)
		}
		if err := validateRole(br.Role); err != nil {
			return errors.Wrapf(err, "cloudrun bucketRoles[%d]", i)
		}
	}
	if err := e.VpcAccess.Validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, s := range e.Schedules {
		if err := s.Validate(); err != nil {
			return errors.Wrapf(err, "cloudrun schedules[%d]", i)
		}
		if seen[s.Name] {
			return errors.Errorf("cloudrun schedules: duplicate name %q", s.Name)
		}
		seen[s.Name] = true
	}
	return nil
}

func validateRole(r string) error {
	if strings.HasPrefix(r, "roles/") || strings.HasPrefix(r, "projects/") || strings.HasPrefix(r, "organizations/") {
		if strings.Contains(r, " ") || strings.HasSuffix(r, "/") {
			return errors.Errorf("cloudrun role %q is malformed", r)
		}
		return nil
	}
	return errors.Errorf("cloudrun role %q: want roles/..., projects/.../roles/... or organizations/.../roles/...", r)
}

// Validate checks one schedule.
func (s *CloudRunSchedule) Validate() error {
	if !scheduleNameRe.MatchString(s.Name) {
		return errors.Errorf("schedule name %q: want 1..30 chars of [a-z0-9-], starting and ending alphanumeric", s.Name)
	}
	if !cronFieldsRe.MatchString(strings.TrimSpace(s.Cron)) {
		return errors.Errorf("schedule %q cron %q: want a 5-field unix-cron expression", s.Name, s.Cron)
	}
	if !strings.HasPrefix(s.Path, "/") {
		return errors.Errorf("schedule %q path %q: must start with /", s.Name, s.Path)
	}
	if s.Method != "" && !validMethods[strings.ToUpper(s.Method)] {
		return errors.Errorf("schedule %q method %q: want GET, POST, PUT, PATCH or DELETE", s.Name, s.Method)
	}
	for k := range s.Headers {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == strings.ToLower(AppTokenHeader) || strings.HasPrefix(lk, "x-google-") || strings.HasPrefix(lk, "x-appengine-") {
			return errors.Errorf("schedule %q header %q is reserved (OIDC uses Authorization, appToken sets %s)", s.Name, k, AppTokenHeader)
		}
	}
	if s.AttemptDeadline != nil && (*s.AttemptDeadline < 15 || *s.AttemptDeadline > 1800) {
		return errors.Errorf("schedule %q attemptDeadline %d: must be 15..1800 seconds", s.Name, *s.AttemptDeadline)
	}
	if s.RetryCount != nil && (*s.RetryCount < 0 || *s.RetryCount > 5) {
		return errors.Errorf("schedule %q retryCount %d: must be 0..5", s.Name, *s.RetryCount)
	}
	return nil
}

// ReadCloudRunTemplateConfig is the parse-time reader registered for
// `TemplateTypeGcpCloudrun`. Replaces the shared `ReadTemplateConfig`
// that the stub-era lift used; this one decodes the extra fields.
func ReadCloudRunTemplateConfig(config *api.Config) (api.Config, error) {
	return api.ConvertConfig(config, &CloudRunTemplate{})
}

// CloudRunInput is the typed Input SC core's PrepareCloudComposeForDeploy
// path (now the plugin's ConvertStackConfig handler) produces for a
// `type: cloudrun` client stack.
type CloudRunInput struct {
	CloudRunTemplate `json:"templateConfig" yaml:"templateConfig"`
	Deployment       k8s.DeploymentConfig `json:"deployment" yaml:"deployment"`
}

// Uses satisfies api.ResourceAware — SC core's deploy wrapper reads the
// list to resolve cross-stack dependencies before dispatching Provision.
func (i *CloudRunInput) Uses() []string {
	return i.Deployment.StackConfig.Uses
}

// OverriddenBaseZone satisfies api.DnsConfigAware — the parent stack's
// base DNS zone is overridable at the template level.
func (i *CloudRunInput) OverriddenBaseZone() string {
	return i.Deployment.StackConfig.BaseDnsZone
}

// DependsOnResources satisfies api.WithDependsOnResources so SC core's
// deploy wrapper can resolve cross-resource dependencies ahead of
// template Provision.
func (i *CloudRunInput) DependsOnResources() []api.StackConfigDependencyResource {
	return i.Deployment.StackConfig.Dependencies
}

// ToCloudRunConfig is the converter closure the pre-A2 world registered
// under cloudComposeConverterMapping. Post-A2 the plugin's
// ConvertStackConfig handler calls it directly after decoding the
// merged compose config from stackDir. Accepts either the new
// `*CloudRunTemplate` (preferred) or the legacy `*TemplateConfig`
// (stub-era) — the legacy path lands with empty `ArtifactRegistryResource`
// + `Region` and fails loud at Provision-time with a clear sentence.
func ToCloudRunConfig(tpl any, composeCfg compose.Config, stackCfg *api.StackConfigCompose) (any, error) {
	templateCfg, ok := tpl.(*CloudRunTemplate)
	if !ok {
		// Legacy stub-era shape: `*TemplateConfig` without the new fields.
		if legacy, legacyOK := tpl.(*TemplateConfig); legacyOK {
			templateCfg = &CloudRunTemplate{TemplateConfig: *legacy}
		} else {
			return nil, errors.Errorf("template config is not of type *gcp.CloudRunTemplate or *gcp.TemplateConfig")
		}
	}
	if templateCfg == nil {
		return nil, errors.Errorf("template config is nil")
	}

	res := &CloudRunInput{
		CloudRunTemplate: *templateCfg,
		Deployment: k8s.DeploymentConfig{
			StackConfig: stackCfg,
		},
	}
	containers, err := k8s.ConvertComposeToContainers(composeCfg, stackCfg)
	if err != nil {
		return nil, err
	}
	res.Deployment.Containers = containers

	iContainer, err := k8s.FindIngressContainer(composeCfg, containers)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to detect ingress container")
	}
	res.Deployment.IngressContainer = iContainer

	return res, nil
}
