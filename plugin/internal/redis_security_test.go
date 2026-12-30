// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"fmt"
	"sync"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/redis"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const (
	redisInstanceType = "gcp:redis/instance:Instance"
	stackRefType      = "pulumi:pulumi:StackReference"
)

// redisMocks plays Memorystore for the parent, serves the parent's outputs to a
// consumer, and answers the adopt lookup with live.
type redisMocks struct {
	mu            sync.Mutex
	resources     []pulumi.MockResourceArgs
	live          resource.PropertyMap
	parentOutputs resource.PropertyMap
}

func (m *redisMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources = append(m.resources, args)
	state := args.Inputs.Copy()
	switch args.TypeToken {
	case redisInstanceType:
		state["host"] = resource.NewStringProperty("10.0.0.3")
		state["port"] = resource.NewNumberProperty(6379)
		if v, ok := args.Inputs["authEnabled"]; ok && v.BoolValue() {
			state["authString"] = resource.NewStringProperty("generated-auth")
		}
		if v, ok := args.Inputs["transitEncryptionMode"]; ok && v.StringValue() == "SERVER_AUTHENTICATION" {
			state["port"] = resource.NewNumberProperty(6378)
			state["serverCaCerts"] = resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{"cert": resource.NewStringProperty("PEM-B\n")}),
				resource.NewObjectProperty(resource.PropertyMap{"cert": resource.NewStringProperty("PEM-A\n")}),
			})
		}
	case stackRefType:
		state["outputs"] = resource.NewObjectProperty(m.parentOutputs)
	}
	return args.Name + "-id", state, nil
}

func (m *redisMocks) Call(pulumi.MockCallArgs) (resource.PropertyMap, error) { return m.live, nil }

func (m *redisMocks) ofType(token string) []pulumi.MockResourceArgs {
	m.mu.Lock()
	defer m.mu.Unlock()
	return lo.Filter(m.resources, func(r pulumi.MockResourceArgs, _ int) bool { return r.TypeToken == token })
}

func redisInput(cfg *gcpApi.RedisConfig) api.ResourceInput {
	return api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: gcpApi.ResourceTypeRedis, Name: "cache", Config: api.Config{Config: cfg}},
		StackParams: &api.StackParams{StackName: "infra", Environment: "staging"},
	}
}

type redisExport struct {
	value  string
	secret bool
}

// warnLog records warnings only.
type warnLog struct {
	logger.Logger
	warnings []string
}

func (l *warnLog) Warn(_ context.Context, format string, a ...any) {
	l.warnings = append(l.warnings, fmt.Sprintf(format, a...))
}

func provisionRedis(t *testing.T, m *redisMocks, cfg *gcpApi.RedisConfig) (map[string]redisExport, error) {
	t.Helper()
	return provisionRedisWithLog(t, m, cfg, logger.New())
}

func provisionRedisWithLog(t *testing.T, m *redisMocks, cfg *gcpApi.RedisConfig, log logger.Logger) (map[string]redisExport, error) {
	t.Helper()
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	t.Cleanup(resetGlobalServicesAPIClient)

	exports := map[string]redisExport{}
	var err error
	withRunMocksContext(t, m, func(ctx *pulumi.Context) {
		provider, perr := gcp.NewProvider(ctx, "p", &gcp.ProviderArgs{})
		Expect(perr).ToNot(HaveOccurred())
		if _, err = Redis(ctx, api.Stack{Name: "infra"}, redisInput(cfg), pApi.ProvisionParams{Log: log, Provider: provider}); err != nil {
			return
		}
		harvested, herr := runtime.HarvestExports(context.Background(), ctx)
		Expect(herr).ToNot(HaveOccurred())
		for k, v := range harvested {
			exports[k] = redisExport{value: v.GetStringValue(), secret: v.GetSecret()}
		}
	})
	return exports, err
}

type redisConsumer struct {
	env, secretEnv map[string]string
	refs           []string
	tpl            string
}

func consumeRedis(t *testing.T, cfg *gcpApi.RedisConfig, exports map[string]redisExport) (redisConsumer, error) {
	t.Helper()
	m := &redisMocks{parentOutputs: resource.PropertyMap{}}
	for k, e := range exports {
		v := resource.NewStringProperty(e.value)
		if e.secret {
			v = resource.MakeSecret(v)
		}
		m.parentOutputs[resource.PropertyKey(k)] = v
	}
	out := redisConsumer{}
	var err error
	withRunMocksContext(t, m, func(ctx *pulumi.Context) {
		collector := pApi.NewComputeContextCollector(ctx.Context(), logger.New(), "app", "staging")
		_, err = RedisComputeProcessor(ctx, api.Stack{Name: "app"}, redisInput(cfg), collector, pApi.ProvisionParams{
			Log:         logger.New(),
			ParentStack: &pApi.ParentInfo{StackName: "infra", FullReference: "org/proj/infra--staging", UsesResource: true},
		})
		if err != nil {
			return
		}
		toMap := func(vars []pApi.ComputeEnvVariable) map[string]string {
			return lo.SliceToMap(vars, func(v pApi.ComputeEnvVariable) (string, string) { return v.Name, v.Value })
		}
		out.env, out.secretEnv = toMap(collector.EnvVariables()), toMap(collector.SecretEnvVariables())
		tpl := struct{ V string }{"${resource:cache.scheme}|${resource:cache.password}|${resource:cache.host}|${resource:cache.port}|${resource:cache.ca-cert}"}
		Expect(collector.ResolvePlaceholders(&tpl)).To(Succeed())
		out.tpl = tpl.V
	})
	for _, r := range m.ofType(stackRefType) {
		out.refs = append(out.refs, r.Name)
	}
	return out, err
}

// The expected values are what the code sent before authEnabled and
// transitEncryptionMode existed: any extra key here is a diff on a live stack.
func TestRedis_UnsetSecurityFieldsChangeNothing(t *testing.T) {
	RegisterTestingT(t)
	cfg := &gcpApi.RedisConfig{
		MemorySizeGb:      2,
		Region:            lo.ToPtr("europe-north1"),
		RedisConfig:       map[string]string{"maxmemory-policy": "allkeys-lru"},
		AuthorizedNetwork: lo.ToPtr("projects/p/global/networks/n"),
	}
	m := &redisMocks{}
	exports, err := provisionRedis(t, m, cfg)
	Expect(err).ToNot(HaveOccurred())

	instances := m.ofType(redisInstanceType)
	Expect(instances).To(HaveLen(1))
	Expect(instances[0].Name).To(Equal("cache--staging"))
	Expect(instances[0].Inputs.Mappable()).To(Equal(map[string]any{
		"memorySizeGb":      2.0,
		"region":            "europe-north1",
		"redisConfigs":      map[string]any{"maxmemory-policy": "allkeys-lru"},
		"authorizedNetwork": "projects/p/global/networks/n",
	}))
	Expect(exports).To(Equal(map[string]redisExport{
		"cache--staging-host": {value: "10.0.0.3"},
		"cache--staging-port": {value: "6379"},
	}))

	c, err := consumeRedis(t, cfg, exports)
	Expect(err).ToNot(HaveOccurred())
	Expect(c.env).To(Equal(map[string]string{"REDIS_HOST": "10.0.0.3", "REDIS_PORT": "6379"}))
	Expect(c.secretEnv).To(BeEmpty())
	Expect(c.refs).To(ConsistOf("cache--staging-cproc-host-ref", "cache--staging-cproc-port-ref"))
}

func TestRedis_SecurityReachesInstanceAndConsumer(t *testing.T) {
	const caBundle = "PEM-A\nPEM-B"
	for name, tc := range map[string]struct {
		auth       *bool
		mode       *string
		wantInputs map[string]any
		wantEnv    map[string]string
		wantSecret map[string]string
		wantTpl    string
	}{
		"auth": {
			auth:       lo.ToPtr(true),
			wantInputs: map[string]any{"authEnabled": true},
			wantEnv:    map[string]string{"REDIS_HOST": "10.0.0.3", "REDIS_PORT": "6379"},
			wantSecret: map[string]string{"REDIS_PASSWORD": "generated-auth"},
			wantTpl:    "${resource:cache.scheme}|generated-auth|10.0.0.3|6379|${resource:cache.ca-cert}",
		},
		"tls": {
			mode:       lo.ToPtr("SERVER_AUTHENTICATION"),
			wantInputs: map[string]any{"transitEncryptionMode": "SERVER_AUTHENTICATION"},
			wantEnv:    map[string]string{"REDIS_HOST": "10.0.0.3", "REDIS_PORT": "6378", "REDIS_SCHEME": "rediss", "REDIS_CA_CERT": caBundle},
			wantSecret: map[string]string{},
			wantTpl:    "rediss|${resource:cache.password}|10.0.0.3|6378|" + caBundle,
		},
		"auth and tls": {
			auth:       lo.ToPtr(true),
			mode:       lo.ToPtr("SERVER_AUTHENTICATION"),
			wantInputs: map[string]any{"authEnabled": true, "transitEncryptionMode": "SERVER_AUTHENTICATION"},
			wantEnv:    map[string]string{"REDIS_HOST": "10.0.0.3", "REDIS_PORT": "6378", "REDIS_SCHEME": "rediss", "REDIS_CA_CERT": caBundle},
			wantSecret: map[string]string{"REDIS_PASSWORD": "generated-auth"},
			wantTpl:    "rediss|generated-auth|10.0.0.3|6378|" + caBundle,
		},
		"explicitly off": {
			auth:       lo.ToPtr(false),
			mode:       lo.ToPtr("DISABLED"),
			wantInputs: map[string]any{"authEnabled": false, "transitEncryptionMode": "DISABLED"},
			wantEnv:    map[string]string{"REDIS_HOST": "10.0.0.3", "REDIS_PORT": "6379"},
			wantSecret: map[string]string{},
			wantTpl:    "${resource:cache.scheme}|${resource:cache.password}|10.0.0.3|6379|${resource:cache.ca-cert}",
		},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			cfg := &gcpApi.RedisConfig{MemorySizeGb: 1, AuthEnabled: tc.auth, TransitEncryptionMode: tc.mode}
			m := &redisMocks{}
			exports, err := provisionRedis(t, m, cfg)
			Expect(err).ToNot(HaveOccurred())
			inputs := m.ofType(redisInstanceType)[0].Inputs.Mappable()
			delete(inputs, "memorySizeGb")
			delete(inputs, "redisConfigs")
			Expect(inputs).To(Equal(tc.wantInputs))
			for k, e := range exports {
				Expect(e.secret).To(Equal(k == "cache--staging-auth-string"), k)
			}

			c, err := consumeRedis(t, cfg, exports)
			Expect(err).ToNot(HaveOccurred())
			Expect(c.env).To(Equal(tc.wantEnv))
			Expect(c.secretEnv).To(Equal(tc.wantSecret))
			Expect(c.tpl).To(Equal(tc.wantTpl))
		})
	}
}

// The parent config can be changed before the parent is provisioned. A consumer
// deployed in between must fail, not start without the password or the CA.
func TestRedisComputeProcessor_ParentNotProvisionedYet(t *testing.T) {
	RegisterTestingT(t)
	old := map[string]redisExport{"cache--staging-host": {value: "10.0.0.3"}, "cache--staging-port": {value: "6379"}}

	_, err := consumeRedis(t, &gcpApi.RedisConfig{AuthEnabled: lo.ToPtr(true)}, old)
	Expect(err).To(MatchError(ContainSubstring("exports no auth string")))
	_, err = consumeRedis(t, &gcpApi.RedisConfig{TransitEncryptionMode: lo.ToPtr("SERVER_AUTHENTICATION")}, old)
	Expect(err).To(MatchError(ContainSubstring("exports no CA certificate")))
}

func TestRedis_InvalidModeStopsBeforeAnyResource(t *testing.T) {
	RegisterTestingT(t)
	for _, adopt := range []bool{false, true} {
		m := &redisMocks{}
		_, err := provisionRedis(t, m, &gcpApi.RedisConfig{Adopt: adopt, InstanceId: "live", TransitEncryptionMode: lo.ToPtr("TLS")})
		Expect(err).To(MatchError(ContainSubstring("transitEncryptionMode must be")))
		Expect(m.ofType(redisInstanceType)).To(BeEmpty())
	}
	_, err := consumeRedis(t, &gcpApi.RedisConfig{TransitEncryptionMode: lo.ToPtr("TLS")}, nil)
	Expect(err).To(MatchError(ContainSubstring("transitEncryptionMode must be")))
}

func TestAdoptRedis_Security(t *testing.T) {
	for name, tc := range map[string]struct {
		auth        *bool
		mode        *string
		liveAuth    bool
		liveMode    string
		wantErr     string
		wantInputs  map[string]any
		wantExports []string
		wantWarns   []string
	}{
		"unset, plain instance":        {liveMode: "DISABLED"},
		"unset, instance has auth":     {liveAuth: true, liveMode: "DISABLED", wantInputs: map[string]any{"authEnabled": true}, wantWarns: []string{"no password"}},
		"unset, instance has tls":      {liveMode: "SERVER_AUTHENTICATION", wantInputs: map[string]any{"transitEncryptionMode": "SERVER_AUTHENTICATION"}, wantWarns: []string{"no CA certificate"}},
		"unset, instance has both":     {liveAuth: true, liveMode: "SERVER_AUTHENTICATION", wantInputs: map[string]any{"authEnabled": true, "transitEncryptionMode": "SERVER_AUTHENTICATION"}, wantWarns: []string{"no password", "no CA certificate"}},
		"off matches an empty mode":    {auth: lo.ToPtr(false), mode: lo.ToPtr("DISABLED"), wantInputs: map[string]any{"authEnabled": false, "transitEncryptionMode": "DISABLED"}},
		"both match":                   {auth: lo.ToPtr(true), mode: lo.ToPtr("SERVER_AUTHENTICATION"), liveAuth: true, liveMode: "SERVER_AUTHENTICATION", wantInputs: map[string]any{"authEnabled": true, "transitEncryptionMode": "SERVER_AUTHENTICATION"}, wantExports: []string{"cache--staging-auth-string", "cache--staging-ca-cert"}},
		"auth on, instance off":        {auth: lo.ToPtr(true), liveMode: "DISABLED", wantErr: "authEnabled is true"},
		"auth off, instance on":        {auth: lo.ToPtr(false), liveAuth: true, wantErr: "authEnabled is false"},
		"tls on, instance off":         {mode: lo.ToPtr("SERVER_AUTHENTICATION"), liveMode: "DISABLED", wantErr: "cannot change on an existing instance"},
		"tls disabled, instance on":    {mode: lo.ToPtr("DISABLED"), liveMode: "SERVER_AUTHENTICATION", wantErr: "cannot change on an existing instance"},
		"tls on, live mode is missing": {mode: lo.ToPtr("SERVER_AUTHENTICATION"), wantErr: "has DISABLED"},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := &redisMocks{live: resource.PropertyMap{
				"memorySizeGb":          resource.NewNumberProperty(4),
				"redisVersion":          resource.NewStringProperty("REDIS_7_0"),
				"authEnabled":           resource.NewBoolProperty(tc.liveAuth),
				"transitEncryptionMode": resource.NewStringProperty(tc.liveMode),
			}}
			cfg := &gcpApi.RedisConfig{
				Credentials: gcpApi.Credentials{ServiceAccountConfig: gcpApi.ServiceAccountConfig{ProjectId: "p"}},
				Adopt:       true, InstanceId: "live", Region: lo.ToPtr("europe-north1"),
				AuthEnabled: tc.auth, TransitEncryptionMode: tc.mode,
			}
			log := &warnLog{Logger: logger.New()}
			exports, err := provisionRedisWithLog(t, m, cfg, log)
			if tc.wantErr != "" {
				Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				Expect(m.ofType(redisInstanceType)).To(BeEmpty(), "the live instance must not be touched")
				return
			}
			Expect(err).ToNot(HaveOccurred())
			want := map[string]any{"name": "live", "memorySizeGb": 4.0, "redisVersion": "REDIS_7_0", "region": "europe-north1"}
			instance := m.ofType(redisInstanceType)[0]
			Expect(instance.Inputs.Mappable()).To(Equal(lo.Assign(want, tc.wantInputs)))
			Expect(instance.RegisterRPC.GetImportId()).To(Equal("projects/p/locations/europe-north1/instances/live"))
			Expect(instance.RegisterRPC.GetProtect()).To(BeTrue())
			Expect(instance.RegisterRPC.GetIgnoreChanges()).To(ContainElements("authorizedNetwork", "redisConfigs", "tier"))
			Expect(instance.RegisterRPC.GetIgnoreChanges()).ToNot(ContainElements("authEnabled"))
			Expect(instance.RegisterRPC.GetIgnoreChanges()).ToNot(ContainElements("transitEncryptionMode"))
			Expect(log.warnings).To(HaveLen(len(tc.wantWarns)))
			for i, w := range tc.wantWarns {
				Expect(log.warnings[i]).To(ContainSubstring(w))
			}
			Expect(lo.Keys(exports)).To(ConsistOf(append([]string{"cache--staging-host", "cache--staging-port"}, tc.wantExports...)))
		})
	}
}

func TestRedisCaBundle_OrderAndBlanks(t *testing.T) {
	RegisterTestingT(t)
	a, b := redis.InstanceServerCaCert{Cert: lo.ToPtr("A\n")}, redis.InstanceServerCaCert{Cert: lo.ToPtr("B")}
	Expect(redisCaBundle([]redis.InstanceServerCaCert{b, {}, a})).To(Equal("A\nB"))
	Expect(redisCaBundle([]redis.InstanceServerCaCert{a, b})).To(Equal("A\nB"))
	Expect(redisCaBundle(nil)).To(BeEmpty())
}
