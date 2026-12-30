// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"
	corev1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/core/v1"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/clouds/pulumi/kubernetes"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestPostgresConfig_Edition(t *testing.T) {
	RegisterTestingT(t)
	for _, e := range []string{"ENTERPRISE", "ENTERPRISE_PLUS"} {
		Expect((&gcpApi.PostgresGcpCloudsqlConfig{Edition: lo.ToPtr(e)}).Validate()).To(Succeed())
	}
	Expect((&gcpApi.PostgresGcpCloudsqlConfig{}).Validate()).To(Succeed())
	Expect((&gcpApi.PostgresGcpCloudsqlConfig{Edition: lo.ToPtr("enterprise")}).Validate()).To(MatchError(ContainSubstring("edition")))
}

func TestPostgresConfig_InstanceConnectionName(t *testing.T) {
	RegisterTestingT(t)
	cfg := &gcpApi.PostgresGcpCloudsqlConfig{Region: lo.ToPtr("europe-north1")}
	cfg.ProjectId = "p1"
	Expect(cfg.InstanceConnectionName("pg--staging")).To(Equal("p1:europe-north1:pg--staging"))
	Expect((&gcpApi.PostgresGcpCloudsqlConfig{}).InstanceConnectionName("pg")).To(BeEmpty(), "no region, no guess")
	adopted := &gcpApi.PostgresGcpCloudsqlConfig{Adopt: true, ConnectionName: "a:b:c", Region: lo.ToPtr("x")}
	adopted.ProjectId = "p1"
	Expect(adopted.InstanceConnectionName("ignored")).To(Equal("a:b:c"))
}

func TestCloudsqlProxyContainer_KeyVsWorkloadIdentity(t *testing.T) {
	RegisterTestingT(t)
	_, keyArgs := cloudsqlProxyCommandArgs("p", "r", "i", false, "/var/run/secrets/cloudsql/credentials.json")
	Expect(strings.Join(keyArgs, " ")).To(ContainSubstring("--credentials-file=/var/run/secrets/cloudsql/credentials.json"))
	_, wiArgs := cloudsqlProxyCommandArgs("p", "r", "i", false, "")
	Expect(strings.Join(wiArgs, " ")).ToNot(ContainSubstring("--credentials-file"))
	Expect(wiArgs).To(ContainElement("p:r:i"))

	Expect(cloudsqlProxyContainerArgs("creds", "p", "r", "i", false).VolumeMounts).ToNot(BeNil())
	Expect(cloudsqlProxyContainerArgs("", "p", "r", "i", false).VolumeMounts).To(BeNil())
}

func TestCloudsqlProxyListensOnLoopbackOnly(t *testing.T) {
	RegisterTestingT(t)
	_, args := cloudsqlProxyCommandArgs("p", "r", "i", true, "")
	var addresses []string
	for i, arg := range args {
		Expect(arg).NotTo(HavePrefix("--address="))
		if arg == "--address" {
			Expect(len(args)).To(BeNumerically(">", i+1), "--address needs a value")
			addresses = append(addresses, args[i+1])
		}
	}
	Expect(addresses).To(Equal([]string{"127.0.0.1"}))
	Expect(args).To(ContainElement("--http-address=0.0.0.0"), "the kubelet probes the pod IP")
}

func TestWorkloadIdentityMember(t *testing.T) {
	RegisterTestingT(t)
	Expect(workloadIdentityMember("scc-test", "app-staging", "proxy")).To(Equal("serviceAccount:scc-test.svc.id.goog[app-staging/proxy]"))
}

func TestAttachWorkloadIdentityProxy(t *testing.T) {
	RegisterTestingT(t)
	args := &kubernetes.SimpleContainerArgs{}
	Expect(attachWorkloadIdentityProxy(args, corev1.ContainerOutput{}, pulumi.String("ksa").ToStringOutput())).To(Succeed())
	Expect(args.ServiceAccountName).ToNot(BeNil())
	Expect(args.InitContainerOutputs).To(HaveLen(1))
	Expect(args.VolumeOutputs).To(BeEmpty(), "no key Secret volume")

	Expect(attachWorkloadIdentityProxy(args, corev1.ContainerOutput{}, pulumi.String("other").ToStringOutput())).To(MatchError(ContainSubstring("serviceAccountName")))
}

func TestPostgresConfig_WorkloadIdentityDefaultOff(t *testing.T) {
	RegisterTestingT(t)
	Expect((&gcpApi.PostgresGcpCloudsqlConfig{}).UsesWorkloadIdentityProxy()).To(BeFalse(), "existing stacks keep the key path")
	Expect((&gcpApi.PostgresGcpCloudsqlConfig{ProxyWorkloadIdentity: lo.ToPtr(true)}).UsesWorkloadIdentityProxy()).To(BeTrue())
}
