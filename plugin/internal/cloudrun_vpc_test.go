// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func backupLikeRaw(vpc map[string]any) map[string]any {
	block := map[string]any{"invoker": "public-iam-disabled"}
	if vpc != nil {
		block["vpcAccess"] = vpc
	}
	return map[string]any{"image": "simplecontainer/sc-component-backup:1", "cloudrun": block}
}

func runComponentWithTemplate(t *testing.T, raw map[string]any, tplVpc *gcpApi.CloudRunVpcAccess) (*runMocks, error) {
	t.Helper()
	mocks := &runMocks{}
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	t.Cleanup(resetGlobalServicesAPIClient)
	in := componentInput(raw)
	in.Descriptor.Config.Config.(*gcpApi.CloudRunTemplate).VpcAccess = tplVpc
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := CloudrunComponent(ctx, api.Stack{Name: "infra"}, in, pApi.ProvisionParams{})
		return err
	}, pulumi.WithMocks("proj", "stack", mocks))
	return mocks, err
}

func serviceTemplate(mocks *runMocks) resource.PropertyMap {
	svcs := mocks.byType("gcp:cloudrunv2/service:Service")
	Expect(svcs).To(HaveLen(1))
	return obj(svcs[0].Inputs["template"])
}

func vpcInterface(tmpl resource.PropertyMap) (resource.PropertyMap, resource.PropertyMap) {
	Expect(tmpl).To(HaveKey(resource.PropertyKey("vpcAccess")))
	vpc := obj(tmpl["vpcAccess"])
	nis := vpc["networkInterfaces"].ArrayValue()
	Expect(nis).To(HaveLen(1), "Direct VPC egress supports one interface")
	return vpc, obj(nis[0])
}

// Absent vpcAccess must leave the service template exactly as before, so
// existing services plan no diff.
func TestCloudrunVpc_AbsentLeavesTemplateUnchanged(t *testing.T) {
	RegisterTestingT(t)
	mocks, err := runComponentWithTemplate(t, backupLikeRaw(nil), nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(serviceTemplate(mocks)).ToNot(HaveKey(resource.PropertyKey("vpcAccess")))

	mocks, _, _, err = runComponent(t, observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())
	Expect(serviceTemplate(mocks)).ToNot(HaveKey(resource.PropertyKey("vpcAccess")))

	spec, _, err := composeRunSpec(composeRunInput(nil, nil), "svc", "stack", "staging", nil, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.VpcAccess).To(BeNil())
	args, err := spec.vpcAccessArgs()
	Expect(err).ToNot(HaveOccurred())
	Expect(args).To(BeNil())
}

func TestCloudrunVpc_ComponentBlock(t *testing.T) {
	RegisterTestingT(t)
	mocks, err := runComponentWithTemplate(t, backupLikeRaw(map[string]any{
		"network":     "vpc-main",
		"subnetwork":  "run-euw1",
		"networkTags": []any{"sc-backup", "cloudsql-client"},
	}), nil)
	Expect(err).ToNot(HaveOccurred())
	vpc, ni := vpcInterface(serviceTemplate(mocks))
	Expect(vpc["egress"].StringValue()).To(Equal("PRIVATE_RANGES_ONLY"))
	Expect(vpc).ToNot(HaveKey(resource.PropertyKey("connector")), "Direct VPC egress, no connector")
	Expect(ni["network"].StringValue()).To(Equal("projects/proj-1/global/networks/vpc-main"))
	Expect(ni["subnetwork"].StringValue()).To(Equal("projects/proj-1/regions/europe-west1/subnetworks/run-euw1"))
	var tags []string
	for _, v := range ni["tags"].ArrayValue() {
		tags = append(tags, v.StringValue())
	}
	Expect(tags).To(Equal([]string{"cloudsql-client", "sc-backup"}), "sorted so the order never rolls a revision")
	for _, m := range mocks.byType("gcp:projects/iAMMember:IAMMember") {
		Expect(m.Inputs["role"].StringValue()).ToNot(ContainSubstring("compute"), "Direct VPC egress needs no runtime SA grant")
	}
}

func TestCloudrunVpc_TemplateLevelAndOverride(t *testing.T) {
	RegisterTestingT(t)
	tplVpc := &gcpApi.CloudRunVpcAccess{Network: "tpl-vpc", Subnetwork: "tpl-subnet", Egress: "ALL_TRAFFIC"}

	mocks, err := runComponentWithTemplate(t, backupLikeRaw(nil), tplVpc)
	Expect(err).ToNot(HaveOccurred())
	vpc, ni := vpcInterface(serviceTemplate(mocks))
	Expect(vpc["egress"].StringValue()).To(Equal("ALL_TRAFFIC"))
	Expect(ni["subnetwork"].StringValue()).To(Equal("projects/proj-1/regions/europe-west1/subnetworks/tpl-subnet"))

	mocks, err = runComponentWithTemplate(t, backupLikeRaw(map[string]any{"subnetwork": "own-subnet"}), tplVpc)
	Expect(err).ToNot(HaveOccurred())
	vpc, ni = vpcInterface(serviceTemplate(mocks))
	Expect(vpc["egress"].StringValue()).To(Equal("PRIVATE_RANGES_ONLY"), "the per-service block replaces the template one as a whole")
	Expect(ni).ToNot(HaveKey(resource.PropertyKey("network")))
	Expect(ni["subnetwork"].StringValue()).To(Equal("projects/proj-1/regions/europe-west1/subnetworks/own-subnet"))
}

func TestCloudrunVpc_ComponentRejects(t *testing.T) {
	RegisterTestingT(t)
	for name, c := range map[string]struct {
		vpc  map[string]any
		want string
	}{
		"bad egress":         {map[string]any{"subnetwork": "s", "egress": "EVERYTHING"}, "vpcAccess.egress"},
		"missing subnetwork": {map[string]any{"network": "vpc"}, "vpcAccess.subnetwork is required"},
		"typo in a key":      {map[string]any{"subnet": "s"}, "subnet"},
		"wrong region":       {map[string]any{"subnetwork": "projects/proj-1/regions/us-east1/subnetworks/s"}, "us-east1"},
	} {
		mocks, err := runComponentWithTemplate(t, backupLikeRaw(c.vpc), nil)
		Expect(err).To(MatchError(ContainSubstring(c.want)), name)
		Expect(mocks.byType("gcp:cloudrunv2/service:Service")).To(BeEmpty(), name)
	}

	_, err := runComponentWithTemplate(t, backupLikeRaw(nil), &gcpApi.CloudRunVpcAccess{Network: "vpc", Egress: "nope"})
	Expect(err).To(MatchError(ContainSubstring("vpcAccess.egress")), "a bad template-level block fails too")
}

func TestCloudrunVpc_Compose(t *testing.T) {
	RegisterTestingT(t)
	in := composeRunInput(nil, nil)
	in.VpcAccess = &gcpApi.CloudRunVpcAccess{Subnetwork: "projects/host-proj/regions/europe-west1/subnetworks/shared-run"}
	spec, _, err := composeRunSpec(in, "svc", "stack", "staging", nil, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.VpcAccess).To(Equal(in.VpcAccess), "template block applies to compose services")
	Expect(spec.sharedVPCHost()).To(Equal("host-proj"))

	var ce any = map[string]any{"vpcAccess": map[string]any{"subnetwork": "local", "egress": "ALL_TRAFFIC"}}
	in.Deployment.StackConfig.CloudExtras = &ce
	spec, _, err = composeRunSpec(in, "svc", "stack", "staging", nil, nil)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.VpcAccess.Subnetwork).To(Equal("local"), "cloudExtras.vpcAccess wins")
	Expect(spec.sharedVPCHost()).To(BeEmpty())

	ce = map[string]any{"vpcAccess": map[string]any{"network": "vpc"}}
	_, _, err = composeRunSpec(in, "svc", "stack", "staging", nil, nil)
	Expect(err).To(MatchError(ContainSubstring("vpcAccess.subnetwork is required")))
}

// A bad vpcAccess must fail before the provider, API enable and image build.
func TestCloudrunVpc_ComposeValidatesBeforeBuild(t *testing.T) {
	RegisterTestingT(t)
	apis := newMockServicesAPIClient()
	setGlobalServicesAPIClient(apis)
	t.Cleanup(resetGlobalServicesAPIClient)
	mocks := &runMocks{}
	cfg := composeRunInput(nil, nil)
	cfg.VpcAccess = &gcpApi.CloudRunVpcAccess{Subnetwork: "s", Egress: "PRIVATE"}
	in := api.ResourceInput{
		Descriptor:  &api.ResourceDescriptor{Type: gcpApi.TemplateTypeGcpCloudrun, Name: "app", Config: api.Config{Config: cfg}},
		StackParams: &api.StackParams{StackName: "app", Environment: "staging"},
	}
	var err error
	withRunMocksContext(t, mocks, func(ctx *pulumi.Context) {
		_, err = Cloudrun(ctx, api.Stack{Name: "app"}, in, pApi.ProvisionParams{ParentStack: &pApi.ParentInfo{FullReference: "org/proj/parent"}})
	})
	Expect(err).To(MatchError(ContainSubstring("vpcAccess.egress")))
	Expect(apis.enabledServices).To(BeEmpty())
	Expect(mocks.byType("pulumi:pulumi:StackReference")).To(BeEmpty())
}
