// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"fmt"
	"slices"
	"strings"

	"github.com/pkg/errors"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/redis"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/util"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func Redis(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if input.Descriptor.Type != gcpApi.ResourceTypeRedis {
		return nil, errors.Errorf("unsupported redis type %q", input.Descriptor.Type)
	}

	redisCfg, ok := input.Descriptor.Config.Config.(*gcpApi.RedisConfig)
	if !ok {
		return nil, errors.Errorf("failed to convert redis config for %q", input.Descriptor.Type)
	}
	if err := redisCfg.Validate(); err != nil {
		return nil, errors.Wrapf(err, "invalid redis config for %q", input.Descriptor.Name)
	}

	// Handle resource adoption - exit early if adopting
	if redisCfg.Adopt {
		return AdoptRedis(ctx, stack, input, params)
	}

	redisServiceName := fmt.Sprintf("projects/%s/services/redis.googleapis.com", redisCfg.ProjectId)
	if err := enableServicesAPI(ctx.Context(), input.Descriptor.Config.Config, redisServiceName); err != nil {
		return nil, errors.Wrapf(err, "failed to enable %s", redisServiceName)
	}

	redisName := toRedisName(input, input.Descriptor.Name)

	// Configure Redis instance arguments
	redisArgs := &redis.InstanceArgs{
		MemorySizeGb: sdk.Int(redisCfg.MemorySizeGb),
		RedisConfigs: sdk.ToStringMap(redisCfg.RedisConfig),
		Region:       sdk.StringPtrFromPtr(lo.If(redisCfg.Region != nil, redisCfg.Region).Else(nil)),
	}

	applyRedisSecurity(redisArgs, redisCfg)

	// Set VPC network if specified (for custom VPC connectivity)
	if redisCfg.AuthorizedNetwork != nil && *redisCfg.AuthorizedNetwork != "" {
		redisArgs.AuthorizedNetwork = sdk.String(*redisCfg.AuthorizedNetwork)
		params.Log.Info(ctx.Context(), "🔗 Configuring Redis %q to use VPC network: %s", redisName, *redisCfg.AuthorizedNetwork)
	} else {
		params.Log.Info(ctx.Context(), "📡 Redis %q will use default VPC network", redisName)
	}

	redisInstance, err := redis.NewInstance(ctx, redisName, redisArgs, sdk.Provider(params.Provider))
	if err != nil {
		return nil, errors.Wrapf(err, "failed to provision redis instance %q", redisName)
	}

	ctx.Export(toRedisPortExport(redisName), sdk.Sprintf("%d", redisInstance.Port))
	ctx.Export(toRedisHostExport(redisName), redisInstance.Host)
	exportRedisSecurity(ctx, redisName, redisCfg, redisInstance)

	return &api.ResourceOutput{Ref: redisInstance}, nil
}

func RedisComputeProcessor(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, collector pApi.ComputeContextCollector, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
	if params.ParentStack == nil {
		return nil, errors.Errorf("parent stack must not be nil for compute processor for %q", stack.Name)
	}

	redisCfg, ok := input.Descriptor.Config.Config.(*gcpApi.RedisConfig)
	if !ok {
		return nil, errors.Errorf("failed to convert redis config for %q", input.Descriptor.Type)
	}
	if err := redisCfg.Validate(); err != nil {
		return nil, errors.Wrapf(err, "invalid redis config for %q", input.Descriptor.Name)
	}

	redisName := toRedisName(input, input.Descriptor.Name)
	fullParentReference := params.ParentStack.FullReference
	redisHostExport := toRedisHostExport(redisName)
	suffix := lo.If(params.ParentStack.DependsOnResource != nil, "--"+lo.FromPtr(params.ParentStack.DependsOnResource).Name).Else("")
	params.Log.Info(ctx.Context(), "Getting redis host for stack %q from parent stack %q (suffix %q)", stack.Name, fullParentReference, suffix)
	redisHost, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-host", redisName, suffix), fullParentReference, redisHostExport, false)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get redis host from parent stack for %q", redisName)
	}
	if redisHost == "" {
		return nil, errors.Errorf("failed to get redis host from parent stack for %q: empty", redisName)
	}
	redisPortExport := toRedisPortExport(redisName)
	params.Log.Info(ctx.Context(), "Getting redis port from %q for %q from parent stack %q", redisPortExport, stack.Name, fullParentReference)
	redisPort, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-port", redisName, suffix), fullParentReference, redisPortExport, false)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to get redis port from parent stack for %q", redisName)
	}
	if redisPort == "" {
		redisPort = "6379"
		params.Log.Warn(ctx.Context(), "redis's port %q wasn't found in the outputs, fallback to default port 6379", redisName)
	}

	if !params.ParentStack.UsesResource {
		params.Log.Warn(ctx.Context(), "redis %q only supports `uses`, but it wasn't explicitly declared as being used", redisName)
		return nil, errors.Errorf("redis %q only supports `uses`, but it wasn't explicitly declared as being used", redisName)
	}

	params.Log.Info(ctx.Context(), "Adding REDIS_HOST env variable for stack %q from %q", stack.Name, fullParentReference)
	collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("REDIS_HOST"), redisHost,
		input.Descriptor.Type, input.Descriptor.Name, params.ParentStack.StackName)
	params.Log.Info(ctx.Context(), "Adding REDIS_PORT env variable for stack %q from %q", stack.Name, fullParentReference)
	collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("REDIS_PORT"), redisPort,
		input.Descriptor.Type, input.Descriptor.Name, params.ParentStack.StackName)

	tplExt := map[string]string{
		"host": redisHost,
		"port": redisPort,
	}

	if redisCfg.UsesAuth() {
		password, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-auth", redisName, suffix), fullParentReference, toRedisAuthExport(redisName), true)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get redis auth string from parent stack for %q", redisName)
		}
		if password == "" {
			return nil, errors.Errorf("redis %q has authEnabled, but parent stack %q exports no auth string: provision the parent stack first", redisName, fullParentReference)
		}
		collector.AddSecretEnvVariableIfNotExist(util.ToEnvVariableName("REDIS_PASSWORD"), password,
			input.Descriptor.Type, input.Descriptor.Name, params.ParentStack.StackName)
		tplExt["password"] = password
	}

	if redisCfg.UsesTLS() {
		caCert, err := pApi.GetValueFromStack[string](ctx, fmt.Sprintf("%s%s-cproc-ca-cert", redisName, suffix), fullParentReference, toRedisCaCertExport(redisName), false)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get redis CA certificate from parent stack for %q", redisName)
		}
		if caCert == "" {
			return nil, errors.Errorf("redis %q has transitEncryptionMode %s, but parent stack %q exports no CA certificate: provision the parent stack first",
				redisName, gcpApi.RedisTransitEncryptionServerAuthentication, fullParentReference)
		}
		collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("REDIS_SCHEME"), redisTLSScheme,
			input.Descriptor.Type, input.Descriptor.Name, params.ParentStack.StackName)
		collector.AddEnvVariableIfNotExist(util.ToEnvVariableName("REDIS_CA_CERT"), caCert,
			input.Descriptor.Type, input.Descriptor.Name, params.ParentStack.StackName)
		tplExt["scheme"] = redisTLSScheme
		tplExt["ca-cert"] = caCert
	}

	collector.AddResourceTplExtension(input.Descriptor.Name, tplExt)

	return &api.ResourceOutput{
		Ref: nil,
	}, nil
}

const redisTLSScheme = "rediss"

// applyRedisSecurity leaves args untouched for unset fields, so instances
// deployed before these fields existed plan no diff.
func applyRedisSecurity(args *redis.InstanceArgs, cfg *gcpApi.RedisConfig) {
	if cfg.AuthEnabled != nil {
		args.AuthEnabled = sdk.BoolPtr(*cfg.AuthEnabled)
	}
	if cfg.TransitEncryptionMode != nil {
		args.TransitEncryptionMode = sdk.StringPtr(*cfg.TransitEncryptionMode)
	}
}

func exportRedisSecurity(ctx *sdk.Context, redisName string, cfg *gcpApi.RedisConfig, instance *redis.Instance) {
	if cfg.UsesAuth() {
		ctx.Export(toRedisAuthExport(redisName), sdk.ToSecret(instance.AuthString))
	}
	if cfg.UsesTLS() {
		ctx.Export(toRedisCaCertExport(redisName), instance.ServerCaCerts.ApplyT(redisCaBundle).(sdk.StringOutput))
	}
}

// redisCaBundle joins every CA: during a CA rotation the instance lists both the
// old and the new one, and clients must trust both. Sorted so that a reordered
// API response does not change the consumers' env.
func redisCaBundle(certs []redis.InstanceServerCaCert) string {
	pems := lo.FilterMap(certs, func(c redis.InstanceServerCaCert, _ int) (string, bool) {
		pem := strings.TrimSpace(lo.FromPtr(c.Cert))
		return pem, pem != ""
	})
	slices.Sort(pems)
	return strings.Join(pems, "\n")
}

func toRedisAuthExport(resName string) string {
	return fmt.Sprintf("%s-auth-string", resName)
}

func toRedisCaCertExport(resName string) string {
	return fmt.Sprintf("%s-ca-cert", resName)
}

func toRedisPortExport(resName string) string {
	return fmt.Sprintf("%s-port", resName)
}

func toRedisHostExport(resName string) string {
	return fmt.Sprintf("%s-host", resName)
}

func toRedisName(input api.ResourceInput, resName string) string {
	return input.ToResName(resName)
}
