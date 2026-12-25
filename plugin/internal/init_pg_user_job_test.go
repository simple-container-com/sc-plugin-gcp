// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"testing"

	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

func TestInitDbUserImageAndScript_DefaultIsUnchanged(t *testing.T) {
	RegisterTestingT(t)
	image, script := initDbUserImageAndScript("", "app", "svc")
	Expect(image).To(Equal("alpine:latest"))
	// Literal copy of the released script: any drift replaces every existing Job.
	Expect(script).To(Equal("\nset -e;\napk add --no-cache postgresql-client;\n" +
		"psql -h localhost -U postgres -d app -c 'GRANT pg_read_all_data TO \"svc\";';\n" +
		"psql -h localhost -U postgres -d app -c 'GRANT pg_write_all_data TO \"svc\";';\n            "))
}

func TestInitDbUserImageAndScript_CustomImageInstallsNothing(t *testing.T) {
	RegisterTestingT(t)
	image, script := initDbUserImageAndScript("registry.example.com/postgres:17-alpine@sha256:abc", "app", "svc")
	Expect(image).To(Equal("registry.example.com/postgres:17-alpine@sha256:abc"))
	Expect(script).NotTo(ContainSubstring("apk"))
	Expect(script).To(ContainSubstring("command -v psql;"))
	Expect(script).To(ContainSubstring(`GRANT pg_write_all_data TO "svc"`))
}

func TestPostgresConfig_InitImageParses(t *testing.T) {
	RegisterTestingT(t)
	var cfg gcpApi.PostgresGcpCloudsqlConfig
	Expect(yaml.Unmarshal([]byte("initImage: postgres:17-alpine\n"), &cfg)).To(Succeed())
	Expect(cfg.InitImage).NotTo(BeNil())
	Expect(*cfg.InitImage).To(Equal("postgres:17-alpine"))
}
