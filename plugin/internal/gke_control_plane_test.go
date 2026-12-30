// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp/container"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"golang.org/x/oauth2"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const (
	testDnsEndpoint       = "gke-0123.europe-north1.gke.goog"
	testClusterIdentifier = "projects/proj/locations/europe-north1/clusters/cluster"
)

// The kubeconfig rendered before controlPlaneAccess could change its shape.
const kubeconfigWithoutControlPlaneAccess = `
apiVersion: v1
clusters:
- cluster:
    certificate-authority-data: Y2EtZGF0YQ==
    server: https://203.0.113.10
  name: proj_europe-north1-a_cluster
contexts:
- context:
    cluster: proj_europe-north1-a_cluster
    user: proj_europe-north1-a_cluster
  name: proj_europe-north1-a_cluster
current-context: proj_europe-north1-a_cluster
kind: Config
preferences: {}
users:
- name: proj_europe-north1-a_cluster
  user:
    exec:
      apiVersion: client.authentication.k8s.io/v1beta1
      command: gke-gcloud-auth-plugin
      installHint: Install gke-gcloud-auth-plugin for use with kubectl by following
        https://cloud.google.com/blog/products/containers-kubernetes/kubectl-auth-changes-in-gke
      provideClusterInfo: true
`

type gkeClusterMocks struct{}

func (gkeClusterMocks) NewResource(args sdk.MockResourceArgs) (string, resource.PropertyMap, error) {
	out := args.Inputs.Copy()
	out["project"] = resource.NewStringProperty("proj")
	out["name"] = resource.NewStringProperty("cluster")
	out["endpoint"] = resource.NewStringProperty("203.0.113.10")
	out["masterAuth"] = resource.NewObjectProperty(resource.PropertyMap{
		"clusterCaCertificate": resource.NewStringProperty("Y2EtZGF0YQ=="),
	})
	out["controlPlaneEndpointsConfig"] = resource.NewObjectProperty(resource.PropertyMap{
		"dnsEndpointConfig": resource.NewObjectProperty(resource.PropertyMap{
			"endpoint": resource.NewStringProperty(testDnsEndpoint),
		}),
	})
	return args.Name + "-id", out, nil
}

func (gkeClusterMocks) Call(args sdk.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func renderKubeconfig(t *testing.T, access *gcpApi.ControlPlaneAccessConfig) string {
	t.Helper()
	ctx, err := sdk.NewContext(context.Background(), sdk.RunInfo{Project: "p", Stack: "s", Mocks: gkeClusterMocks{}})
	Expect(err).ToNot(HaveOccurred())
	defer ctx.Close()
	cluster, err := container.NewCluster(ctx, "cluster", &container.ClusterArgs{Location: sdk.String("europe-north1")})
	Expect(err).ToNot(HaveOccurred())
	in := &gcpApi.GkeAutopilotResource{Location: "europe-north1", Zone: "europe-north1-a", ControlPlaneAccess: access}
	in.ProjectId = "proj"
	res, err := await(t, generateKubeconfig(cluster, in))
	Expect(err).ToNot(HaveOccurred())
	return res.Value.(string)
}

func TestGenerateKubeconfig_WithoutControlPlaneAccessIsUnchanged(t *testing.T) {
	RegisterTestingT(t)
	Expect(renderKubeconfig(t, nil)).To(Equal(kubeconfigWithoutControlPlaneAccess))
}

func TestGenerateKubeconfig_Endpoints(t *testing.T) {
	ip := "https://203.0.113.10"
	dns := "https://" + testDnsEndpoint
	for name, tc := range map[string]struct {
		access *gcpApi.ControlPlaneAccessConfig
		host   string
		pinned bool
	}{
		"dns endpoint opened, kubeconfig stays on ip": {
			&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}, ip, true,
		},
		"kubeconfig moved to dns, ip still on": {
			&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns"}, dns, false,
		},
		"allow list with kubeconfig on dns": {
			&gcpApi.ControlPlaneAccessConfig{
				DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns",
				AuthorizedNetworks: []gcpApi.AuthorizedNetwork{{Cidr: "198.51.100.7/32"}},
			}, dns, false,
		},
		"ip endpoint off": {
			&gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false)}, dns, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			kubeconfig := renderKubeconfig(t, tc.access)

			// The Caddy patch rewrites the user only: server and CA must survive it.
			patched, err := kubeconfigWithStaticToken(kubeconfig, &oauth2.Token{AccessToken: "ya29.test"})
			Expect(err).ToNot(HaveOccurred())
			for _, kc := range []string{kubeconfig, patched} {
				rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(kc))
				Expect(err).ToNot(HaveOccurred())
				Expect(rc.Host).To(Equal(tc.host))
				Expect(len(rc.CAData) > 0).To(Equal(tc.pinned))
				Expect(rc.Insecure).To(BeFalse())
				Expect(kubeconfigClusterIdentifier(kc)).To(Equal(testClusterIdentifier))
			}
		})
	}
}

// The identifier must not touch the cluster entry: pulumi-kubernetes compares that
// entry to decide on a replacement.
func TestGenerateKubeconfig_IdentifierLeavesTheClusterEntryAlone(t *testing.T) {
	RegisterTestingT(t)
	before, err := clientcmd.Load([]byte(renderKubeconfig(t, nil)))
	Expect(err).ToNot(HaveOccurred())
	after, err := clientcmd.Load([]byte(renderKubeconfig(t, &gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)})))
	Expect(err).ToNot(HaveOccurred())
	Expect(after.Clusters).To(Equal(before.Clusters))
	Expect(after.CurrentContext).To(Equal(before.CurrentContext))
}

func TestClientKubeProviderArgs_ClusterIdentifier(t *testing.T) {
	RegisterTestingT(t)
	provider := func(kc string) any {
		return clientKubeProviderArgs(sdk.String(kc), kubeconfigClusterIdentifier(kc)).ClusterIdentifier
	}
	Expect(provider(kubeconfigWithoutControlPlaneAccess)).To(BeNil())
	Expect(provider("not: [a kubeconfig")).To(BeNil())
	Expect(provider(renderKubeconfig(t, &gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}))).
		To(Equal(sdk.String(testClusterIdentifier)))
}

// Runs the real handler: the refusal must come before anything is registered or
// any GCP API is called.
func TestGkeAutopilot_RefusesUnsafeControlPlaneAccess(t *testing.T) {
	caddy := &k8s.CaddyConfig{}
	for name, tc := range map[string]struct {
		access gcpApi.ControlPlaneAccessConfig
		caddy  *k8s.CaddyConfig
		want   string
	}{
		"caddy with ip endpoint off": {
			gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false)}, caddy, "declares caddy",
		},
		"caddy with kubeconfig on dns": {
			gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), KubeconfigEndpoint: "dns"}, caddy, "declares caddy",
		},
		"dns kubeconfig, dns endpoint closed": {
			gcpApi.ControlPlaneAccessConfig{KubeconfigEndpoint: "dns"}, nil, "dnsEndpoint is not enabled",
		},
		"ip kubeconfig, ip endpoint off": {
			gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true), IpEndpoint: lo.ToPtr(false), KubeconfigEndpoint: "ip"}, nil, "ipEndpoint is disabled",
		},
		"unknown kubeconfig endpoint": {
			gcpApi.ControlPlaneAccessConfig{KubeconfigEndpoint: "DNS"}, nil, "not one of ip, dns",
		},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := &captureMocks{}
			ctx, err := sdk.NewContext(context.Background(), sdk.RunInfo{Project: "p", Stack: "s", Mocks: m})
			Expect(err).ToNot(HaveOccurred())
			defer ctx.Close()
			_, err = GkeAutopilot(ctx, api.Stack{}, api.ResourceInput{Descriptor: &api.ResourceDescriptor{
				Type: gcpApi.ResourceTypeGkeAutopilot, Name: "cluster",
				Config: api.Config{Config: &gcpApi.GkeAutopilotResource{ControlPlaneAccess: &tc.access, Caddy: tc.caddy}},
			}}, pApi.ProvisionParams{})
			Expect(err).To(MatchError(ContainSubstring(tc.want)))
			Expect(m.captured).To(BeEmpty())
		})
	}
}

func TestValidateControlPlaneAccess_AllowsTheFirstStepWithCaddy(t *testing.T) {
	RegisterTestingT(t)
	in := &gcpApi.GkeAutopilotResource{Caddy: &k8s.CaddyConfig{}}
	Expect(validateControlPlaneAccess(in)).To(Succeed())
	in.ControlPlaneAccess = &gcpApi.ControlPlaneAccessConfig{DnsEndpoint: lo.ToPtr(true)}
	Expect(validateControlPlaneAccess(in)).To(Succeed())
}
