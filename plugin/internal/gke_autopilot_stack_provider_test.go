package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// A keyless deployer may patch its namespace but not create it. Without
// upsert, a namespace dropped from state by a destroy (RetainOnDelete) can
// never be re-adopted by a redeploy.
func TestClientKubeProviderArgs_UpsertsExistingObjects(t *testing.T) {
	RegisterTestingT(t)

	args := clientKubeProviderArgs(sdk.String("kubeconfig"), "")
	Expect(args.UpsertExistingObjects).To(Equal(sdk.BoolPtr(true)))
	Expect(args.ClusterIdentifier).To(BeNil())
	Expect(args.EnableServerSideApply).To(Equal(sdk.BoolPtr(true)))
}
