// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
)

func TestGkeAutopilotResource_CaddyStorageAuth(t *testing.T) {
	for mode, want := range map[string]struct{ key, workloadIdentity bool }{
		"":                               {key: true},
		CaddyStorageAuthKey:              {key: true},
		CaddyStorageAuthPrepare:          {key: true, workloadIdentity: true},
		CaddyStorageAuthWorkloadIdentity: {workloadIdentity: true},
	} {
		t.Run(mode, func(t *testing.T) {
			RegisterTestingT(t)
			r := &GkeAutopilotResource{CaddyStorageAuth: mode}
			Expect(r.ValidateCaddyStorageAuth()).To(Succeed())
			Expect(r.CaddyUsesKey()).To(Equal(want.key))
			Expect(r.CaddyUsesWorkloadIdentity()).To(Equal(want.workloadIdentity))
		})
	}
	RegisterTestingT(t)
	Expect((&GkeAutopilotResource{CaddyStorageAuth: "WorkloadIdentity"}).ValidateCaddyStorageAuth()).ToNot(Succeed())
}
