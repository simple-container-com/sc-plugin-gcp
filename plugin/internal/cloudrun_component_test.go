// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcp

import (
	"encoding/base64"
	"strings"
	"sync"
	"testing"

	. "github.com/onsi/gomega"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/samber/lo"
	"github.com/simple-container-com/api/pkg/api"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
)

const testRunURI = "https://svc-abc123-ew.a.run.app"

type runMocks struct {
	mu        sync.Mutex
	resources []pulumi.MockResourceArgs
}

func (m *runMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resources = append(m.resources, args)
	state := args.Inputs.Copy()
	switch args.TypeToken {
	case "gcp:cloudrunv2/service:Service":
		state["uri"] = resource.NewStringProperty(testRunURI)
	case "gcp:serviceaccount/account:Account":
		email := args.Inputs["accountId"].StringValue() + "@p.iam.gserviceaccount.com"
		state["email"] = resource.NewStringProperty(email)
		state["member"] = resource.NewStringProperty("serviceAccount:" + email)
	case "gcp:secretmanager/secretVersion:SecretVersion":
		state["version"] = resource.NewStringProperty("7")
	}
	return args.Name + "-id", state, nil
}

func (m *runMocks) Call(args pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return args.Args, nil
}

func (m *runMocks) byType(t string) []pulumi.MockResourceArgs {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []pulumi.MockResourceArgs
	for _, r := range m.resources {
		if r.TypeToken == t {
			out = append(out, r)
		}
	}
	return out
}

func observatoryLikeRaw() map[string]any {
	return map[string]any{
		"deployTo":   "run",
		"image":      "simplecontainer/sc-component-observatory:2026.11.29",
		"signingKey": "jwt-signing-key",
		"secrets":    map[string]any{"OBSERVATORY_OPERATOR_PASSWORD": "pw", "SERVICE_JWT_SECRET": "operator-wins"},
		"env": map[string]any{
			"USE_GOEMBEDB":       "1",
			"GOEMBEDB_S3_BUCKET": "aws-bucket",
			"STORAGE_BUCKET":     "obs-bucket",
		},
		"storage":   map[string]any{"type": "s3", "bucket": "ignored-by-explicit-env", "sqlitePath": "/tmp/x"},
		"maxMemory": float64(1024),
		"timeout":   float64(120),
		"cloudExtras": map[string]any{
			"lambdaSchedules": []any{map[string]any{"name": "hc-tick", "expression": "rate(5 minutes)"}},
			"awsRoles":        []any{"s3:GetObject"},
		},
		"cloudrun": map[string]any{
			"storage": map[string]any{"type": "gcs"},
			"env": map[string]any{
				"GOEMBEDB_S3_BUCKET":  "",
				"GOEMBEDB_GCS_BUCKET": "obs-bucket",
			},
			"roles":       []any{"roles/logging.viewer", "roles/monitoring.viewer"},
			"bucketRoles": []any{map[string]any{"bucket": "obs-bucket", "role": "roles/storage.objectAdmin"}},
			"schedules": []any{map[string]any{
				"name":     "hc-tick",
				"cron":     "*/5 * * * *",
				"path":     "/api/v1/scheduler/healthcheck/tick",
				"body":     "{}",
				"appToken": "sched-jwt",
			}},
		},
	}
}

func TestParseCloudrunComponentRaw_Overlay(t *testing.T) {
	RegisterTestingT(t)
	spec, err := parseCloudrunComponentRaw(observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())

	Expect(spec.Image).To(Equal("simplecontainer/sc-component-observatory:2026.11.29"))
	Expect(spec.Env).To(HaveKeyWithValue("STORAGE_TYPE", "gcs"), "cloudrun.storage must override the AWS storage.type default")
	Expect(spec.Env).To(HaveKeyWithValue("STORAGE_BUCKET", "obs-bucket"), "explicit env wins over the storage block")
	Expect(spec.Env).To(HaveKeyWithValue("STORAGE_SQLITE_PATH", "/tmp/x"))
	Expect(spec.Env).To(HaveKeyWithValue("GOEMBEDB_GCS_BUCKET", "obs-bucket"))
	Expect(spec.Env).ToNot(HaveKey("GOEMBEDB_S3_BUCKET"), "empty cloudrun.env value removes the key")
	Expect(spec.Secrets).To(HaveKeyWithValue("SERVICE_JWT_SECRET", "operator-wins"), "explicit secrets win over signingKey")
	Expect(spec.Secrets).To(HaveKeyWithValue("OBSERVATORY_OPERATOR_PASSWORD", "pw"))
	Expect(spec.Env).ToNot(HaveKey("SERVICE_JWT_SECRET"))

	Expect(spec.Extras.Memory).To(Equal("1024Mi"))
	Expect(*spec.Extras.Timeout).To(Equal(120))
	Expect(*spec.Extras.MaxInstances).To(Equal(1), "components default to one instance")
	Expect(*spec.Extras.MinInstances).To(Equal(0))
	Expect(*spec.Extras.Concurrency).To(Equal(80))
	Expect(*spec.Extras.CPUIdle).To(BeTrue())
	Expect(spec.Extras.Schedules).To(HaveLen(1))
	Expect(spec.Extras.Roles).To(ConsistOf("roles/logging.viewer", "roles/monitoring.viewer"))
}

func TestParseCloudrunComponentRaw_SigningKeyFillsJWTSecret(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	delete(raw, "secrets")
	spec, err := parseCloudrunComponentRaw(raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Secrets).To(Equal(map[string]string{"SERVICE_JWT_SECRET": "jwt-signing-key"}))
}

func TestParseCloudrunComponentRaw_BlockKnobsWin(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	block := raw["cloudrun"].(map[string]any)
	block["memory"] = "2Gi"
	block["timeout"] = float64(900)
	block["maxInstances"] = float64(3)
	block["secrets"] = map[string]any{"EXTRA_TOKEN": "x", "SERVICE_JWT_SECRET": "block-wins", "EMPTY": ""}
	spec, err := parseCloudrunComponentRaw(raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(spec.Extras.Memory).To(Equal("2Gi"))
	Expect(*spec.Extras.Timeout).To(Equal(900))
	Expect(*spec.Extras.MaxInstances).To(Equal(3))
	Expect(spec.Secrets).To(HaveKeyWithValue("EXTRA_TOKEN", "x"))
	Expect(spec.Secrets).To(HaveKeyWithValue("SERVICE_JWT_SECRET", "block-wins"), "cloudrun.secrets overlays top-level secrets, as cloudrun.env does")
	Expect(spec.Secrets).ToNot(HaveKey("EMPTY"), "an empty cloudrun.secrets value removes the key")
}

func TestParseCloudrunComponentRaw_Rejects(t *testing.T) {
	cases := map[string]func(map[string]any){
		"typo in cloudrun block": func(r map[string]any) { r["cloudrun"].(map[string]any)["maxInstance"] = float64(2) },
		"no image":               func(r map[string]any) { delete(r, "image") },
		"dockerfile image": func(r map[string]any) {
			r["image"] = map[string]any{"dockerfile": "Dockerfile", "context": "."}
		},
		"bad ingress":       func(r map[string]any) { r["cloudrun"].(map[string]any)["ingress"] = "everything" },
		"bad invoker":       func(r map[string]any) { r["cloudrun"].(map[string]any)["invoker"] = "anyone" },
		"zero maxInstances": func(r map[string]any) { r["cloudrun"].(map[string]any)["maxInstances"] = float64(0) },
		"min above max": func(r map[string]any) {
			r["cloudrun"].(map[string]any)["minInstances"] = float64(2)
		},
		"concurrency too high": func(r map[string]any) { r["cloudrun"].(map[string]any)["concurrency"] = float64(5000) },
		"timeout too high":     func(r map[string]any) { r["cloudrun"].(map[string]any)["timeout"] = float64(7200) },
		"role without prefix":  func(r map[string]any) { r["cloudrun"].(map[string]any)["roles"] = []any{"logging.viewer"} },
		"bucket role no bucket": func(r map[string]any) {
			r["cloudrun"].(map[string]any)["bucketRoles"] = []any{map[string]any{"role": "roles/storage.objectAdmin"}}
		},
		"allUsers as invoker member": func(r map[string]any) {
			r["cloudrun"].(map[string]any)["invokerMembers"] = []any{"allUsers"}
		},
		"non-string env": func(r map[string]any) { r["env"].(map[string]any)["N"] = float64(1) },
		"fractional maxMemory": func(r map[string]any) {
			r["maxMemory"] = 1.5
		},
		"schedule bad cron": func(r map[string]any) { firstSchedule(r)["cron"] = "rate(5 minutes)" },
		"schedule bad path": func(r map[string]any) { firstSchedule(r)["path"] = "api/tick" },
		"schedule bad name": func(r map[string]any) { firstSchedule(r)["name"] = "Hc_Tick" },
		"schedule reserved header": func(r map[string]any) {
			firstSchedule(r)["headers"] = map[string]any{"Authorization": "Bearer x"}
		},
		"schedule app header in headers": func(r map[string]any) {
			firstSchedule(r)["headers"] = map[string]any{"x-sc-authorization": "Bearer x"}
		},
		"schedule bad method": func(r map[string]any) { firstSchedule(r)["method"] = "CONNECT" },
		"duplicate schedules": func(r map[string]any) {
			b := r["cloudrun"].(map[string]any)
			b["schedules"] = append(b["schedules"].([]any), b["schedules"].([]any)[0])
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			RegisterTestingT(t)
			raw := observatoryLikeRaw()
			mutate(raw)
			_, err := parseCloudrunComponentRaw(raw)
			Expect(err).To(HaveOccurred())
		})
	}
}

func firstSchedule(r map[string]any) map[string]any {
	return r["cloudrun"].(map[string]any)["schedules"].([]any)[0].(map[string]any)
}

func TestCloudRunNaming(t *testing.T) {
	RegisterTestingT(t)
	Expect(cloudRunServiceName("infra", "my-observatory", "staging")).To(Equal("infra-my-observatory-staging"))
	Expect(cloudRunServiceName("infra", "my-observatory", "staging")).ToNot(Equal(cloudRunServiceName("infra", "my-observatory", "prod")))
	Expect(cloudRunServiceName("Infra_Stack", "My.Obs", "")).To(Equal("infra-stack-my-obs"))
	Expect(cloudRunServiceName("9lives", "x", "y")).To(Equal("sc-9lives-x-y"))

	long := cloudRunServiceName("a-very-long-parent-stack-name", "a-very-long-component-name", "production")
	Expect(len(long)).To(BeNumerically("<=", 49))
	Expect(long).To(MatchRegexp(`^[a-z][a-z0-9-]*[a-z0-9]$`))
	Expect(long).ToNot(Equal(cloudRunServiceName("a-very-long-parent-stack-name", "a-very-long-component-name", "productiox")),
		"truncated names must still differ by the hash suffix")

	Expect(secretID("infra-my-observatory-staging", "SERVICE_JWT_SECRET")).To(Equal("infra-my-observatory-staging-SERVICE_JWT_SECRET"))
	Expect(secretID("svc", "A.B")).To(Equal("svc-A-B"))
	Expect(secretID("infra-obs-staging", "SERVICE_JWT_SECRET")).ToNot(Equal(secretID("infra-backup-staging", "SERVICE_JWT_SECRET")),
		"two components mapping the same env var must get distinct secrets")

	id := serviceAccountID("infra-my-observatory-staging")
	Expect(id).To(MatchRegexp(`^sc-[0-9a-f]{10}$`))
	Expect(id).To(Equal(serviceAccountID("infra-my-observatory-staging")))
	Expect(id).ToNot(Equal(serviceAccountID("infra-my-observatory-prod")))
}

func componentInput(raw map[string]any) api.ResourceInput {
	return api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type: gcpApi.TemplateTypeGcpCloudrun,
			Name: "my-observatory",
			Config: api.Config{Config: &gcpApi.CloudRunTemplate{
				TemplateConfig: gcpApi.TemplateConfig{Credentials: gcpApi.Credentials{ServiceAccountConfig: gcpApi.ServiceAccountConfig{ProjectId: "proj-1"}}},
				Region:         "europe-west1",
			}},
		},
		StackParams:  &api.StackParams{StackName: "infra", Environment: "staging"},
		ComponentRaw: raw,
	}
}

func runComponent(t *testing.T, raw map[string]any) (*runMocks, map[string]any, *mockServicesAPIClient, error) {
	t.Helper()
	mocks := &runMocks{}
	apis := newMockServicesAPIClient()
	setGlobalServicesAPIClient(apis)
	t.Cleanup(resetGlobalServicesAPIClient)
	exports := map[string]any{}
	var exportsMu sync.Mutex
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := CloudrunComponent(ctx, api.Stack{Name: "infra"}, componentInput(raw), pApi.ProvisionParams{})
		if err != nil {
			return err
		}
		for k, v := range ctx.GetCurrentExportMap() {
			k := k
			if out, ok := v.(pulumi.StringOutput); ok {
				out.ApplyT(func(s string) string {
					exportsMu.Lock()
					exports[k] = s
					exportsMu.Unlock()
					return s
				})
			}
		}
		return nil
	}, pulumi.WithMocks("proj", "stack", mocks))
	return mocks, exports, apis, err
}

func obj(v resource.PropertyValue) resource.PropertyMap {
	if v.IsSecret() {
		v = v.SecretValue().Element
	}
	return v.ObjectValue()
}

func TestCloudrunComponent_Resources(t *testing.T) {
	RegisterTestingT(t)
	mocks, exports, apis, err := runComponent(t, observatoryLikeRaw())
	Expect(err).ToNot(HaveOccurred())

	Expect(apis.enabledServices).To(HaveKey("projects/proj-1/services/run.googleapis.com"))
	Expect(apis.enabledServices).To(HaveKey("projects/proj-1/services/secretmanager.googleapis.com"))
	Expect(apis.enabledServices).To(HaveKey("projects/proj-1/services/cloudscheduler.googleapis.com"))

	Expect(exports).To(HaveKeyWithValue("_endpoint_url", testRunURI))
	Expect(exports).To(HaveKey("infra-my-observatory-staging-cloudrun-url"))

	sas := mocks.byType("gcp:serviceaccount/account:Account")
	Expect(sas).To(HaveLen(1))
	Expect(sas[0].Inputs["accountId"].StringValue()).To(Equal(serviceAccountID("infra-my-observatory-staging")))

	secrets := mocks.byType("gcp:secretmanager/secret:Secret")
	var ids []string
	for _, s := range secrets {
		ids = append(ids, s.Inputs["secretId"].StringValue())
	}
	Expect(ids).To(ConsistOf("infra-my-observatory-staging-SERVICE_JWT_SECRET", "infra-my-observatory-staging-OBSERVATORY_OPERATOR_PASSWORD"))
	for _, v := range mocks.byType("gcp:secretmanager/secretVersion:SecretVersion") {
		Expect(v.Inputs["secretData"].IsSecret()).To(BeTrue(), "secret payload must be a Pulumi secret in state")
	}
	accessors := mocks.byType("gcp:secretmanager/secretIamMember:SecretIamMember")
	Expect(accessors).To(HaveLen(2))
	for _, a := range accessors {
		Expect(a.Inputs["role"].StringValue()).To(Equal(secretAccessorRole))
		Expect(a.Inputs["member"].StringValue()).To(HavePrefix("serviceAccount:sc-"))
	}

	var roles []string
	for _, r := range mocks.byType("gcp:projects/iAMMember:IAMMember") {
		roles = append(roles, r.Inputs["role"].StringValue())
	}
	Expect(roles).To(ConsistOf("roles/logging.viewer", "roles/monitoring.viewer"))
	bucket := mocks.byType("gcp:storage/bucketIAMMember:BucketIAMMember")
	Expect(bucket).To(HaveLen(1))
	Expect(bucket[0].Inputs["bucket"].StringValue()).To(Equal("obs-bucket"))

	svcs := mocks.byType("gcp:cloudrunv2/service:Service")
	Expect(svcs).To(HaveLen(1))
	svc := svcs[0].Inputs
	Expect(svc["name"].StringValue()).To(Equal("infra-my-observatory-staging"))
	Expect(svc["ingress"].StringValue()).To(Equal("INGRESS_TRAFFIC_ALL"))
	tmpl := obj(svc["template"])
	Expect(tmpl["serviceAccount"].StringValue()).To(HavePrefix("sc-"))
	Expect(obj(tmpl["scaling"])["maxInstanceCount"].NumberValue()).To(Equal(1.0))
	Expect(tmpl["maxInstanceRequestConcurrency"].NumberValue()).To(Equal(80.0))
	Expect(tmpl["timeout"].StringValue()).To(Equal("120s"))
	container := obj(tmpl["containers"].ArrayValue()[0])
	Expect(container["image"].StringValue()).To(Equal("simplecontainer/sc-component-observatory:2026.11.29"))
	limits := obj(obj(container["resources"])["limits"])
	Expect(limits["memory"].StringValue()).To(Equal("1024Mi"))

	plain := map[string]string{}
	secretRefs := map[string]string{}
	for _, e := range container["envs"].ArrayValue() {
		em := obj(e)
		name := em["name"].StringValue()
		if vs, ok := em["valueSource"]; ok && !vs.IsNull() {
			secretRefs[name] = obj(obj(vs)["secretKeyRef"])["secret"].StringValue()
			Expect(em).ToNot(HaveKey(resource.PropertyKey("value")))
			continue
		}
		plain[name] = em["value"].StringValue()
	}
	Expect(secretRefs).To(HaveKeyWithValue("SERVICE_JWT_SECRET", "infra-my-observatory-staging-SERVICE_JWT_SECRET"))
	Expect(plain).ToNot(HaveKey("SERVICE_JWT_SECRET"), "secrets must never be plain env")
	Expect(plain).ToNot(HaveKey("OBSERVATORY_OPERATOR_PASSWORD"))
	Expect(plain).To(HaveKeyWithValue("GOOGLE_CLOUD_PROJECT", "proj-1"))
	Expect(plain).To(HaveKeyWithValue("SC_COMPUTE", "cloudrun"))
	Expect(plain).To(HaveKeyWithValue("STORAGE_TYPE", "gcs"))

	var members []string
	for _, m := range mocks.byType("gcp:cloudrunv2/serviceIamMember:ServiceIamMember") {
		members = append(members, m.Inputs["member"].StringValue())
	}
	Expect(members).To(ContainElement("allUsers"))
	Expect(members).To(ContainElement(HavePrefix("serviceAccount:sc-")), "the scheduler identity needs run.invoker")

	jobs := mocks.byType("gcp:cloudscheduler/job:Job")
	Expect(jobs).To(HaveLen(1))
	job := jobs[0].Inputs
	Expect(job["name"].StringValue()).To(Equal("infra-my-observatory-staging-hc-tick"))
	Expect(job["schedule"].StringValue()).To(Equal("*/5 * * * *"))
	Expect(job["timeZone"].StringValue()).To(Equal("Etc/UTC"))
	Expect(job["region"].StringValue()).To(Equal("europe-west1"))
	target := obj(job["httpTarget"])
	Expect(target["uri"].StringValue()).To(Equal(testRunURI + "/api/v1/scheduler/healthcheck/tick"))
	Expect(target["httpMethod"].StringValue()).To(Equal("POST"))
	body, err := base64.StdEncoding.DecodeString(target["body"].StringValue())
	Expect(err).ToNot(HaveOccurred())
	Expect(string(body)).To(Equal("{}"))
	oidc := obj(target["oidcToken"])
	Expect(oidc["serviceAccountEmail"].StringValue()).To(HavePrefix("sc-"))
	Expect(oidc["audience"].StringValue()).To(Equal(testRunURI))
	headers := obj(target["headers"])
	app := headers[resource.PropertyKey(gcpApi.AppTokenHeader)]
	Expect(app.IsSecret()).To(BeTrue(), "the app JWT header must be a Pulumi secret")
	Expect(app.SecretValue().Element.StringValue()).To(Equal("Bearer sched-jwt"))
	Expect(headers).ToNot(HaveKey(resource.PropertyKey("Authorization")))
	Expect(headers["Content-Type"].StringValue()).To(Equal("application/json"))

	Expect(mocks.byType("aws:cloudwatch/eventRule:EventRule")).To(BeEmpty(), "lambdaSchedules are ignored on cloudrun")
}

func TestCloudrunComponent_AuthenticatedHasNoAllUsers(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	raw["cloudrun"].(map[string]any)["invoker"] = "authenticated"
	raw["cloudrun"].(map[string]any)["ingress"] = "internal"
	raw["cloudrun"].(map[string]any)["invokerMembers"] = []any{"serviceAccount:deployer@p.iam.gserviceaccount.com"}
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	var members []string
	for _, m := range mocks.byType("gcp:cloudrunv2/serviceIamMember:ServiceIamMember") {
		members = append(members, m.Inputs["member"].StringValue())
	}
	Expect(members).ToNot(ContainElement("allUsers"))
	Expect(members).To(ContainElement("serviceAccount:deployer@p.iam.gserviceaccount.com"))
	Expect(mocks.byType("gcp:cloudrunv2/service:Service")[0].Inputs["ingress"].StringValue()).To(Equal("INGRESS_TRAFFIC_INTERNAL_ONLY"))
}

func TestCloudrunComponent_NoSchedulesNoSecretsSkipsThoseAPIs(t *testing.T) {
	RegisterTestingT(t)
	raw := map[string]any{"image": "img:1"}
	mocks, _, apis, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	Expect(apis.enabledServices).ToNot(HaveKey("projects/proj-1/services/cloudscheduler.googleapis.com"))
	Expect(apis.enabledServices).ToNot(HaveKey("projects/proj-1/services/secretmanager.googleapis.com"))
	Expect(mocks.byType("gcp:cloudscheduler/job:Job")).To(BeEmpty())
	Expect(mocks.byType("gcp:secretmanager/secret:Secret")).To(BeEmpty())
	for _, m := range mocks.byType("gcp:cloudrunv2/serviceIamMember:ServiceIamMember") {
		Expect(m.Name).ToNot(HaveSuffix("-sa-invoker"))
	}
}

func TestCloudrunComponent_EmptyAppTokenSendsNoAppHeader(t *testing.T) {
	RegisterTestingT(t)
	raw := observatoryLikeRaw()
	firstSchedule(raw)["appToken"] = ""
	mocks, _, _, err := runComponent(t, raw)
	Expect(err).ToNot(HaveOccurred())
	target := obj(mocks.byType("gcp:cloudscheduler/job:Job")[0].Inputs["httpTarget"])
	Expect(obj(target["headers"])).ToNot(HaveKey(resource.PropertyKey(gcpApi.AppTokenHeader)))
}

func TestCloudrunComponent_RejectsBadTemplate(t *testing.T) {
	RegisterTestingT(t)
	in := componentInput(observatoryLikeRaw())
	in.Descriptor.Config.Config.(*gcpApi.CloudRunTemplate).Region = ""
	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := CloudrunComponent(ctx, api.Stack{}, in, pApi.ProvisionParams{})
		return err
	}, pulumi.WithMocks("p", "s", &runMocks{}))
	Expect(err).To(HaveOccurred())
	Expect(strings.Contains(err.Error(), "region")).To(BeTrue())

	in = componentInput(observatoryLikeRaw())
	in.Descriptor.Config.Config = &gcpApi.CloudRunInput{}
	err = pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := CloudrunComponent(ctx, api.Stack{}, in, pApi.ProvisionParams{})
		return err
	}, pulumi.WithMocks("p", "s", &runMocks{}))
	Expect(err).To(HaveOccurred())
}

func TestComposeCloudRunExtras(t *testing.T) {
	RegisterTestingT(t)
	var ce any = map[string]any{"concurrency": 10, "invoker": "authenticated"}
	extras, err := composeCloudRunExtras(&api.StackConfigCompose{
		CloudExtras: &ce,
		Scale:       &api.StackConfigComposeScale{Min: 1, Max: 4},
	})
	Expect(err).ToNot(HaveOccurred())
	Expect(*extras.Concurrency).To(Equal(10))
	Expect(extras.IsPublic()).To(BeFalse())
	Expect(*extras.MinInstances).To(Equal(1))
	Expect(*extras.MaxInstances).To(Equal(4))

	var bad any = map[string]any{"ingress": "public"}
	_, err = composeCloudRunExtras(&api.StackConfigCompose{CloudExtras: &bad})
	Expect(err).To(HaveOccurred())

	extras, err = composeCloudRunExtras(&api.StackConfigCompose{})
	Expect(err).ToNot(HaveOccurred())
	Expect(extras.MaxInstances).To(BeNil(), "compose stacks keep Cloud Run defaults unless they ask")
	Expect(lo.FromPtr(extras.Concurrency)).To(Equal(0))
}
