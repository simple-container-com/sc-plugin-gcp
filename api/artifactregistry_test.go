// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"strings"
	"testing"
)

func TestArtifactRegistryConfig_ValidateRemote(t *testing.T) {
	yes, no := true, false
	domain := "registry.example.com"
	hub := func() *ArtifactRegistryRemote {
		return &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{PublicRepository: "DOCKER_HUB"}}
	}
	creds := func(u, p string) *ArtifactRegistryRemote {
		r := hub()
		r.UpstreamCredentials = &ArtifactRegistryUpstreamCredentials{Username: u, PasswordSecretVersion: p}
		return r
	}
	for _, c := range []struct {
		name string
		cfg  ArtifactRegistryConfig
		want string
	}{
		{"standard untouched", ArtifactRegistryConfig{Docker: &DockerConfig{ImmutableTags: &yes}, Public: &yes, Domain: &domain}, ""},
		{"docker hub", ArtifactRegistryConfig{Remote: hub()}, ""},
		{"docker hub lowercase", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{PublicRepository: "docker_hub"}}}, ""},
		{"custom", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{CustomRepository: "https://ghcr.io"}}}, ""},
		{"public false ok", ArtifactRegistryConfig{Public: &no, Remote: hub()}, ""},
		{"cleanup ok", ArtifactRegistryConfig{CleanupPolicies: &[]ArtifactRegistryCleanupPolicy{}, Remote: hub()}, ""},
		{"credentials", ArtifactRegistryConfig{Remote: creds("bot", "projects/p/secrets/s/versions/latest")}, ""},
		{"top-level docker", ArtifactRegistryConfig{Docker: &DockerConfig{}, Remote: hub()}, "top-level docker block"},
		{"public", ArtifactRegistryConfig{Public: &yes, Remote: hub()}, "public: true"},
		{"domain", ArtifactRegistryConfig{Domain: &domain, Remote: hub()}, "domain is not supported"},
		{"basicAuth", ArtifactRegistryConfig{BasicAuth: &RegistryBasicAuth{}, Remote: hub()}, "basicAuth"},
		{"no docker", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{}}, "remote.docker is required"},
		{"empty docker", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{}}}, "set publicRepository"},
		{"both", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{PublicRepository: "DOCKER_HUB", CustomRepository: "https://x"}}}, "mutually exclusive"},
		{"unknown public", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{PublicRepository: "QUAY"}}}, "only DOCKER_HUB"},
		{"http custom", ArtifactRegistryConfig{Remote: &ArtifactRegistryRemote{Docker: &ArtifactRegistryRemoteDocker{CustomRepository: "http://x"}}}, "https://"},
		{"creds no user", ArtifactRegistryConfig{Remote: creds("", "projects/p/secrets/s/versions/1")}, "both required"},
		{"creds no secret", ArtifactRegistryConfig{Remote: creds("bot", "")}, "both required"},
		{"creds short secret", ArtifactRegistryConfig{Remote: creds("bot", "dockerhub-token")}, "projects/<project>/secrets"},
	} {
		err := c.cfg.Validate()
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: want valid, got %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want error containing %q, got %v", c.name, c.want, err)
		}
	}
}
