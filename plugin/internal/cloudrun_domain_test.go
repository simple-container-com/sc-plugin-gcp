// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	"github.com/simple-container-com/api/pkg/clouds/k8s"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func composeInput(domain string) api.ResourceInput {
	c := k8s.CloudRunContainer{Name: "web"}
	return api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type: gcpApi.TemplateTypeGcpCloudrun,
			Name: "app",
			Config: api.Config{Config: &gcpApi.CloudRunInput{
				CloudRunTemplate: gcpApi.CloudRunTemplate{Region: "europe-west1", ArtifactRegistryResource: "registry"},
				Deployment: k8s.DeploymentConfig{
					StackConfig:      &api.StackConfigCompose{Domain: domain},
					Containers:       []k8s.CloudRunContainer{c},
					IngressContainer: &c,
				},
			}},
		},
		StackParams: &api.StackParams{StackName: "app", Environment: "staging"},
	}
}

func runCompose(in api.ResourceInput) error {
	return pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := Cloudrun(ctx, api.Stack{Name: "app"}, in, pApi.ProvisionParams{
			Log:         logger.New(),
			ParentStack: &pApi.ParentInfo{StackName: "infra", FullReference: "org/infra/infra"},
		})
		return err
	}, pulumi.WithMocks("p", "s", &runMocks{}))
}

func TestCloudrun_DomainWithoutRegistrarFailsFast(t *testing.T) {
	RegisterTestingT(t)
	mocks := newMockServicesAPIClient()
	setGlobalServicesAPIClient(mocks)
	t.Cleanup(resetGlobalServicesAPIClient)

	err := runCompose(composeInput("app.example.com"))
	Expect(err).To(HaveOccurred())
	Expect(err.Error()).To(ContainSubstring("no registrar"))
	Expect(mocks.enabledServices).To(BeEmpty(), "must refuse before touching any API")

	err = runCompose(composeInput(""))
	if err != nil {
		Expect(err.Error()).ToNot(ContainSubstring("no registrar"))
	}
}
