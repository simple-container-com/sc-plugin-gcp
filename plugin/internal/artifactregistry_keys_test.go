// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func runRegistrySA(t *testing.T, keys *bool) *runMocks {
	t.Helper()
	mocks := &runMocks{}
	cfg := &gcpApi.ArtifactRegistryConfig{Location: "europe-north1", ServiceAccountKeys: keys}
	cfg.ProjectId = "p"
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := createArtifactRegistryServiceAccount(ctx, arServiceAccountArgs{
			arCfg:        cfg,
			registryName: "artifact-registry--staging",
			saType:       "reader",
			saRole:       "roles/artifactregistry.reader",
			input:        api.ResourceInput{Descriptor: &api.ResourceDescriptor{Name: "artifact-registry"}, StackParams: &api.StackParams{StackName: "scc", Environment: "staging"}},
			params:       pApi.ProvisionParams{Log: logger.New()},
		})
		return err
	}, pulumi.WithMocks("p", "s", mocks))
	Expect(err).ToNot(HaveOccurred())
	return mocks
}

func TestArtifactRegistrySA_KeysByDefault(t *testing.T) {
	RegisterTestingT(t)
	for _, keys := range []*bool{nil, lo.ToPtr(true)} {
		m := runRegistrySA(t, keys)
		Expect(m.byType("gcp:serviceaccount/account:Account")).To(HaveLen(1))
		Expect(m.byType("gcp:serviceaccount/key:Key")).To(HaveLen(1), "unset/true keeps today's behaviour, so live stacks plan no key delete")
	}
}

func TestArtifactRegistrySA_KeylessWhenDisabled(t *testing.T) {
	RegisterTestingT(t)
	m := runRegistrySA(t, lo.ToPtr(false))
	Expect(m.byType("gcp:serviceaccount/account:Account")).To(HaveLen(1))
	Expect(m.byType("gcp:artifactregistry/repositoryIamMember:RepositoryIamMember")).To(HaveLen(1))
	Expect(m.byType("gcp:serviceaccount/key:Key")).To(BeEmpty(), "serviceAccountKeys: false must mint no key (org policy blocks it)")
}
