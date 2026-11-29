// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"sync"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestComposeCloudRunExtras_TypoFails(t *testing.T) {
	RegisterTestingT(t)
	var ce any = map[string]any{"maxInstance": 2}
	_, err := composeCloudRunExtras(&api.StackConfigCompose{CloudExtras: &ce})
	Expect(err).To(MatchError(ContainSubstring("maxInstance")), "a typo in compose cloudExtras must fail, as on the Component path")
}

func secretsRaw(top, block map[string]any) map[string]any {
	raw := map[string]any{"image": "img:1", "signingKey": "from-signing-key"}
	if top != nil {
		raw["secrets"] = top
	}
	if block != nil {
		raw["cloudrun"] = map[string]any{"secrets": block}
	}
	return raw
}

func TestParseCloudrunComponentRaw_BlockSecretsPrecedence(t *testing.T) {
	RegisterTestingT(t)

	spec, err := parseCloudrunComponentRaw(secretsRaw(map[string]any{"A": "top", "B": "top"}, map[string]any{"A": "block", "B": ""}))
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(HaveKeyWithValue("A", "block"), "cloudrun.secrets wins over top-level secrets")
	Expect(spec.Secrets).ToNot(HaveKey("B"), "an empty cloudrun.secrets value removes the key")

	spec, err = parseCloudrunComponentRaw(secretsRaw(nil, map[string]any{"SERVICE_JWT_SECRET": "block-jwt"}))
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(HaveKeyWithValue("SERVICE_JWT_SECRET", "block-jwt"), "signingKey is only a fallback")

	spec, err = parseCloudrunComponentRaw(secretsRaw(nil, map[string]any{"SERVICE_JWT_SECRET": ""}))
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).ToNot(HaveKey("SERVICE_JWT_SECRET"), "cloudrun.secrets removing the key beats the signingKey fallback")

	spec, err = parseCloudrunComponentRaw(secretsRaw(nil, nil))
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(HaveKeyWithValue("SERVICE_JWT_SECRET", "from-signing-key"))
}

func TestParseCloudrunComponentRaw_EmptySecretsDroppedAndNamed(t *testing.T) {
	RegisterTestingT(t)
	spec, err := parseCloudrunComponentRaw(secretsRaw(map[string]any{"BLANK": "  ", "OK": "v"}, nil))
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).ToNot(HaveKey("BLANK"))
	Expect(spec.DroppedSecrets).To(Equal([]string{"BLANK"}))
}

func composeRunInput(env, secrets map[string]string) *gcpApi.CloudRunInput {
	port := 8080
	web := k8s.CloudRunContainer{Name: "web", Env: env, MainPort: &port}
	return &gcpApi.CloudRunInput{
		CloudRunTemplate: gcpApi.CloudRunTemplate{
			TemplateConfig:           gcpApi.TemplateConfig{Credentials: gcpApi.Credentials{ServiceAccountConfig: gcpApi.ServiceAccountConfig{ProjectId: "proj-1"}}},
			Region:                   "europe-west1",
			ArtifactRegistryResource: "registry",
		},
		Deployment: k8s.DeploymentConfig{
			StackConfig:      &api.StackConfigCompose{Secrets: secrets},
			Containers:       []k8s.CloudRunContainer{web},
			IngressContainer: &web,
		},
	}
}

func TestComposeRunSpec_DropsEmptySecrets(t *testing.T) {
	RegisterTestingT(t)
	spec, dropped, err := composeRunSpec(composeRunInput(nil, map[string]string{"EMPTY": " ", "TOKEN": "x"}), "svc", "stack", "staging", nil, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(Equal(map[string]string{"TOKEN": "x"}), "Secret Manager rejects an empty payload")
	Expect(dropped).To(Equal([]string{"EMPTY"}))
}

// A reserved env var must fail before the provider, the API enable, the
// registry read and the image build.
func TestCloudrun_ValidatesBeforeBuildAndPush(t *testing.T) {
	RegisterTestingT(t)
	apis := newMockServicesAPIClient()
	setGlobalServicesAPIClient(apis)
	t.Cleanup(resetGlobalServicesAPIClient)
	mocks := &runMocks{}

	in := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: gcpApi.TemplateTypeGcpCloudrun, Name: "app", Config: api.Config{Config: composeRunInput(map[string]string{"PORT": "1"}, nil)}},
		StackParams: &api.StackParams{StackName: "app", Environment: "staging"},
	}
	var err error
	withRunMocksContext(t, mocks, func(ctx *pulumi.Context) {
		_, err = Cloudrun(ctx, api.Stack{Name: "app"}, in, pApi.ProvisionParams{ParentStack: &pApi.ParentInfo{FullReference: "org/proj/parent"}})
	})
	Expect(err).To(MatchError(ContainSubstring("reserved by Cloud Run")))
	Expect(apis.enabledServices).To(BeEmpty(), "nothing is enabled or built for an invalid spec")
	Expect(mocks.byType("pulumi:pulumi:StackReference")).To(BeEmpty())
}

func withRunMocksContext(t *testing.T, mocks pulumi.MockResourceMonitor, fn func(*pulumi.Context)) {
	t.Helper()
	pctx, err := pulumi.NewContext(context.Background(), pulumi.RunInfo{Project: "test-project", Stack: "test-stack", Mocks: mocks})
	Expect(err).ToNot(HaveOccurred())
	defer pctx.Close()
	fn(pctx)
}

// stackRefMocks serves a parent stack whose outputs are the given map.
type stackRefMocks struct {
	mu      sync.Mutex
	outputs map[string]string
}

func (m *stackRefMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := args.Inputs.Copy()
	if args.TypeToken == "pulumi:pulumi:StackReference" {
		outs := resource.PropertyMap{}
		for k, v := range m.outputs {
			outs[resource.PropertyKey(k)] = resource.NewStringProperty(v)
		}
		state["outputs"] = resource.NewObjectProperty(outs)
	}
	return args.Name + "-id", state, nil
}

func (m *stackRefMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func TestResolveRegistryURL(t *testing.T) {
	RegisterTestingT(t)
	in := api.ResourceInput{StackParams: &api.StackParams{StackName: "app", Environment: "staging"}}
	mocks := &stackRefMocks{outputs: map[string]string{"real-registry--staging-url": "europe-docker.pkg.dev/p/real"}}

	var url string
	var err error
	withRunMocksContext(t, mocks, func(ctx *pulumi.Context) {
		url, err = resolveRegistryURL(ctx, in, "org/proj/parent", "app--staging", "real-registry")
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(url).To(Equal("europe-docker.pkg.dev/p/real"))

	withRunMocksContext(t, mocks, func(ctx *pulumi.Context) {
		_, err = resolveRegistryURL(ctx, in, "org/proj/parent", "app--staging-bogus", "no-such-registry")
	})
	Expect(err).To(MatchError(And(
		ContainSubstring(`artifactRegistryResource "no-such-registry"`),
		ContainSubstring(`has no export "no-such-registry--staging-url"`),
	)))
}

func TestCloudrunComponent_ProjectSetAndEqualsProvider(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	block := raw["cloudrun"].(map[string]any)
	block["invokerMembers"] = []any{"group:ops@example.com"}
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())

	providers := mocks.byType("pulumi:providers:gcp")
	Expect(providers).To(HaveLen(1))
	providerProject := providers[0].Inputs["project"].StringValue()

	svc := mocks.byType("gcp:cloudrunv2/service:Service")
	Expect(svc).To(HaveLen(1))
	Expect(svc[0].Inputs["project"].StringValue()).To(Equal(providerProject),
		"Project is replace-on-change; it must equal what the provider defaulted to")
	members := mocks.byType("gcp:cloudrunv2/serviceIamMember:ServiceIamMember")
	Expect(members).ToNot(BeEmpty())
	for _, m := range members {
		Expect(m.Inputs["project"].StringValue()).To(Equal(providerProject), m.Name)
	}
}

func TestCloudrunComponent_DuplicateBucketRolesRegisterOnce(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	br := map[string]any{"bucket": "obs-bucket", "role": "roles/storage.objectAdmin"}
	raw["cloudrun"].(map[string]any)["bucketRoles"] = []any{br, br}
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(mocks.byType("gcp:storage/bucketIAMMember:BucketIAMMember")).To(HaveLen(1))
}
