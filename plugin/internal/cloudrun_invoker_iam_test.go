// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func invokerMembers(m *runMocks) []string {
	var members []string
	for _, r := range m.byType("gcp:cloudrunv2/serviceIamMember:ServiceIamMember") {
		members = append(members, r.Inputs["member"].StringValue())
	}
	return members
}

func TestCloudrunComponent_PublicIAMDisabled(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	raw["cloudrun"].(map[string]any)["invoker"] = gcpApi.CloudRunInvokerPublicIAMDisabled
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(invokerMembers(mocks)).ToNot(ContainElement("allUsers"), "Domain Restricted Sharing rejects an allUsers binding")
	svc := mocks.byType("gcp:cloudrunv2/service:Service")[0].Inputs
	Expect(svc["invokerIamDisabled"].BoolValue()).To(BeTrue())
}

func TestCloudrunComponent_PublicKeepsInvokerIAMCheck(t *testing.T) {
	RegisterTestingT(t)
	mocks, _, _, err := runComponent(t, observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())
	Expect(invokerMembers(mocks)).To(ContainElement("allUsers"))
	Expect(mocks.byType("gcp:cloudrunv2/service:Service")[0].Inputs).ToNot(HaveKey(resource.PropertyKey("invokerIamDisabled")),
		"existing public services must not plan an invokerIamDisabled change")
}

func TestCloudRunExtras_InvokerValues(t *testing.T) {
	RegisterTestingT(t)
	for _, v := range []string{"", "public", "authenticated", "public-iam-disabled"} {
		Expect((&gcpApi.CloudRunExtras{Invoker: v}).Validate()).To(Succeed(), v)
	}
	Expect((&gcpApi.CloudRunExtras{Invoker: "everyone"}).Validate()).To(MatchError(ContainSubstring("public-iam-disabled")))
	Expect((&gcpApi.CloudRunExtras{Invoker: "public-iam-disabled"}).IsPublic()).To(BeFalse())
}
