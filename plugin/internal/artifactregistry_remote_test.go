// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"sync"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi-gcp/sdk/v8/go/gcp"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const (
	arTestRepo     = "artifact-registry--staging"
	arTestURL      = "europe-north1-docker.pkg.dev/p/artifact-registry--staging"
	arTestRepoType = "gcp:artifactregistry/repository:Repository"
	arTestGrant    = "gcp:secretmanager/secretIamMember:SecretIamMember"
)

type arMocks struct{ runMocks }

func (m *arMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	if args.Token == "gcp:organizations/getProject:getProject" {
		return resource.PropertyMap{"number": resource.NewStringProperty("123456")}, nil
	}
	return args.Args, nil
}

func runRegistry(t *testing.T, cfg *gcpApi.ArtifactRegistryConfig) (*arMocks, map[string]string, error) {
	t.Helper()
	cfg.ProjectId = "p"
	setGlobalServicesAPIClient(newMockServicesAPIClient())
	t.Cleanup(resetGlobalServicesAPIClient)
	mocks := &arMocks{}
	exports := map[string]string{}
	var mu sync.Mutex
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		provider, err := gcp.NewProvider(ctx, "gcp", &gcp.ProviderArgs{})
		if err != nil {
			return err
		}
		_, err = ArtifactRegistry(ctx, api.Stack{Name: "infra"}, api.ResourceInput{
			Descriptor:  &api.ResourceDescriptor{Type: gcpApi.ResourceTypeArtifactRegistry, Name: "artifact-registry", Config: api.Config{Config: cfg}},
			StackParams: &api.StackParams{StackName: "scc", Environment: "staging"},
		}, pApi.ProvisionParams{Log: logger.New(), Provider: provider})
		if err != nil {
			return err
		}
		for k, v := range ctx.GetCurrentExportMap() {
			k := k
			if out, ok := v.(pulumi.StringOutput); ok {
				out.ApplyT(func(s string) string {
					mu.Lock()
					defer mu.Unlock()
					exports[k] = s
					return s
				})
			}
		}
		return nil
	}, pulumi.WithMocks("p", "s", mocks))
	return mocks, exports, err
}

func repoInputs(m *arMocks) resource.PropertyMap {
	repos := m.byType(arTestRepoType)
	Expect(repos).To(HaveLen(1))
	return repos[0].Inputs
}

func propKeys(pm resource.PropertyMap) []string {
	return lo.Map(lo.Keys(pm), func(k resource.PropertyKey, _ int) string { return string(k) })
}

// Live STANDARD repositories must see the exact same Repository inputs and
// resource set as before remote support, or every existing stack plans a diff.
func TestArtifactRegistry_StandardInputsUnchanged(t *testing.T) {
	RegisterTestingT(t)
	for _, immutable := range []*bool{nil, lo.ToPtr(false), lo.ToPtr(true)} {
		m, exports, err := runRegistry(t, &gcpApi.ArtifactRegistryConfig{
			Location: "europe-north1",
			Docker:   &gcpApi.DockerConfig{ImmutableTags: immutable},
		})
		Expect(err).ToNot(HaveOccurred())
		in := repoInputs(m)
		Expect(propKeys(in)).To(ConsistOf("repositoryId", "location", "project", "labels", "format", "dockerConfig"))
		Expect(in["repositoryId"].StringValue()).To(Equal(arTestRepo))
		Expect(in["location"].StringValue()).To(Equal("europe-north1"))
		Expect(in["project"].StringValue()).To(Equal("p"))
		Expect(in["format"].StringValue()).To(Equal("DOCKER"))
		Expect(in["dockerConfig"]).To(Equal(resource.NewObjectProperty(resource.PropertyMap{
			"immutableTags": resource.NewBoolProperty(lo.FromPtr(immutable)),
		})))
		Expect(m.byType("gcp:serviceaccount/account:Account")).To(HaveLen(2))
		Expect(m.byType("gcp:artifactregistry/repositoryIamMember:RepositoryIamMember")).To(HaveLen(2))
		Expect(m.byType("gcp:serviceaccount/key:Key")).To(HaveLen(2))
		Expect(m.byType(arTestGrant)).To(BeEmpty())
		Expect(m.resources).To(HaveLen(8), "provider + repository + 2x(account, iam member, key)")
		Expect(exports).To(HaveKeyWithValue(arTestRepo+"-url", arTestURL))
	}
}

func TestArtifactRegistry_RemoteDockerHub(t *testing.T) {
	RegisterTestingT(t)
	m, exports, err := runRegistry(t, &gcpApi.ArtifactRegistryConfig{
		Location:           "europe-north1",
		ServiceAccountKeys: lo.ToPtr(false),
		Remote: &gcpApi.ArtifactRegistryRemote{
			Description: "Docker Hub proxy",
			Docker:      &gcpApi.ArtifactRegistryRemoteDocker{PublicRepository: "docker_hub"},
		},
	})
	Expect(err).ToNot(HaveOccurred())
	in := repoInputs(m)
	Expect(propKeys(in)).To(ConsistOf("repositoryId", "location", "project", "labels", "format", "mode", "remoteRepositoryConfig"))
	Expect(in["mode"].StringValue()).To(Equal("REMOTE_REPOSITORY"))
	Expect(in["format"].StringValue()).To(Equal("DOCKER"))
	Expect(in["remoteRepositoryConfig"]).To(Equal(resource.NewObjectProperty(resource.PropertyMap{
		"description": resource.NewStringProperty("Docker Hub proxy"),
		"dockerRepository": resource.NewObjectProperty(resource.PropertyMap{
			"publicRepository": resource.NewStringProperty("DOCKER_HUB"),
		}),
	})))
	Expect(exports).To(HaveKeyWithValue(arTestRepo+"-url", arTestURL), "same URL shape as a standard Docker repository")
	Expect(m.byType("gcp:artifactregistry/repositoryIamMember:RepositoryIamMember")).To(HaveLen(2), "admin and reader SAs stay")
	Expect(m.byType("gcp:serviceaccount/key:Key")).To(BeEmpty())
	Expect(m.byType(arTestGrant)).To(BeEmpty(), "anonymous upstream needs no secret grant")
}

func TestArtifactRegistry_RemoteCustomUpstream(t *testing.T) {
	RegisterTestingT(t)
	m, _, err := runRegistry(t, &gcpApi.ArtifactRegistryConfig{
		Location: "europe-north1",
		Remote: &gcpApi.ArtifactRegistryRemote{
			Docker:                    &gcpApi.ArtifactRegistryRemoteDocker{CustomRepository: "https://ghcr.io"},
			DisableUpstreamValidation: lo.ToPtr(true),
		},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(repoInputs(m)["remoteRepositoryConfig"]).To(Equal(resource.NewObjectProperty(resource.PropertyMap{
		"commonRepository":          resource.NewObjectProperty(resource.PropertyMap{"uri": resource.NewStringProperty("https://ghcr.io")}),
		"disableUpstreamValidation": resource.NewBoolProperty(true),
	})))
}

func TestArtifactRegistry_RemoteUpstreamCredentials(t *testing.T) {
	RegisterTestingT(t)
	const ver = "projects/sec-proj/secrets/dockerhub-token/versions/3"
	m, _, err := runRegistry(t, &gcpApi.ArtifactRegistryConfig{
		Location: "europe-north1",
		Remote: &gcpApi.ArtifactRegistryRemote{
			Docker:              &gcpApi.ArtifactRegistryRemoteDocker{PublicRepository: "DOCKER_HUB"},
			UpstreamCredentials: &gcpApi.ArtifactRegistryUpstreamCredentials{Username: "scbot", PasswordSecretVersion: ver},
		},
	})
	Expect(err).ToNot(HaveOccurred())
	rc := repoInputs(m)["remoteRepositoryConfig"].ObjectValue()
	Expect(rc["upstreamCredentials"]).To(Equal(resource.NewObjectProperty(resource.PropertyMap{
		"usernamePasswordCredentials": resource.NewObjectProperty(resource.PropertyMap{
			"username":              resource.NewStringProperty("scbot"),
			"passwordSecretVersion": resource.NewStringProperty(ver),
		}),
	})))
	grants := m.byType(arTestGrant)
	Expect(grants).To(HaveLen(1))
	g := grants[0].Inputs
	Expect(g["project"].StringValue()).To(Equal("sec-proj"))
	Expect(g["secretId"].StringValue()).To(Equal("dockerhub-token"))
	Expect(g["role"].StringValue()).To(Equal("roles/secretmanager.secretAccessor"))
	Expect(g["member"].StringValue()).To(Equal("serviceAccount:service-123456@gcp-sa-artifactregistry.iam.gserviceaccount.com"))
	repo := m.byType(arTestRepoType)[0]
	Expect(repo.RegisterRPC.GetDependencies()).To(ContainElement(ContainSubstring(arTestRepo+"-upstream-secret-accessor")),
		"the API validates upstream credentials at create, so the grant must exist first")
}

func TestArtifactRegistry_RemoteRejectedBeforeAnyResource(t *testing.T) {
	RegisterTestingT(t)
	m, _, err := runRegistry(t, &gcpApi.ArtifactRegistryConfig{
		Location: "europe-north1",
		Public:   lo.ToPtr(true),
		Remote:   &gcpApi.ArtifactRegistryRemote{Docker: &gcpApi.ArtifactRegistryRemoteDocker{PublicRepository: "DOCKER_HUB"}},
	})
	Expect(err).To(MatchError(ContainSubstring("public: true is not allowed on a remote repository")))
	Expect(m.byType(arTestRepoType)).To(BeEmpty())
	Expect(m.resources).To(HaveLen(1), "only the test provider")
}
