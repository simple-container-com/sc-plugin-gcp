// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	gcpsdk "github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"

	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const (
	kubeProviderType = "pulumi:providers:kubernetes"
	testKubeCluster  = "cluster--staging"
)

// kubeProviderMocks serves parent stack outputs and a live cluster, and records
// what is registered.
type kubeProviderMocks struct {
	captureMocks
	parentOutputs resource.PropertyMap
	dnsOpen       bool
}

func (m *kubeProviderMocks) NewResource(args sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	if _, _, err := m.captureMocks.NewResource(args); err != nil {
		return "", nil, err
	}
	switch args.TypeToken {
	case "pulumi:pulumi:StackReference":
		return args.Name, resource.PropertyMap{
			"name":    args.Inputs["name"],
			"outputs": resource.NewObjectProperty(m.parentOutputs),
		}, nil
	case "gcp:container/cluster:Cluster":
		return gkeClusterMocks{}.NewResource(args)
	case "kubernetes:core/v1:Service":
		return args.Name, resource.PropertyMap{"status": resource.NewObjectProperty(resource.PropertyMap{})}, nil
	}
	return args.Name + "-id", args.Inputs, nil
}

func (m *kubeProviderMocks) Call(args sdk.MockCallArgs) (resource.PropertyMap, error) {
	if args.Token != "gcp:container/getCluster:getCluster" {
		return args.Args, nil
	}
	out := args.Args.Copy()
	out["enableAutopilot"] = resource.NewBoolProperty(true)
	out["controlPlaneEndpointsConfigs"] = resource.NewArrayProperty([]resource.PropertyValue{
		resource.NewObjectProperty(resource.PropertyMap{
			"dnsEndpointConfigs": resource.NewArrayProperty([]resource.PropertyValue{
				resource.NewObjectProperty(resource.PropertyMap{
					"allowExternalTraffic": resource.NewBoolProperty(m.dnsOpen),
					"endpoint":             resource.NewStringProperty(testDnsEndpoint),
				}),
			}),
		}),
	})
	return out, nil
}

// kubeProviderInputs waits for the one Kubernetes provider: registration is
// asynchronous to the handler's return.
func (m *kubeProviderMocks) kubeProviderInputs() resource.PropertyMap {
	Eventually(func() []string { return m.namesByType(kubeProviderType) }, 5*time.Second, 5*time.Millisecond).Should(HaveLen(1))
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.captured {
		if r.TypeToken == kubeProviderType {
			return r.Inputs
		}
	}
	return nil
}

func expectClusterIdentifier(inputs resource.PropertyMap, want string) {
	Expect(inputs).To(HaveKey(resource.PropertyKey("kubeconfig")))
	if want == "" {
		Expect(inputs).ToNot(HaveKey(resource.PropertyKey("clusterIdentifier")))
		return
	}
	Expect(inputs).To(HaveKeyWithValue(resource.PropertyKey("clusterIdentifier"), resource.NewStringProperty(want)))
}

func newKubeProviderContext(t *testing.T, m *kubeProviderMocks) *sdk.Context {
	t.Helper()
	ctx, err := sdk.NewContext(context.Background(), sdk.RunInfo{Project: "p", Stack: "s", Mocks: m})
	Expect(err).ToNot(HaveOccurred())
	t.Cleanup(func() { _ = ctx.Close() })
	return ctx
}

// The kubeconfigs a consumer can read from its parent, with the identifier each
// must put on the provider.
func consumerKubeconfigs(t *testing.T) map[string]struct{ kubeconfig, want string } {
	t.Helper()
	RegisterTestingT(t)
	return map[string]struct{ kubeconfig, want string }{
		"without the block": {renderKubeconfig(t, nil), ""},
		"with the block": {
			renderKubeconfig(t, &gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}), testClusterIdentifier,
		},
	}
}

func TestGkeAutopilotStack_ProviderClusterIdentifier(t *testing.T) {
	for name, tc := range consumerKubeconfigs(t) {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			// The empty registry URL stops the handler right after the provider,
			// before it needs real registry credentials.
			m := &kubeProviderMocks{parentOutputs: resource.PropertyMap{
				resource.PropertyKey(toKubeconfigExport(testKubeCluster)):      resource.MakeSecret(resource.NewStringProperty(tc.kubeconfig)),
				resource.PropertyKey(toRegistryUrlExport("registry--staging")): resource.NewStringProperty(""),
			}}
			_, err := GkeAutopilotStack(newKubeProviderContext(t, m), api.Stack{Name: "app"}, api.ResourceInput{
				Descriptor: &api.ResourceDescriptor{
					Type: gcpApi.TemplateTypeGkeAutopilot, Name: "app",
					Config: api.Config{Config: &gcpApi.GkeAutopilotInput{GkeAutopilotTemplate: gcpApi.GkeAutopilotTemplate{
						GkeClusterResource: "cluster", ArtifactRegistryResource: "registry",
					}}},
				},
				StackParams: &api.StackParams{StackName: "app", Environment: "staging"},
			}, pApi.ProvisionParams{Log: logger.New(), ParentStack: &pApi.ParentInfo{FullReference: "org/parent/staging"}})
			Expect(err).To(MatchError(ContainSubstring("registry url is empty")))
			expectClusterIdentifier(m.kubeProviderInputs(), tc.want)
		})
	}
}

func TestPostgresComputeProcessor_ProviderClusterIdentifier(t *testing.T) {
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	defer resetGlobalServicesAPIClient()
	for name, tc := range consumerKubeconfigs(t) {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := &kubeProviderMocks{parentOutputs: resource.PropertyMap{
				resource.PropertyKey(toKubeconfigExport(testKubeCluster)): resource.MakeSecret(resource.NewStringProperty(tc.kubeconfig)),
			}}
			// No GCP provider: the processor stops right after the Kubernetes one.
			_, err := PostgresComputeProcessor(newKubeProviderContext(t, m), api.Stack{Name: "app"}, api.ResourceInput{
				Descriptor: &api.ResourceDescriptor{
					Type: gcpApi.ResourceTypePostgresGcpCloudsql, Name: "db",
					Config: api.Config{Config: &gcpApi.PostgresGcpCloudsqlConfig{
						Adopt: true, InstanceName: "db", RootPassword: "test",
						UsersProvisionRuntime: &gcpApi.ProvisionRuntimeConfig{Type: "gke", ResourceName: "cluster"},
					}},
				},
				StackParams: &api.StackParams{StackName: "app", Environment: "staging"},
			}, nil, pApi.ProvisionParams{Log: logger.New(), ParentStack: &pApi.ParentInfo{FullReference: "org/parent/staging"}})
			Expect(err).To(MatchError(ContainSubstring("failed to convert provider to *gcp.Provider")))
			expectClusterIdentifier(m.kubeProviderInputs(), tc.want)
		})
	}
}

func adoptCluster(t *testing.T, m *kubeProviderMocks, access *gcpApi.ControlPlaneAccessConfig) error {
	t.Helper()
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	t.Cleanup(resetGlobalServicesAPIClient)
	ctx := newKubeProviderContext(t, m)
	provider, err := gcpsdk.NewProvider(ctx, "gcp", &gcpsdk.ProviderArgs{})
	Expect(err).ToNot(HaveOccurred())
	in := &gcpApi.GkeAutopilotResource{
		Adopt: true, ClusterName: "cluster", Location: "europe-north1", Zone: "europe-north1-a",
		Caddy: &k8s.CaddyConfig{}, ControlPlaneAccess: access,
	}
	in.ProjectId = "proj"
	_, err = GkeAutopilot(ctx, api.Stack{}, api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: gcpApi.ResourceTypeGkeAutopilot, Name: "cluster", Config: api.Config{Config: in}},
		StackParams: &api.StackParams{StackName: "parent", Environment: "staging"},
	}, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
	return err
}

// Adoption deploys no Caddy, so the Caddy refusal does not apply to it.
func TestAdoptGkeAutopilot_ProviderClusterIdentifier(t *testing.T) {
	for name, tc := range map[string]struct {
		access *gcpApi.ControlPlaneAccessConfig
		want   string
	}{
		"without the block":               {nil, ""},
		"block, kubeconfig on ip":         {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}, testClusterIdentifier},
		"caddy, kubeconfig on dns":        {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns"}, testClusterIdentifier},
		"caddy, ip endpoint switched off": {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false)}, testClusterIdentifier},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := &kubeProviderMocks{dnsOpen: true}
			Expect(adoptCluster(t, m, tc.access)).To(Succeed())
			expectClusterIdentifier(m.kubeProviderInputs(), tc.want)
		})
	}
}

func TestAdoptGkeAutopilot_RefusesDnsWhileTheLiveEndpointIsClosed(t *testing.T) {
	for name, access := range map[string]*gcpApi.ControlPlaneAccessConfig{
		"kubeconfig on dns": {DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns"},
		"ip endpoint off":   {DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false)},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := &kubeProviderMocks{}
			Expect(adoptCluster(t, m, access)).To(MatchError(ContainSubstring("does not allow external traffic")))
			Expect(m.namesByType("gcp:container/cluster:Cluster")).To(BeEmpty())
		})
	}
	t.Run("kubeconfig on ip needs no dns", func(t *testing.T) {
		RegisterTestingT(t)
		Expect(adoptCluster(t, &kubeProviderMocks{}, &gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)})).To(Succeed())
	})
}
