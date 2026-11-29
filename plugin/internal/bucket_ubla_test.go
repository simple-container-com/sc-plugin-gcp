// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/samber/lo"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestGcpBucketArgs_UniformBucketLevelAccess(t *testing.T) {
	RegisterTestingT(t)
	Expect(gcpBucketArgs(&gcpApi.GcpBucket{Location: "eu"}, "b").UniformBucketLevelAccess).To(BeNil(), "existing buckets must plan no change")
	Expect(gcpBucketArgs(&gcpApi.GcpBucket{Location: "eu", UniformBucketLevelAccess: lo.ToPtr(true)}, "b").UniformBucketLevelAccess).ToNot(BeNil())
}
