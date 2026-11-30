// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pkg/errors"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/cloudrunv2"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

// componentCloudRunKey is the template-specific block a Component's merged
// config carries for this template. See CONTRACT.md of sc-components-gcp.
const componentCloudRunKey = "cloudrun"

// cloudrunComponentSpec is the ComponentRaw overlay resolved into what the
// Cloud Run service needs.
type cloudrunComponentSpec struct {
	Image   string
	Env     map[string]string
	Secrets map[string]string
	Extras  gcpApi.CloudRunExtras
	// DroppedSecrets are keys whose value was empty or whitespace-only.
	DroppedSecrets []string
}

// parseCloudrunComponentRaw applies the Component overlay rules: top-level
// env/secrets/signingKey/storage/metadata/maxMemory/timeout, then the
// `cloudrun` block over them. AWS-only keys (cloudExtras and friends) are
// ignored on purpose.
func parseCloudrunComponentRaw(raw map[string]any) (*cloudrunComponentSpec, error) {
	if raw == nil {
		return nil, errors.New("component dispatch without ComponentRaw")
	}
	spec := &cloudrunComponentSpec{Env: map[string]string{}, Secrets: map[string]string{}}

	img, err := componentImage(raw["image"])
	if err != nil {
		return nil, err
	}
	spec.Image = img

	if v, ok := raw["env"]; ok && v != nil {
		m, err := stringMap(v, "env")
		if err != nil {
			return nil, err
		}
		for k, val := range m {
			spec.Env[k] = val
		}
	}
	if v, ok := raw["secrets"]; ok && v != nil {
		m, err := stringMap(v, "secrets")
		if err != nil {
			return nil, err
		}
		for k, val := range m {
			spec.Secrets[k] = val
		}
	}
	signingKey, hasSigningKey := "", false
	if v, ok := raw["signingKey"]; ok && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, errors.Errorf("signingKey: want string, got %T", v)
		}
		signingKey, hasSigningKey = s, true
	}

	block := map[string]any{}
	if v, ok := raw[componentCloudRunKey]; ok && v != nil {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.Errorf("%s: want map, got %T", componentCloudRunKey, v)
		}
		for k, val := range m {
			block[k] = val
		}
	}
	var blockEnv, blockSecrets map[string]string
	var blockStorage map[string]any
	if v, ok := block["env"]; ok {
		delete(block, "env")
		if v != nil {
			if blockEnv, err = stringMap(v, componentCloudRunKey+".env"); err != nil {
				return nil, err
			}
		}
	}
	if v, ok := block["secrets"]; ok {
		delete(block, "secrets")
		if v != nil {
			if blockSecrets, err = stringMap(v, componentCloudRunKey+".secrets"); err != nil {
				return nil, err
			}
		}
	}
	if v, ok := block["storage"]; ok {
		delete(block, "storage")
		if v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.Errorf("%s.storage: want map, got %T", componentCloudRunKey, v)
			}
			blockStorage = m
		}
	}
	if err := decodeStrict(block, &spec.Extras); err != nil {
		return nil, errors.Wrap(err, componentCloudRunKey)
	}

	storage := map[string]any{}
	if m, ok := raw["storage"].(map[string]any); ok {
		for k, v := range m {
			storage[k] = v
		}
	}
	for k, v := range blockStorage {
		storage[k] = v
	}
	fillBlockEnv(spec.Env, "storage", storage)
	if m, ok := raw["metadata"].(map[string]any); ok {
		fillBlockEnv(spec.Env, "metadata", m)
	}

	for k, v := range blockEnv {
		if v == "" {
			delete(spec.Env, k)
			continue
		}
		spec.Env[k] = v
	}
	// cloudrun.secrets wins over top-level secrets and "" removes a key,
	// as cloudrun.env does. signingKey only fills SERVICE_JWT_SECRET when
	// neither secrets map sets it.
	_, jwtInTop := spec.Secrets["SERVICE_JWT_SECRET"]
	_, jwtInBlock := blockSecrets["SERVICE_JWT_SECRET"]
	for k, v := range blockSecrets {
		if v == "" {
			delete(spec.Secrets, k)
			continue
		}
		spec.Secrets[k] = v
	}
	if hasSigningKey && !jwtInTop && !jwtInBlock {
		spec.Secrets["SERVICE_JWT_SECRET"] = signingKey
	}
	spec.DroppedSecrets = dropEmptySecrets(spec.Secrets)

	if spec.Extras.Memory == "" {
		if v, ok := raw["maxMemory"]; ok && v != nil {
			n, err := intValue(v, "maxMemory")
			if err != nil {
				return nil, err
			}
			spec.Extras.Memory = fmt.Sprintf("%dMi", n)
		}
	}
	if spec.Extras.Timeout == nil {
		if v, ok := raw["timeout"]; ok && v != nil {
			n, err := intValue(v, "timeout")
			if err != nil {
				return nil, err
			}
			spec.Extras.Timeout = lo.ToPtr(n)
		}
	}
	applyComponentDefaults(&spec.Extras)
	if err := spec.Extras.Validate(); err != nil {
		return nil, err
	}
	return spec, nil
}

func applyComponentDefaults(e *gcpApi.CloudRunExtras) {
	if e.MaxInstances == nil {
		e.MaxInstances = lo.ToPtr(gcpApi.CloudRunComponentDefaultMaxInstances)
	}
	if e.MinInstances == nil {
		e.MinInstances = lo.ToPtr(0)
	}
	if e.Concurrency == nil {
		e.Concurrency = lo.ToPtr(gcpApi.CloudRunDefaultConcurrency)
	}
	if e.CPU == "" {
		e.CPU = gcpApi.CloudRunDefaultCPU
	}
	if e.Memory == "" {
		e.Memory = gcpApi.CloudRunDefaultMemory
	}
	if e.CPUIdle == nil {
		e.CPUIdle = lo.ToPtr(true)
	}
	if e.Timeout == nil {
		e.Timeout = lo.ToPtr(gcpApi.CloudRunDefaultTimeoutSeconds)
	}
}

func componentImage(v any) (string, error) {
	switch img := v.(type) {
	case nil:
		return "", errors.New("image: a Component on cloudrun needs a pre-built image reference")
	case string:
		if strings.TrimSpace(img) == "" {
			return "", errors.New("image: empty")
		}
		return img, nil
	case map[string]any:
		if s, _ := img["dockerfile"].(string); s != "" {
			return "", errors.New("image: building from a dockerfile is not supported on cloudrun Components; publish the image and set image to its reference")
		}
		if s, _ := img["context"].(string); s != "" {
			return "", errors.New("image: building from a context is not supported on cloudrun Components; publish the image and set image to its reference")
		}
		if s, _ := img["name"].(string); strings.TrimSpace(s) != "" {
			return s, nil
		}
		return "", errors.New("image: map form needs a name")
	default:
		return "", errors.Errorf("image: want string or map, got %T", v)
	}
}

func stringMap(v any, field string) (map[string]string, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.Errorf("%s: want map, got %T", field, v)
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		s, ok := val.(string)
		if !ok {
			return nil, errors.Errorf("%s[%q]: want string, got %T", field, k, val)
		}
		out[k] = s
	}
	return out, nil
}

func intValue(v any, field string) (int, error) {
	switch x := v.(type) {
	case int:
		return x, nil
	case int64:
		return int(x), nil
	case float64:
		if x != float64(int64(x)) {
			return 0, errors.Errorf("%s: want integer, got %v", field, x)
		}
		return int(x), nil
	default:
		return 0, errors.Errorf("%s: want int, got %T", field, v)
	}
}

func decodeStrict(in map[string]any, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

// fillBlockEnv translates a config block into <BLOCK>_<FIELD> env entries,
// filling only keys the explicit env did not set. Same convention as
// sc-plugin-aws (camelCase fields split on upper-case boundaries).
func fillBlockEnv(env map[string]string, block string, fields map[string]any) {
	for k, v := range fields {
		key := strings.ToUpper(block) + "_" + upperSnake(k)
		if _, present := env[key]; present {
			continue
		}
		if s, ok := scalarString(v); ok {
			env[key] = s
		}
	}
}

func upperSnake(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' && i > 0 {
			b.WriteByte('_')
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}

func scalarString(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		return fmt.Sprintf("%t", x), true
	case int:
		return fmt.Sprintf("%d", x), true
	case int64:
		return fmt.Sprintf("%d", x), true
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x)), true
		}
		return fmt.Sprintf("%g", x), true
	default:
		return "", false
	}
}

// componentServiceName scopes a Component's Cloud Run service per stack,
// component and environment so several Components on one parent stack, or
// the same Component in two environments of one project, never collide.
func componentServiceName(input api.ResourceInput) string {
	stack, env := "", ""
	if input.StackParams != nil {
		stack, env = input.StackParams.StackName, input.StackParams.Environment
	}
	name := ""
	if input.Descriptor != nil {
		name = input.Descriptor.Name
	}
	return cloudRunServiceName(stack, name, env)
}

// CloudrunComponent provisions an SC Component dispatched into the cloudrun
// template: one Cloud Run service from a pre-built image, configured entirely
// from input.ComponentRaw. DNS is wired by SC core from _endpoint_url.
func CloudrunComponent(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if input.Descriptor == nil || input.Descriptor.Type != gcpApi.TemplateTypeGcpCloudrun {
		return nil, errors.Errorf("unsupported template type for cloudrun component dispatch")
	}
	tpl, ok := input.Descriptor.Config.Config.(*gcpApi.CloudRunTemplate)
	if !ok {
		return nil, errors.Errorf("cloudrun component dispatch: template config is %T, want *CloudRunTemplate", input.Descriptor.Config.Config)
	}
	if tpl.Region == "" {
		return nil, errors.New("cloudrun template `region` is required (Cloud Run is a regional resource)")
	}
	if tpl.ProjectId == "" {
		return nil, errors.New("cloudrun template `projectId` is required")
	}
	spec, err := parseCloudrunComponentRaw(input.ComponentRaw)
	if err != nil {
		return nil, errors.Wrapf(err, "cloudrun component %q", input.Descriptor.Name)
	}
	runSpec := buildComponentRunSpec(input, tpl, spec)

	for _, apiName := range runSpec.requiredAPIs() {
		full := fmt.Sprintf("projects/%s/services/%s", tpl.ProjectId, apiName)
		if err := enableServicesAPI(ctx.Context(), &tpl.Credentials, full); err != nil {
			return nil, errors.Wrapf(err, "failed to enable %s", full)
		}
	}
	provider := params.Provider
	if provider == nil {
		provider, err = buildCloudrunProvider(ctx, runSpec.Name, tpl)
		if err != nil {
			return nil, errors.Wrapf(err, "build gcp provider for cloudrun component %q", runSpec.Name)
		}
	}
	if params.Log != nil && len(spec.DroppedSecrets) > 0 {
		params.Log.Warn(ctx.Context(), "cloudrun component %q: skipping empty secret(s) %v: Secret Manager rejects an empty payload", input.Descriptor.Name, spec.DroppedSecrets)
	}
	if host := runSpec.sharedVPCHost(); host != "" && params.Log != nil {
		params.Log.Warn(ctx.Context(), sharedVPCHint, runSpec.Name, host, runSpec.ProjectID)
	}
	if params.Log != nil {
		params.Log.Info(ctx.Context(), "cloudrun component %q: service %q, %d secret(s), %d schedule(s), maxInstances=%d",
			input.Descriptor.Name, runSpec.Name, len(runSpec.Secrets), len(runSpec.Extras.Schedules), lo.FromPtr(runSpec.Extras.MaxInstances))
	}
	res, err := provisionRunService(ctx, runSpec, provider)
	if err != nil {
		return nil, err
	}
	return &api.ResourceOutput{Ref: res.Service}, nil
}

func buildComponentRunSpec(input api.ResourceInput, tpl *gcpApi.CloudRunTemplate, spec *cloudrunComponentSpec) runServiceSpec {
	name := componentServiceName(input)
	env := map[string]string{}
	for k, v := range spec.Env {
		env[k] = v
	}
	env["GOOGLE_CLOUD_PROJECT"] = tpl.ProjectId
	env["GOOGLE_CLOUD_REGION"] = tpl.Region
	env["SC_COMPUTE"] = gcpApi.TemplateTypeGcpCloudrun

	stackName, environment := "", ""
	if input.StackParams != nil {
		stackName, environment = input.StackParams.StackName, input.StackParams.Environment
	}
	return runServiceSpec{
		Name:        name,
		ProjectID:   tpl.ProjectId,
		Region:      tpl.Region,
		Description: fmt.Sprintf("SC Component %s on %s/%s (deployed by simple-container)", input.Descriptor.Name, stackName, environment),
		Labels: map[string]string{
			"simple_container_com_env":       environment,
			"simple_container_com_stack":     stackName,
			"simple_container_com_component": input.Descriptor.Name,
		},
		Containers: []runContainer{{
			Args: &cloudrunv2.ServiceTemplateContainerArgs{
				Name:  sdk.String("app"),
				Image: sdk.String(spec.Image),
			},
			Env: env,
		}},
		Secrets:         spec.Secrets,
		Extras:          spec.Extras,
		PublishEndpoint: true,
		SchedulerRegion: lo.CoalesceOrEmpty(spec.Extras.SchedulerRegion, tpl.SchedulerRegion),
		VpcAccess:       effectiveVpcAccess(spec.Extras, tpl.VpcAccess),
	}
}
