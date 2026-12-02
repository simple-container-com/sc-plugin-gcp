// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"regexp"
	"strings"

	"github.com/pkg/errors"
	"github.com/simple-container-com/api/pkg/api"
)

const (
	ResourceTypeArtifactRegistry      = "gcp-artifact-registry"
	ResourceTypeRemoteDockerImagePush = "gcp-docker-image-push"
)

type ArtifactRegistryConfig struct {
	Credentials `json:",inline" yaml:",inline"`
	Location    string             `json:"location" yaml:"location"`
	Public      *bool              `json:"public,omitempty" yaml:"public,omitempty"`
	Docker      *DockerConfig      `json:"docker,omitempty" yaml:"docker,omitempty"`
	Domain      *string            `json:"domain" yaml:"domain"`
	BasicAuth   *RegistryBasicAuth `json:"basicAuth,omitempty" yaml:"basicAuth,omitempty"`

	// CleanupPolicies declares image retention for the repository.
	//
	// The provider treats cleanupPolicies as authoritative (unlike labels, whose
	// schema documents itself as non-authoritative), so a repository resource
	// that does not declare it will CLEAR any policy set by another tool on the
	// next provision. Leaving this empty therefore means "SC does not manage
	// retention", and SC preserves whatever is configured out of band rather
	// than deleting it. See ManagesCleanupPolicies.
	// A POINTER so that "absent" and "declared empty" stay distinguishable.
	// The placeholder resolver deep-copies configs by reflection and calls
	// reflect.MakeSlice for every slice kind, so a nil SLICE arrives as an empty
	// one and the difference is destroyed; its pointer branch returns early on
	// nil, so a nil POINTER survives. Without that, `cleanupPolicies: []` could
	// not mean "managed, and I want none", and removing policies from config
	// would silently leave the live ones in place forever.
	CleanupPolicies *[]ArtifactRegistryCleanupPolicy `json:"cleanupPolicies,omitempty" yaml:"cleanupPolicies,omitempty"`

	// CleanupPolicyDryRun evaluates the policies and reports what they would
	// delete without deleting it. Only meaningful alongside CleanupPolicies.
	CleanupPolicyDryRun *bool `json:"cleanupPolicyDryRun,omitempty" yaml:"cleanupPolicyDryRun,omitempty"`

	// Remote makes the repository a REMOTE_REPOSITORY that proxies and caches an
	// upstream registry. Unset keeps a STANDARD repository.
	Remote *ArtifactRegistryRemote `json:"remote,omitempty" yaml:"remote,omitempty"`

	// ServiceAccountKeys: unset or true mints a JSON key for the admin and reader
	// service accounts (exported as <type>-<registry>-sa-key). false creates the
	// accounts without keys, for projects that enforce
	// iam.disableServiceAccountKeyCreation or its managed variant.
	ServiceAccountKeys *bool `json:"serviceAccountKeys,omitempty" yaml:"serviceAccountKeys,omitempty"`
}

// CreatesServiceAccountKeys reports whether the registry's service accounts get keys.
func (c *ArtifactRegistryConfig) CreatesServiceAccountKeys() bool {
	return c.ServiceAccountKeys == nil || *c.ServiceAccountKeys
}

// ManagesCleanupPolicies reports whether retention is declared here. When it is
// not, the caller must tell Pulumi to ignore the field rather than send an empty
// value, which is the difference between "not managed" and "delete the policy".
func (c *ArtifactRegistryConfig) ManagesCleanupPolicies() bool {
	return c.CleanupPolicies != nil
}

// DeclaredCleanupPolicies returns the declared retention, or nil when SC does
// not manage it. An explicitly empty list is "managed, and empty", which is how
// retention is removed.
func (c *ArtifactRegistryConfig) DeclaredCleanupPolicies() []ArtifactRegistryCleanupPolicy {
	if c.CleanupPolicies == nil {
		return nil
	}
	return *c.CleanupPolicies
}

// ArtifactRegistryCleanupPolicy mirrors a single Artifact Registry cleanup
// policy. Durations are the API's second-suffixed form, e.g. "2592000s".
type ArtifactRegistryCleanupPolicy struct {
	// Name identifies the policy within the repository.
	Name string `json:"name" yaml:"name"`
	// Action is DELETE or KEEP (case-insensitive).
	Action    string                                  `json:"action" yaml:"action"`
	Condition *ArtifactRegistryCleanupPolicyCondition `json:"condition,omitempty" yaml:"condition,omitempty"`
	// MostRecentVersions retains a minimum number of versions. KEEP only.
	MostRecentVersions *ArtifactRegistryCleanupMostRecentVersions `json:"mostRecentVersions,omitempty" yaml:"mostRecentVersions,omitempty"`
}

type ArtifactRegistryCleanupPolicyCondition struct {
	// TagState is TAGGED, UNTAGGED or ANY.
	TagState string `json:"tagState,omitempty" yaml:"tagState,omitempty"`
	// OlderThan / NewerThan are durations, e.g. "2592000s" for 30 days.
	OlderThan           string   `json:"olderThan,omitempty" yaml:"olderThan,omitempty"`
	NewerThan           string   `json:"newerThan,omitempty" yaml:"newerThan,omitempty"`
	TagPrefixes         []string `json:"tagPrefixes,omitempty" yaml:"tagPrefixes,omitempty"`
	PackageNamePrefixes []string `json:"packageNamePrefixes,omitempty" yaml:"packageNamePrefixes,omitempty"`
	VersionNamePrefixes []string `json:"versionNamePrefixes,omitempty" yaml:"versionNamePrefixes,omitempty"`
}

type ArtifactRegistryCleanupMostRecentVersions struct {
	KeepCount           *int     `json:"keepCount,omitempty" yaml:"keepCount,omitempty"`
	PackageNamePrefixes []string `json:"packageNamePrefixes,omitempty" yaml:"packageNamePrefixes,omitempty"`
}

// ArtifactRegistryRemote configures a remote repository. Only Docker upstreams
// are supported.
type ArtifactRegistryRemote struct {
	Description string                        `json:"description,omitempty" yaml:"description,omitempty"`
	Docker      *ArtifactRegistryRemoteDocker `json:"docker,omitempty" yaml:"docker,omitempty"`
	// UpstreamCredentials: unset pulls the upstream anonymously.
	UpstreamCredentials       *ArtifactRegistryUpstreamCredentials `json:"upstreamCredentials,omitempty" yaml:"upstreamCredentials,omitempty"`
	DisableUpstreamValidation *bool                                `json:"disableUpstreamValidation,omitempty" yaml:"disableUpstreamValidation,omitempty"`
}

// ArtifactRegistryRemoteDocker names the upstream: exactly one of
// PublicRepository (DOCKER_HUB) or CustomRepository (an https:// registry URI).
type ArtifactRegistryRemoteDocker struct {
	PublicRepository string `json:"publicRepository,omitempty" yaml:"publicRepository,omitempty"`
	CustomRepository string `json:"customRepository,omitempty" yaml:"customRepository,omitempty"`
}

// ArtifactRegistryUpstreamCredentials authenticates to the upstream. The
// password is a Secret Manager version, never a literal.
type ArtifactRegistryUpstreamCredentials struct {
	Username              string `json:"username" yaml:"username"`
	PasswordSecretVersion string `json:"passwordSecretVersion" yaml:"passwordSecretVersion"`
}

const RemoteDockerHub = "DOCKER_HUB"

var secretVersionRe = regexp.MustCompile(`^projects/([^/]+)/secrets/([^/]+)/versions/([^/]+)$`)

// ParseSecretVersion splits projects/P/secrets/S/versions/V.
func ParseSecretVersion(v string) (project, secret, version string, ok bool) {
	m := secretVersionRe.FindStringSubmatch(v)
	if m == nil {
		return "", "", "", false
	}
	return m[1], m[2], m[3], true
}

// IsRemote reports whether the repository is a remote (proxy) repository.
func (c *ArtifactRegistryConfig) IsRemote() bool {
	return c.Remote != nil
}

// Validate rejects remote-repository settings the API would refuse or that make
// no sense on a proxy. Standard repositories are not checked here.
func (c *ArtifactRegistryConfig) Validate() error {
	r := c.Remote
	if r == nil {
		return nil
	}
	if c.Docker != nil {
		return errors.New("remote: the top-level docker block applies to standard repositories only (immutableTags); " +
			"a remote repository takes its format from remote.docker, so remove the top-level docker block")
	}
	if c.Public != nil && *c.Public {
		return errors.New("remote: public: true is not allowed on a remote repository; " +
			"anyone could pull the upstream through this project at its cost")
	}
	if c.Domain != nil {
		return errors.New("remote: domain is not supported on a remote repository; pull from <location>-docker.pkg.dev directly")
	}
	if c.BasicAuth != nil {
		return errors.New("remote: basicAuth is not supported on a remote repository (it only applies with domain)")
	}
	if r.Docker == nil {
		return errors.New("remote: remote.docker is required (only Docker remote repositories are supported)")
	}
	pub, custom := strings.TrimSpace(r.Docker.PublicRepository), strings.TrimSpace(r.Docker.CustomRepository)
	switch {
	case pub == "" && custom == "":
		return errors.Errorf("remote.docker: set publicRepository: %s or customRepository: https://<registry>", RemoteDockerHub)
	case pub != "" && custom != "":
		return errors.New("remote.docker: publicRepository and customRepository are mutually exclusive")
	case pub != "" && !strings.EqualFold(pub, RemoteDockerHub):
		return errors.Errorf("remote.docker.publicRepository: only %s is supported, got %q", RemoteDockerHub, pub)
	case custom != "" && !strings.HasPrefix(custom, "https://"):
		return errors.Errorf("remote.docker.customRepository must be an https:// URI, got %q", custom)
	}
	if cr := r.UpstreamCredentials; cr != nil {
		if strings.TrimSpace(cr.Username) == "" || strings.TrimSpace(cr.PasswordSecretVersion) == "" {
			return errors.New("remote.upstreamCredentials: username and passwordSecretVersion are both required; " +
				"remove the block to pull anonymously")
		}
		if _, _, _, ok := ParseSecretVersion(cr.PasswordSecretVersion); !ok {
			return errors.Errorf("remote.upstreamCredentials.passwordSecretVersion must be "+
				"projects/<project>/secrets/<secret>/versions/<version>, got %q", cr.PasswordSecretVersion)
		}
	}
	return nil
}

type RegistryBasicAuth struct {
	Username string `json:"username" yaml:"username"`
	Password string `json:"password" yaml:"password"`
}

type DockerConfig struct {
	ImmutableTags *bool `json:"immutableTags" yaml:"immutableTags"`
}

type RemoteImagePush struct {
	Credentials              `json:",inline" yaml:",inline"`
	RemoteImage              string            `json:"remoteImage" yaml:"remoteImage"`
	Name                     string            `json:"name" yaml:"name"`
	Tag                      string            `json:"tag" yaml:"tag"`
	ArtifactRegistryResource string            `json:"artifactRegistryResource" yaml:"artifactRegistryResource"`
	RegistryCredentials      *string           `json:"registryCredentials" yaml:"registryCredentials"` // TODO: support other registries' creds
	Platform                 api.ImagePlatform `json:"platform" yaml:"platform"`
}

func (i *RemoteImagePush) DependsOnResources() []api.ParentResourceDependency {
	return []api.ParentResourceDependency{
		{Name: i.ArtifactRegistryResource},
	}
}

func ArtifactRegistryConfigReadConfig(config *api.Config) (api.Config, error) {
	return api.ConvertConfig(config, &ArtifactRegistryConfig{})
}

func DockerRemoteImagePushReadConfig(config *api.Config) (api.Config, error) {
	return api.ConvertConfig(config, &RemoteImagePush{})
}
