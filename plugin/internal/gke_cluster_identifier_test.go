// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	gcpsdk "github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"k8s.io/client-go/tools/clientcmd"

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
		id, out, err := gkeClusterMocks{}.NewResource(args)
		out["name"] = args.Inputs["name"]
		return id, out, err
	case saAccountType:
		out := args.Inputs.Copy()
		out["member"] = resource.NewStringProperty("serviceAccount:" + args.Inputs["accountId"].StringValue() + "@proj.iam.gserviceaccount.com")
		return args.Name + "-id", out, nil
	case "gcp:serviceaccount/key:Key":
		out := args.Inputs.Copy()
		out["privateKey"] = resource.NewStringProperty(base64.StdEncoding.EncodeToString([]byte(testCaddyKey)))
		return args.Name + "-id", out, nil
	case "kubernetes:core/v1:Service":
		return args.Name, resource.PropertyMap{"status": resource.NewObjectProperty(resource.PropertyMap{})}, nil
	}
	return args.Name + "-id", args.Inputs, nil
}

func (m *kubeProviderMocks) Call(args sdk.MockCallArgs) (resource.PropertyMap, error) {
	if args.Token == "gcp:organizations/getProject:getProject" {
		out := args.Args.Copy()
		out["number"] = resource.NewStringProperty("123456789")
		return out, nil
	}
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

func provisionClusterWithCaddy(t *testing.T, access *gcpApi.ControlPlaneAccessConfig, mutate ...func(*gcpApi.GkeAutopilotResource)) *kubeProviderMocks {
	t.Helper()
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	t.Cleanup(resetGlobalServicesAPIClient)
	m := &kubeProviderMocks{}
	ctx := newKubeProviderContext(t, m)
	provider, err := gcpsdk.NewProvider(ctx, "gcp", &gcpsdk.ProviderArgs{})
	Expect(err).ToNot(HaveOccurred())
	in := &gcpApi.GkeAutopilotResource{Location: "europe-north1", Caddy: &k8s.CaddyConfig{}, ControlPlaneAccess: access}
	in.ProjectId = "proj"
	for _, f := range mutate {
		f(in)
	}
	_, err = GkeAutopilot(ctx, api.Stack{}, api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: gcpApi.ResourceTypeGkeAutopilot, Name: "cluster", Config: api.Config{Config: in}},
		StackParams: &api.StackParams{StackName: "parent", Environment: "staging"},
	}, pApi.ProvisionParams{
		Log: logger.New(), Provider: provider,
		ComputeContext: pApi.NewComputeContextCollector(ctx.Context(), logger.New(), "parent", "staging"),
	})
	Expect(err).ToNot(HaveOccurred())
	return m
}

// The Caddy provider is built by SC core. Its identifier must match the one in the
// exported kubeconfig and must stay the same when the kubeconfig moves to DNS.
func TestGkeAutopilot_CaddyProviderClusterIdentifier(t *testing.T) {
	const id = "projects/proj/locations/europe-north1/clusters/" + testKubeCluster
	ip, dns := "https://203.0.113.10", "https://"+testDnsEndpoint
	for name, tc := range map[string]struct {
		access     *gcpApi.ControlPlaneAccessConfig
		want, host string
		inputs     []string
	}{
		"without the block":       {nil, "", ip, []string{"kubeconfig"}},
		"block, kubeconfig on ip": {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}, id, ip, []string{"kubeconfig", "clusterIdentifier"}},
		"kubeconfig on dns":       {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns", CaddyIdentifierInState: true}, id, dns, []string{"kubeconfig", "clusterIdentifier"}},
		"ip endpoint off":         {&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false), CaddyIdentifierInState: true}, id, dns, []string{"kubeconfig", "clusterIdentifier"}},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			inputs := provisionClusterWithCaddy(t, tc.access).kubeProviderInputs()
			expectClusterIdentifier(inputs, tc.want)
			Expect(lo.Map(lo.Keys(inputs), func(k resource.PropertyKey, _ int) string { return string(k) })).To(ConsistOf(tc.inputs))

			kubeconfig := inputs["kubeconfig"]
			for kubeconfig.IsSecret() || kubeconfig.IsOutput() {
				if kubeconfig.IsSecret() {
					kubeconfig = kubeconfig.SecretValue().Element
				} else {
					kubeconfig = kubeconfig.OutputValue().Element
				}
			}
			Expect(kubeconfigClusterIdentifier(kubeconfig.StringValue())).To(Equal(tc.want))
			rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(kubeconfig.StringValue()))
			Expect(err).ToNot(HaveOccurred())
			Expect(rc.Host).To(Equal(tc.host))
		})
	}
}

// Pins what a cluster with Caddy and no block registers, so that a core bump which
// adds, drops, moves or re-exposes something on existing clusters is seen here.
func TestGkeAutopilot_CaddyWithoutTheBlockRegistersTheSameResources(t *testing.T) {
	RegisterTestingT(t)
	m := provisionClusterWithCaddy(t, nil)
	registered := func() []string {
		m.mu.Lock()
		defer m.mu.Unlock()
		return lo.Map(m.captured, func(r sdk.MockResourceArgs, _ int) string { return r.TypeToken + " " + r.Name })
	}
	want := []string{
		"gcp:container/cluster:Cluster cluster--staging",
		"gcp:serviceaccount/account:Account cluster-staging-caddy-sa",
		"gcp:serviceaccount/key:Key cluster-staging-caddy-sa-key",
		"gcp:storage/bucket:Bucket cluster--staging-caddy-acme",
		"gcp:storage/bucketIAMMember:BucketIAMMember cluster--staging-caddy-acme-sa-iam",
		"kubernetes:apps/v1:Deployment caddy-staging",
		"kubernetes:core/v1:ConfigMap caddy-staging-cfg-volumes",
		"kubernetes:core/v1:Namespace caddy-staging-ns",
		"kubernetes:core/v1:Secret caddy-staging-secret-volumes",
		"kubernetes:core/v1:Secret caddy-staging-secrets",
		"kubernetes:core/v1:Service caddy-staging",
		"kubernetes:core/v1:ServiceAccount cluster-caddy-sa-staging",
		"kubernetes:policy/v1:PodDisruptionBudget caddy-staging-pdb",
		"kubernetes:rbac.authorization.k8s.io/v1:ClusterRole cluster-caddy-sa-staging",
		"kubernetes:rbac.authorization.k8s.io/v1:ClusterRoleBinding cluster-caddy-sa-staging",
		"pkg:k8s/extensions:simpleServiceAccount cluster-caddy-sa-staging",
		"pulumi:providers:gcp gcp",
		"pulumi:providers:kubernetes cluster--staging-caddy-kubeprovider",
		"simple-container.com:k8s:SimpleContainer caddy-staging",
	}
	Eventually(registered, 5*time.Second, 5*time.Millisecond).Should(ConsistOf(want))
	Consistently(registered, 200*time.Millisecond, 20*time.Millisecond).Should(ConsistOf(want))

	labels := map[string]any{
		"simple-container-com/app-name": "caddy-staging",
		"simple-container-com/app-type": "simple-container",
		"simple-container-com/env":      "staging",
	}
	inputs := func(typeToken string) map[string]any {
		m.mu.Lock()
		defer m.mu.Unlock()
		r, ok := lo.Find(m.captured, func(r sdk.MockResourceArgs) bool { return r.TypeToken == typeToken })
		Expect(ok).To(BeTrue(), typeToken)
		return r.Inputs.Mappable()
	}
	metadata := And(HaveKeyWithValue("name", "caddy-staging"), HaveKeyWithValue("namespace", "caddy"))

	Expect(inputs("kubernetes:core/v1:Namespace")).To(HaveKeyWithValue("metadata", HaveKeyWithValue("name", "caddy")))

	service := inputs("kubernetes:core/v1:Service")
	Expect(service).To(HaveKeyWithValue("metadata", metadata))
	Expect(service).To(HaveKeyWithValue("spec", And(
		HaveKeyWithValue("type", "LoadBalancer"),
		HaveKeyWithValue("selector", labels),
		HaveKeyWithValue("ports", ConsistOf(
			map[string]any{"name": "http-443", "port": 443.0},
			map[string]any{"name": "http-80", "port": 80.0},
		)),
	)))

	deployment := inputs("kubernetes:apps/v1:Deployment")
	Expect(deployment).To(HaveKeyWithValue("metadata", metadata))
	Expect(deployment).To(HaveKeyWithValue("spec", And(
		HaveKeyWithValue("replicas", 1.0),
		HaveKeyWithValue("selector", map[string]any{"matchLabels": labels}),
		HaveKeyWithValue("strategy", map[string]any{"rollingUpdate": map[string]any{"maxSurge": 1.0, "maxUnavailable": 0.0}}),
	)))
}
