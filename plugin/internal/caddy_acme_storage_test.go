// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const (
	projectIAMMemberType = "gcp:projects/iAMMember:IAMMember"
	bucketIAMMemberType  = "gcp:storage/bucketIAMMember:BucketIAMMember"
	saAccountType        = "gcp:serviceaccount/account:Account"
	deploymentType       = "kubernetes:apps/v1:Deployment"

	testCaddyBucket = testKubeCluster + "-caddy-acme"
	testCaddyKey    = `{"type":"service_account"}`
)

func (m *kubeProviderMocks) ofType(token string) []sdk.MockResourceArgs {
	m.mu.Lock()
	defer m.mu.Unlock()
	return lo.Filter(m.captured, func(r sdk.MockResourceArgs, _ int) bool { return r.TypeToken == token })
}

// caddyDeployment waits for the Deployment, which registers after everything it
// depends on.
func (m *kubeProviderMocks) caddyDeployment() sdk.MockResourceArgs {
	Eventually(func() int { return len(m.ofType(deploymentType)) }, 5*time.Second, 5*time.Millisecond).Should(Equal(1))
	return m.ofType(deploymentType)[0]
}

func dependencyNames(r sdk.MockResourceArgs) []string {
	return lo.Map(r.RegisterRPC.GetDependencies(), func(urn string, _ int) string {
		return urn[strings.LastIndex(urn, "::")+2:]
	})
}

func bucketGrant(member string) resource.PropertyMap {
	return resource.NewPropertyMapFromMap(map[string]any{
		"bucket": testCaddyBucket, "role": "roles/storage.objectAdmin", "member": member,
	})
}

func TestCaddyACMEStorage_RoleIsScopedToTheBucket(t *testing.T) {
	RegisterTestingT(t)
	m := provisionClusterWithCaddy(t, nil)
	deployment := m.caddyDeployment()

	Expect(m.ofType(projectIAMMemberType)).To(BeEmpty(), "a project-level storage role opens every bucket of the project")
	grants := m.ofType(bucketIAMMemberType)
	Expect(grants).To(HaveLen(1))
	Expect(grants[0].Inputs).To(Equal(bucketGrant("serviceAccount:" + m.ofType(saAccountType)[0].Inputs["accountId"].StringValue() + "@proj.iam.gserviceaccount.com")))
	Expect(dependencyNames(deployment)).To(ContainElement(grants[0].Name))
}

// plain renders inputs with secrets and outputs unwrapped.
func plain(t *testing.T, v resource.PropertyMap) string {
	t.Helper()
	out, err := json.Marshal(v.MapRepl(nil, func(v resource.PropertyValue) (any, bool) {
		for v.IsSecret() || v.IsOutput() {
			if v.IsSecret() {
				v = v.SecretValue().Element
			} else {
				v = v.OutputValue().Element
			}
		}
		if v.IsString() {
			return v.StringValue(), true
		}
		return nil, false
	}))
	Expect(err).ToNot(HaveOccurred())
	return string(out)
}

func TestCaddyACMEStorage_AuthModes(t *testing.T) {
	const gsa = "serviceAccount:cluster-staging-caddy-sa@proj.iam.gserviceaccount.com"
	for name, tc := range map[string]struct {
		mode      string
		namespace string
		key       bool
		ksa       bool
	}{
		"default":                            {key: true},
		"key":                                {mode: gcpApi.CaddyStorageAuthKey, key: true},
		"prepare":                            {mode: gcpApi.CaddyStorageAuthPrepare, key: true, ksa: true},
		"workload identity":                  {mode: gcpApi.CaddyStorageAuthWorkloadIdentity, ksa: true},
		"workload identity, other namespace": {mode: gcpApi.CaddyStorageAuthWorkloadIdentity, namespace: "edge_proxy", ksa: true},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			m := provisionClusterWithCaddy(t, nil, func(in *gcpApi.GkeAutopilotResource) {
				in.CaddyStorageAuth = tc.mode
				in.Caddy.Namespace = lo.EmptyableToPtr(tc.namespace)
			})
			deployment := m.caddyDeployment()

			Expect(m.ofType(projectIAMMemberType)).To(BeEmpty())
			Expect(m.ofType(saAccountType)).To(HaveLen(lo.Ternary(tc.key, 1, 0)))
			Expect(m.ofType("gcp:serviceaccount/key:Key")).To(HaveLen(lo.Ternary(tc.key, 1, 0)))

			// The grant must name the account the pod really runs as.
			podNamespace := deployment.Inputs["metadata"].ObjectValue()["namespace"].StringValue()
			pod := deployment.Inputs["spec"].ObjectValue()["template"].ObjectValue()["spec"].ObjectValue()
			var want []resource.PropertyMap
			if tc.key {
				want = append(want, bucketGrant(gsa))
			}
			if tc.ksa {
				want = append(want, bucketGrant("principal://iam.googleapis.com/projects/123456789/locations/global/workloadIdentityPools/proj.svc.id.goog/subject/ns/"+
					podNamespace+"/sa/"+pod["serviceAccountName"].StringValue()))
			}
			grants := m.ofType(bucketIAMMemberType)
			Expect(lo.Map(grants, func(r sdk.MockResourceArgs, _ int) resource.PropertyMap { return r.Inputs })).To(ConsistOf(want))
			for _, g := range grants {
				Expect(dependencyNames(deployment)).To(ContainElement(g.Name))
			}

			secrets := strings.Join(lo.Map(m.ofType("kubernetes:core/v1:Secret"), func(r sdk.MockResourceArgs, _ int) string { return plain(t, r.Inputs) }), "\n")
			Expect(strings.Contains(secrets, "service_account")).To(Equal(tc.key), "key content")
			Expect(strings.Contains(secrets, "GOOGLE_APPLICATION_CREDENTIALS")).To(Equal(tc.key), "credentials env")
			Expect(strings.Contains(plain(t, deployment.Inputs), "/etc/gcp-credentials")).To(Equal(tc.key), "credentials mount")
		})
	}
}

func TestCaddyACMEStorage_RefusesAnUnknownAuthMode(t *testing.T) {
	RegisterTestingT(t)
	m := &kubeProviderMocks{}
	_, err := GkeAutopilot(newKubeProviderContext(t, m), api.Stack{}, api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type: gcpApi.ResourceTypeGkeAutopilot, Name: "cluster",
			Config: api.Config{Config: &gcpApi.GkeAutopilotResource{CaddyStorageAuth: "workload-identity"}},
		},
		StackParams: &api.StackParams{StackName: "parent", Environment: "staging"},
	}, pApi.ProvisionParams{Log: logger.New()})
	Expect(err).To(MatchError(ContainSubstring(`caddyStorageAuth "workload-identity" is not one of`)))
	Expect(m.captured).To(BeEmpty())
}
