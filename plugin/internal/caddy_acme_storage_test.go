// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"strings"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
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
