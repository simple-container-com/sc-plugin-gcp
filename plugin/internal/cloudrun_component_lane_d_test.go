// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
)

func notifierLikeRaw() map[string]any {
	return map[string]any{
		"image":      "europe-north1-docker.pkg.dev/p/r/notifier:1",
		"signingKey": "jwt",
		"storage":    "notifier-state",
		"secrets":    map[string]any{"NOTIFIER_CHANNEL_SECRETS": "{\"ops\":\"hmac\"}"},
		"env":        map[string]any{"GOEMBEDB_S3_BUCKET": "aws"},
		"cloudrun": map[string]any{
			"invoker": "public-iam-disabled",
			"storage": map[string]any{"type": "gcs"},
			"env":     map[string]any{"GOEMBEDB_S3_BUCKET": "", "GOEMBEDB_GCS_BUCKET": "notifier-state--staging"},
			"roles":   []any{},
		},
	}
}

func TestParseCloudrunComponentRaw_NotifierDefaultsShape(t *testing.T) {
	RegisterTestingT(t)
	spec, err := parseCloudrunComponentRaw(notifierLikeRaw())
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(HaveKeyWithValue("NOTIFIER_CHANNEL_SECRETS", "{\"ops\":\"hmac\"}"))
	Expect(spec.Env).ToNot(HaveKey("NOTIFIER_CHANNEL_SECRETS"))
	Expect(spec.Extras.Roles).To(BeEmpty())
	Expect(spec.Env).To(HaveKeyWithValue("STORAGE_TYPE", "gcs"), "cloudrun.storage still applies over a string storage")
	Expect(spec.Env).ToNot(HaveKey("STORAGE_BUCKET"), "a resource name is not a bucket name")
	Expect(spec.Env).ToNot(HaveKey("GOEMBEDB_S3_BUCKET"))
}

func TestParseCloudrunComponentRaw_NotifierDefaultsShapeNegative(t *testing.T) {
	RegisterTestingT(t)
	raw := notifierLikeRaw()
	raw["secrets"] = map[string]any{"NOTIFIER_CHANNEL_SECRETS": map[string]any{"ops": "hmac"}}
	_, err := parseCloudrunComponentRaw(raw)
	Expect(err).To(MatchError(ContainSubstring("NOTIFIER_CHANNEL_SECRETS")))

	raw = notifierLikeRaw()
	raw["cloudrun"].(map[string]any)["roles"] = []any{"logging.viewer"}
	_, err = parseCloudrunComponentRaw(raw)
	Expect(err).To(MatchError(ContainSubstring("logging.viewer")))
}

func TestCloudrunComponent_DefaultSecretsBoundAsSecretKeyRef(t *testing.T) {
	RegisterTestingT(t)
	mocks, _, _, err := runComponent(t, notifierLikeRaw())
	Expect(err).ToNot(HaveOccurred())
	var ids []string
	for _, r := range mocks.byType("gcp:secretmanager/secret:Secret") {
		ids = append(ids, r.Inputs["secretId"].StringValue())
	}
	Expect(ids).To(ContainElement(HaveSuffix("-NOTIFIER_CHANNEL_SECRETS")))
	Expect(mocks.byType("gcp:projects/iAMMember:IAMMember")).To(BeEmpty(), "roles: [] grants nothing project-wide")
}

func selfTokenCreatorGrants(m *runMocks) []string {
	var out []string
	for _, r := range m.byType("gcp:serviceaccount/iAMMember:IAMMember") {
		out = append(out, r.Inputs["role"].StringValue()+" "+r.Inputs["member"].StringValue())
	}
	return out
}

func TestCloudrunComponent_SelfTokenCreator(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	raw["cloudrun"].(map[string]any)["selfTokenCreator"] = true
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	grants := selfTokenCreatorGrants(mocks)
	Expect(grants).To(HaveLen(1))
	Expect(grants[0]).To(HavePrefix(serviceAccountTokenCreatorRole + " serviceAccount:sc-"))
	for _, r := range mocks.byType("gcp:projects/iAMMember:IAMMember") {
		Expect(r.Inputs["role"].StringValue()).ToNot(Equal(serviceAccountTokenCreatorRole), "never project-wide")
	}

	mocks, _, _, err = runComponent(t, observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())
	Expect(selfTokenCreatorGrants(mocks)).To(BeEmpty())
}

func TestServiceIgnoredFields(t *testing.T) {
	RegisterTestingT(t)
	Expect(serviceIgnoredFields).To(Equal([]string{"scaling"}), "template.scaling must stay managed")
}
