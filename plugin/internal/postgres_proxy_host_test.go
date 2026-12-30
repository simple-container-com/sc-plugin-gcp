// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

// The proxy listens on IPv4 loopback only, so a published "localhost" breaks
// clients that resolve it to ::1.
func TestPostgresConsumersGetTheProxyListenAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		appendContext func(*sdk.Context, appendParams) error
		hostVars      []string
	}{
		"uses": {
			appendUsesPostgresResourceContext,
			[]string{"POSTGRES_HOST", "PGHOST"},
		},
		"dependency": {
			appendDependsOnPostgresResourceContext,
			[]string{"POSTGRES_DEP_LOCALHOST_HOST"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			Expect(sdk.RunErr(func(ctx *sdk.Context) error {
				provider, err := gcp.NewProvider(ctx, "gcp", &gcp.ProviderArgs{})
				if err != nil {
					return err
				}
				input := api.ResourceInput{
					Descriptor:  &api.ResourceDescriptor{Type: gcpApi.ResourceTypePostgresGcpCloudsql, Name: "pg"},
					StackParams: &api.StackParams{StackName: "svc", Environment: "staging"},
				}
				params := pApi.ProvisionParams{ParentStack: &pApi.ParentInfo{StackName: "parent"}}
				resp, _, err := runtime.RunComputeProcess(context.Background(), &runtime.Context{Pulumi: ctx}, api.Stack{Name: "svc"}, input, params,
					func(ctx *sdk.Context, stack api.Stack, input api.ResourceInput, c pApi.ComputeContextCollector, params pApi.ProvisionParams) (*api.ResourceOutput, error) {
						return &api.ResourceOutput{}, tc.appendContext(ctx, appendParams{
							stack:           stack,
							collector:       c,
							input:           input,
							provisionParams: params,
							dependency:      api.StackConfigDependencyResource{Name: "billing", Owner: "org/billing", Resource: "pg"},
							postgresName:    "pg--staging",
							gcpProvider:     provider,
							config:          &gcpApi.PostgresGcpCloudsqlConfig{},
							suffix:          "",
						})
					})
				if err != nil {
					return err
				}

				env := map[string]string{}
				for _, v := range resp.GetEnvVars() {
					env[v.GetName()] = v.GetValue()
				}
				for _, hostVar := range tc.hostVars {
					Expect(env).To(HaveKeyWithValue(hostVar, "127.0.0.1"))
				}

				Expect(resp.GetTplExtensions()).To(HaveLen(1))
				Expect(resp.GetTplExtensions()[0].GetValues()).To(HaveKeyWithValue("host", "127.0.0.1"))
				return nil
			}, sdk.WithMocks("proj", "stack", noopMocks{}))).To(Succeed())
		})
	}
}
