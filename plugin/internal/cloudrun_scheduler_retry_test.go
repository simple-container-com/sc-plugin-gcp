// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
)

// A zero retryCount must not send retryConfig {retryCount: 0}: the provider
// drops the zero, GCP keeps no retryConfig, and the job plans an update on every
// provision. Non-zero counts are sent exactly as before.
func TestCloudrunScheduler_RetryConfig(t *testing.T) {
	RegisterTestingT(t)
	zeroBlock := resource.NewObjectProperty(resource.PropertyMap{
		"retryCount":         resource.NewNumberProperty(0),
		"minBackoffDuration": resource.NewStringProperty("5s"),
	})
	for _, c := range []struct {
		name  string
		count any
		want  resource.PropertyValue
	}{
		{"unset", nil, zeroBlock},
		{"zero", float64(0), zeroBlock},
		{"three", float64(3), resource.NewObjectProperty(resource.PropertyMap{"retryCount": resource.NewNumberProperty(3)})},
	} {
		raw := observatoryLikeRaw()
		sched := raw["cloudrun"].(map[string]any)["schedules"].([]any)[0].(map[string]any)
		if c.count != nil {
			sched["retryCount"] = c.count
		}
		mocks, _, _, err := runComponent(t, raw)
		Expect(err).ToNot(HaveOccurred(), c.name)
		jobs := mocks.byType("gcp:cloudscheduler/job:Job")
		Expect(jobs).To(HaveLen(1), c.name)
		Expect(jobs[0].Inputs["retryConfig"]).To(Equal(c.want), c.name)
	}
}
