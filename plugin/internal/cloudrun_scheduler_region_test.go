// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestCloudrunComponent_SchedulerRegionOverride(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	raw["cloudrun"].(map[string]any)["schedulerRegion"] = "europe-west4"
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	jobs := mocks.byType("gcp:cloudscheduler/job:Job")
	Expect(jobs).To(HaveLen(1))
	Expect(jobs[0].Inputs["region"].StringValue()).To(Equal("europe-west4"), "Cloud Scheduler has no europe-north1; jobs must be placeable elsewhere")
	Expect(mocks.byType("gcp:cloudrunv2/service:Service")[0].Inputs["location"].StringValue()).To(Equal("europe-west1"), "the service stays in the template region")
}

func TestBuildComponentRunSpec_SchedulerRegionPrecedence(t *testing.T) {
	RegisterTestingT(t)
	in := componentInput(observatoryLikeRaw())
	tpl := *in.Descriptor.Config.Config.(*gcpApi.CloudRunTemplate)
	spec, err := parseCloudrunComponentRaw(observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())

	Expect(buildComponentRunSpec(in, &tpl, spec).SchedulerRegion).To(BeEmpty(), "unset falls back to the service region")

	tpl.SchedulerRegion = "europe-west1"
	Expect(buildComponentRunSpec(in, &tpl, spec).SchedulerRegion).To(Equal("europe-west1"))

	spec.Extras.SchedulerRegion = "europe-central2"
	Expect(buildComponentRunSpec(in, &tpl, spec).SchedulerRegion).To(Equal("europe-central2"), "the per-service knob wins")
}
