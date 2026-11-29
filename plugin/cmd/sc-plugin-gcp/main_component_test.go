// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package main

import (
	"context"
	"testing"

	. "github.com/onsi/gomega"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestSchema_CloudrunSupportsComponents(t *testing.T) {
	RegisterTestingT(t)
	resp, err := (&gcpPlugin{}).Schema(context.Background(), &scpluginv1.SchemaRequest{})
	Expect(err).ToNot(HaveOccurred())
	Expect(resp.GetSupportsComponent()).To(ConsistOf(gcpApi.TemplateTypeGcpCloudrun))
	Expect(resp.GetResourceTypes()).To(ContainElements(resp.GetSupportsComponent()), "SupportsComponent must be a subset of ResourceTypes")
	Expect(resp.GetConfigRegeneratedTypes()).To(ConsistOf("gcp:secretmanager/secretVersion:SecretVersion"))
	Expect(resp.GetSafeToReplaceTypes()).To(BeEmpty(), "Cloud Run revisions are not Pulumi resources; nothing is revision-based here")
}

func TestDecodeCloudrunComponentRequest(t *testing.T) {
	RegisterTestingT(t)
	inputs := scPlugin.PlainToInputs(map[string]any{
		"credentials":              "",
		"projectId":                "proj-1",
		"region":                   "europe-west1",
		"artifactRegistryResource": "registry",
	})
	tpl, raw, err := decodeCloudrunComponentRequest(&scpluginv1.ProvisionRequest{
		Inputs:       inputs,
		ComponentRaw: []byte(`{"image":"img:1","cloudrun":{"maxInstances":2}}`),
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(tpl.ProjectId).To(Equal("proj-1"))
	Expect(tpl.Region).To(Equal("europe-west1"))
	Expect(raw).To(HaveKeyWithValue("image", "img:1"))
	Expect(raw["cloudrun"]).To(HaveKeyWithValue("maxInstances", 2.0))

	_, _, err = decodeCloudrunComponentRequest(&scpluginv1.ProvisionRequest{Inputs: inputs, ComponentRaw: []byte(`{not json`)})
	Expect(err).To(HaveOccurred())
	_, _, err = decodeCloudrunComponentRequest(&scpluginv1.ProvisionRequest{Inputs: inputs, ComponentRaw: []byte(`null`)})
	Expect(err).To(HaveOccurred())
}
