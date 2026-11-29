// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

// sc-plugin-gcp is the TEMPLATE every SC cloud plugin clones from.
//
// What it does: implements every RPC the SC plugin bus exposes as a
// canned-success stub, so `go build ./...` + `go test ./...` pass against
// the template untouched, and so an author can grep for `gcp` and
// replace it piece by piece without having to re-derive the file layout
// or the common scaffolding.
//
// What it does NOT do: provision anything real. The resources registered
// below are pure Pulumi ComponentResources — logical URN groupings with
// no cloud side-effects. An author swaps the body of each RPC for the
// real cloud-driven work; the surrounding structure stays.
//
// # Trap-prevention invariants baked in
//
// This template encodes the invariants the five-plugin extraction wave
// paid for (sc-plugin-aws / cloudflare / cloudru / mongodb / yandex,
// 2026-10-18 → 2026-11-01). See TRAPS.md for the fifteen-trap index and
// forge/docs/design/2026-11-01/plugin-extraction-playbook/ for the
// canonical catalogue. The ones already lived here, do not undo them:
//
//   - Every handler uses `runtime.NewContext(stdctx, header, …)` +
//     `defer runtime.Settle(rctx, &resp, &err)`. The template never calls
//     `pctx.Close()` directly — `Settle` drains outstanding
//     RegisterResource goroutines via `go:linkname` into
//     `(*Context).wait`, then closes the SDK context. (Trap 7, cascade
//     recovery 2026-10-27.)
//
//   - Provision returns `runtime.HarvestExports` output as
//     ProvisionResponse.Outputs. Any `rctx.Pulumi.Export(k, out)` call a
//     real plugin adds crosses the wire with the Secret flag preserved.
//     (Traps 10/11, forge-storage + aws harvest 2026-10-30 / 10-31.)
//
//   - The template demonstrates one `pctx.Export(...)` in Provision so an
//     author sees HarvestExports actually populate Outputs. Delete it and
//     consumers that `uses: [gcp-bucket]` get `output "..." not found`.
//
//   - `scCoreRegistrarBridge` below is a commented stub for the
//     cross-plugin registrar bridge pattern (D8, PeerInvoke). It ships
//     the mandatory `ctx.Export(unique-key, urnOut)` forcing function
//     inside each bridge method — without it Pulumi dead-strips the
//     orphan ApplyT when callers discard the ResourceOutput. (Trap 15,
//     forge-notifier 2026-11-01.)
//
//   - See `plugin/internal/registrar.go` for the URN-vs-export-key split
//     comment every operator-nameable resource must honour. (Trap 13,
//     forge-notifier mongodb cluster rename 2026-11-01.)
//
// See `docs/docs/guides/plugin-authoring.md` in the api repo for the
// walkthrough: config tier → provisioning tier → tests → release.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"gopkg.in/yaml.v3"

	hclog "github.com/hashicorp/go-hclog"
	hplugin "github.com/hashicorp/go-plugin"
	"github.com/pkg/errors"
	sdk "github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/simple-container-com/api/pkg/api"
	"github.com/simple-container-com/api/pkg/api/logger"
	"github.com/simple-container-com/api/pkg/clouds/compose"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
	"github.com/simple-container-com/api/pkg/clouds/vm"
	scPlugin "github.com/simple-container-com/api/pkg/plugin"
	scpluginv1 "github.com/simple-container-com/api/pkg/plugin/proto/v1"
	"github.com/simple-container-com/api/pkg/plugin/runtime"

	gcpApi "github.com/simple-container-com/sc-plugin-gcp/api"
	gcpInternal "github.com/simple-container-com/sc-plugin-gcp/plugin/internal"
)

// version is stamped by the release build with -X main.version=<tag>.
var version = "0.0.1"

// gcpPlugin is the gRPC server impl. Fields follow the same shape every
// real plugin uses: a mutex, cached registrar/handler state carried
// between RPCs within one deploy, and a progress Publisher drained by
// LogStream.
type gcpPlugin struct {
	scpluginv1.UnimplementedSCCloudPluginServer

	mu        sync.Mutex
	registrar *gcpInternal.Registrar

	// progress is the plugin's side of the LogStream RPC. SC core opens
	// one LogStream per plugin after Schema() returns, and this is where
	// per-RPC narration goes. Drop progress and the plugin is silent for
	// the whole of a multi-step RPC chain — operators see nothing until
	// the deploy either succeeds or fails much later.
	progress *scPlugin.Publisher

	// broker is captured on the Impl by SetBroker when hashicorp/go-plugin
	// hands it to GRPCServer. Required for the SCCore callback stream a
	// composite plugin uses (PeerInvoke to another plugin, or
	// ResolveSecret / ResolveCredential against SC core). Nil until the
	// go-plugin lifecycle has run, so handlers that need it must guard.
	// The gcp template keeps this field + SetBroker so a derived plugin
	// does not have to re-derive the BrokerAware shape.
	broker *hplugin.GRPCBroker
}

// SetBroker implements scPlugin.BrokerAware. api/pkg/plugin/goplugin.go's
// scCloudPlugin.GRPCServer type-asserts the Impl against this interface
// and calls SetBroker when it exists; without it, scPlugin.NewPeerClient
// returns "nil broker" and PeerInvoke never dials.
func (p *gcpPlugin) SetBroker(b *hplugin.GRPCBroker) { p.broker = b }

// Schema is the first RPC SC core calls. The response advertises every
// token this plugin owns, both at config-parse time (so core routes
// `type: X` to this plugin's RPCs) and at runtime (so core knows which
// Pulumi providers the plugin needs on PATH).
//
// Keep this shape in sync with /api/init.go's OwnedTypes list — the two
// must agree. init.go's reflection test catches gaps in the OwnedTypes
// half; a Schema() that omits a type is caught at the next conformance
// run.
func (p *gcpPlugin) Schema(_ context.Context, _ *scpluginv1.SchemaRequest) (*scpluginv1.SchemaResponse, error) {
	return &scpluginv1.SchemaResponse{
		PluginVersion: "gcp-" + version,
		ProviderTypes: []string{gcpApi.ProviderType},
		// Walking-skeleton phase 1: only gcp-bucket is lifted today. The
		// other resources (gcp-pubsub, gcp-redis, gcp-cloudsql-postgres,
		// gcp-gke-autopilot-cluster, gcp-docker-image-push) and templates
		// (cloudrun, gcp-static-website, gcp-gke-autopilot) land in
		// subsequent commits. No DNS registrar (GCP has none in-tree).
		// No VM driver (GCP has none).
		ResourceTypes: []string{
			gcpApi.ResourceTypeBucket, gcpApi.ResourceTypePubSub, gcpApi.ResourceTypeRedis,
			gcpApi.ResourceTypePostgresGcpCloudsql,
			gcpApi.ResourceTypeArtifactRegistry, gcpApi.ResourceTypeRemoteDockerImagePush,
			gcpApi.ResourceTypeGkeAutopilot,
			// gcp-kms doubles as a resource: with `provision: true` SC core
			// provisions the stack's secrets-provider key through the
			// generic Provision RPC on the `--sc` secrets stack.
			gcpApi.SecretsProviderTypeGcpKms,
			// Template types fold into ResourceTypes (stackread.go:165-170
			// — the parse-time distinction is drawn by WHERE server.yaml
			// uses the type, not by Schema field). Routed to the plugin's
			// ConvertStackConfig RPC in client.go via
			// convertPluginOwnedTemplate, which only checks
			// IsPluginOwnedType, not Kind.
			gcpApi.TemplateTypeGcpCloudrun,
			gcpApi.TemplateTypeStaticWebsite,
			gcpApi.TemplateTypeGkeAutopilot,
		},
		// ComputeProcessorTypes: not advertising artifact-registry or
		// docker-image-push — neither has an in-tree compute processor
		// (operators use them as parent-stack resources that produce
		// outputs other services *consume*, but the env-var injection
		// side is handled per-service — not generic).
		ComputeProcessorTypes: []string{
			gcpApi.ResourceTypeBucket, gcpApi.ResourceTypePubSub, gcpApi.ResourceTypeRedis,
			gcpApi.ResourceTypePostgresGcpCloudsql,
			gcpApi.ResourceTypeGkeAutopilot,
		},
		StateStoreTypes: []string{gcpApi.StateStorageTypeGcpBucket},
		// Both the Pulumi stack-secrets backend (gcp-kms) AND runtime
		// secret-injection (gcp-secrets-manager) go under SecretsProviderTypes
		// per the AWS bootstrap pattern (plugin_bootstrap.go:149 — both
		// aws-kms and aws-secrets-manager advertised the same way). The
		// kind-branching at mapping.go:162 fires provisionerFieldConfigMapping
		// seeds for both, which is harmless (upsert); DetectSecretsType +
		// DetectAuthProvider read providerConfigMapping anyway, which both
		// get seeded by RegisterPluginOwnedType regardless.
		SecretsProviderTypes: []string{
			gcpApi.SecretsProviderTypeGcpKms,
			gcpApi.SecretsTypeGCPSecretsManager,
		},
		// AuthTypes (api #559, released in a future api CalVer):
		// advertise plugin-owned auth type via the Schema wire so SC
		// core's providerConfigMapping gets the opaque decoder for
		// `type: gcp-service-account` without requiring link-time
		// import of sc-plugin-gcp/api. Only the auth discriminator
		// belongs here — SecretsTypeGCPSecretsManager is a secrets-
		// type (runtime `${secret:...}` resolution), NOT an auth type,
		// and its channel is SecretsProviderTypes above. See the
		// registerSchemaTypes loop order at stackread.go:170-212 and
		// the silent-kind-overwrite trap: GetAuthTypes() is the LAST
		// loop and would overwrite any kind set by an earlier loop.
		AuthTypes: []string{gcpApi.AuthTypeGCPServiceAccount},
		PulumiPlugins: []*scpluginv1.PulumiPluginRequirement{
			// pulumi-gcp — version pinned via plugin/go.mod
			// (pulumi-gcp/sdk/v8 v8.41.1). Keep aligned with the
			// go.mod pin when bumping; core materialises this into
			// the stack's `plugins` block so `pulumi up` finds it.
			{Package: "gcp", Version: "8.41.1"},
		},
		// VmDrivers: GCP has no VM driver today. Omit until/if a
		// `gcp-vm` driver is scoped.
		// cloudrun reads input.ComponentRaw (CloudrunComponent), so SC
		// Components may use it as their deployTo template.
		SupportsComponent: []string{gcpApi.TemplateTypeGcpCloudrun},
		// SecretVersion.secretData is replace-forcing and its content is
		// re-derived from config on every apply (Component secrets, uses:
		// secrets, per-deploy token re-mints). The Cloud Run service pins
		// the new version id in the same deploy.
		ConfigRegeneratedTypes: []string{secretVersionType},
	}, nil
}

// gcpVmDriverSpec is a HAND-BUILT reference for future gcp-vm work.
// Currently unreferenced — GCP has no VM driver and no `gcp-vm`
// placeholder row in core's Drivers table (verified against api
// pkg/clouds/vm/capabilities.go: table has 7 rows, none named gcp-*).
//
// IF gcp-vm is ever scoped, the shape below is the DESTINATION, not
// the thing to delete. Post-#558 (api e8dcd103) the read-core idiom
// `vm.Drivers[DRIVER].ToProto(DRIVER)` yields `Implemented: false` for
// a placeholder row, which Validate refuses identically to advertising
// nothing; a plugin owning a real driver must hand-build the spec.
// See forge/docs/roadmap/items/sc-plugin-gcp-extraction.md "Future
// gcp-vm notes" for the full inclusion rule — in particular: it is
// safe (and a cheap operator-facing win) to ADD a `gcp-vm` placeholder
// row in core; the trap is only FLIPPING an existing placeholder's
// `Implemented: false → true` after the plugin registered.
//
// Capabilities below are PLACEHOLDERS, not measurements. Replace with
// vendor-SDK-example-sourced values when the slice is scoped.
// Per the sc-ru-clouds session's 2026-11-06 measurement against MWS:
// "every vm.Capabilities field left at zero-for-unmeasured was guessed
// wrong first by analogy." For GCP specifically: GCE has regions AND
// zones (Regionless must be false), GCE images that run cloud-init
// consume metadata `user-data` (CloudInit requires measurement — do
// not guess).
func gcpVmDriverSpec() *scpluginv1.VmDriverSpec {
	return &scpluginv1.VmDriverSpec{
		Driver:      "gcp-vm",
		Implemented: false,
		Unverified:  "sc-plugin-gcp walking-skeleton — gcp-vm is not scoped. See forge/docs/roadmap/items/sc-plugin-gcp-extraction.md if you are picking this up.",
		RoadmapItem: "forge/docs/roadmap/items/sc-plugin-gcp-extraction.md",
		// Capabilities: nil — unmeasured. Leaving the block absent is
		// loader than wrong values so the next author knows to measure.
	}
}

// ProvisionRegistrar initialises the plugin's cached DNS registrar handle
// for this deploy. The handler stores the Registrar on the Impl so later
// NewDnsRecord / ProvisionDomainForEndpoint calls reuse it.
//
// The runtime.NewContext + runtime.Settle pair is NON-OPTIONAL: without
// Settle, pending RegisterResource goroutines are dropped on return and
// SC core plans a destroy of every state entry on the next apply (trap
// 7). WithLocalEngineFallback is what keeps a background ctx.Log.Warn
// (e.g. from pulumi-aws's provider) from panicking when the header
// carries no engine address (Addendum P).
func (p *gcpPlugin) ProvisionRegistrar(stdctx context.Context, req *scpluginv1.ProvisionRegistrarRequest) (resp *scpluginv1.ProvisionRegistrarResponse, err error) {
	// A real registrar reads the deploying stack's `baseDnsZone` from
	// req.GetBaseDnsZone() for its zone lookup — NOT its own configured
	// zoneName, which is only a default. Getting this wrong is how a
	// child-stack deploy writes a record into the WRONG zone and the
	// delete-replace half removes a live record (incident 2026-10-28,
	// Addendum R).
	stackZone := req.GetBaseDnsZone()
	configZone := strVal(req.GetConfig()["zoneName"])
	p.progress.Info("provision-registrar", fmt.Sprintf("initialising gcp registrar; stack prefers %q (config default %q)", stackZone, configZone))

	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	r, rerr := gcpInternal.NewRegistrar(rctx.Pulumi, stackZone, configZone)
	if rerr != nil {
		p.progress.Error("provision-registrar", "init failed: "+rerr.Error())
		return nil, errors.Wrap(rerr, "init gcp registrar")
	}
	p.mu.Lock()
	p.registrar = r
	p.mu.Unlock()
	p.progress.Info("provision-registrar", fmt.Sprintf("ready; main domain is %q", r.MainDomain()))
	return &scpluginv1.ProvisionRegistrarResponse{MainDomain: r.MainDomain()}, nil
}

// NewDnsRecord registers one DNS record against the plugin's cached
// registrar. A composite plugin that proxies DNS to a *peer* plugin uses
// the scCoreRegistrarBridge pattern below instead of calling the local
// registrar — see that stub for the ctx.Export-as-forcing-function
// pattern (trap 15).
func (p *gcpPlugin) NewDnsRecord(stdctx context.Context, req *scpluginv1.NewDnsRecordRequest) (resp *scpluginv1.NewDnsRecordResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	p.mu.Lock()
	r := p.registrar
	p.mu.Unlock()
	if r == nil {
		return nil, errors.New("NewDnsRecord called before ProvisionRegistrar")
	}
	p.progress.Info("dns-record", fmt.Sprintf("creating %s record %q → %q", req.GetRecordType(), req.GetRecordName(), req.GetValueResolved()))
	urnStr, rerr := r.NewRecord(rctx.Pulumi, req.GetRecordName(), req.GetRecordType(), req.GetValueResolved())
	if rerr != nil {
		p.progress.Error("dns-record", fmt.Sprintf("record %q failed: %v", req.GetRecordName(), rerr))
		return nil, rerr
	}
	p.progress.Info("dns-record", fmt.Sprintf("record %q registered (urn=%s)", req.GetRecordName(), urnStr))
	return &scpluginv1.NewDnsRecordResponse{Urn: urnStr}, nil
}

// Provision is the catch-all RPC for a `type: X` resource whose plugin
// advertises X in ResourceTypes. The gcp stub registers a logical
// ComponentResource, exports one placeholder output so an operator sees
// HarvestExports fire, and returns the harvested Outputs on the
// response.
//
// A real cloud resource constructs provider resources from
// pulumi-<cloud>, exports every value a `uses:` consumer would want (ARN,
// endpoint, connection string, access key — the last one secret-flagged
// via sdk.ToSecret), and returns the harvested map so SC core can
// re-export onto the parent stack.
//
// Lose the `Outputs:` field on the response and every `uses:` consumer of
// this resource type gets `output "<name>" not found on stack <parent>`
// (trap 10). Lose the Secret flag inside HarvestExports and secret
// outputs land plaintext in the parent stack root (trap 11 — the api
// runtime handles that for you, do not route around it).
func (p *gcpPlugin) Provision(stdctx context.Context, req *scpluginv1.ProvisionRequest) (resp *scpluginv1.ProvisionResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	p.progress.Info("provision", fmt.Sprintf("provisioning gcp resource %q (type %q)", req.GetResourceName(), req.GetResourceType()))

	// ParentInfo extraction (api #567): templates that read parent-stack
	// outputs need ProvisionParams.ParentStack set. Older SC cores send an
	// empty field, so parent stays nil — every consuming template body
	// (gke_autopilot_stack.go, static_website.go) must nil-check before
	// dereferencing. See
	// forge/docs/roadmap/items/sc-plugin-provisionrequest-missing-parent-info.md
	// for the two-guardrails framing.
	parent, perr := runtime.ParentInfoFromProvisionRequest(req)
	if perr != nil {
		return nil, errors.Wrap(perr, "decode ParentInfo from provision request")
	}

	stack, serr := provisionStack(req)
	if serr != nil {
		return nil, serr
	}

	// Shared across all resource types: decode the operator's config,
	// build the GCP provider inline from the embedded Credentials
	// (nil params.Provider SIGSEGVs the plugin process — see mongodb
	// Provision for the full rationale), wrap in api.ResourceInput.
	// Provider URN follows core's formula for byte-identical pre-split
	// state continuity.
	providerResName := fmt.Sprintf("%s--%s--%s--%s--provider",
		stack.Name, req.GetResourceType(), req.GetResourceName(), req.GetHeader().GetEnvironment())
	stackParams := provisionStackParams(req.GetHeader())

	buildProvider := func(creds *gcpApi.Credentials) (sdk.ProviderResource, error) {
		provOut, perr := gcpInternal.Provider(rctx.Pulumi, stack, api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   gcpApi.ProviderType,
				Name:   providerResName,
				Config: api.Config{Config: creds},
			},
			StackParams: stackParams,
		}, pApi.ProvisionParams{Log: logger.New()})
		if perr != nil {
			return nil, errors.Wrap(perr, "build gcp provider inside Provision")
		}
		provider, ok := provOut.Ref.(sdk.ProviderResource)
		if !ok {
			return nil, errors.Errorf("gcp Provider returned %T, not sdk.ProviderResource", provOut.Ref)
		}
		return provider, nil
	}

	switch req.GetResourceType() {
	case gcpApi.ResourceTypeBucket:
		cfg := &gcpApi.GcpBucket{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode GcpBucket from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, bperr := gcpInternal.PrivateBucket(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); bperr != nil {
			p.progress.Error("provision", bperr.Error())
			return nil, bperr
		}

	case gcpApi.ResourceTypePubSub:
		cfg := &gcpApi.PubSubConfig{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode PubSubConfig from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, pserr := gcpInternal.PubSubTopics(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); pserr != nil {
			p.progress.Error("provision", pserr.Error())
			return nil, pserr
		}

	case gcpApi.SecretsProviderTypeGcpKms:
		cfg := &gcpApi.SecretsProviderConfig{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode SecretsProviderConfig from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, kerr := gcpInternal.KmsKeySecretsProvider(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); kerr != nil {
			p.progress.Error("provision", kerr.Error())
			return nil, kerr
		}

	case gcpApi.ResourceTypeRedis:
		cfg := &gcpApi.RedisConfig{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode RedisConfig from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, rerr := gcpInternal.Redis(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); rerr != nil {
			p.progress.Error("provision", rerr.Error())
			return nil, rerr
		}

	case gcpApi.ResourceTypePostgresGcpCloudsql:
		cfg := &gcpApi.PostgresGcpCloudsqlConfig{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode PostgresGcpCloudsqlConfig from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, pgerr := gcpInternal.Postgres(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); pgerr != nil {
			p.progress.Error("provision", pgerr.Error())
			return nil, pgerr
		}

	case gcpApi.ResourceTypeArtifactRegistry:
		cfg := &gcpApi.ArtifactRegistryConfig{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode ArtifactRegistryConfig from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, arerr := gcpInternal.ArtifactRegistry(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); arerr != nil {
			p.progress.Error("provision", arerr.Error())
			return nil, arerr
		}

	case gcpApi.ResourceTypeRemoteDockerImagePush:
		cfg := &gcpApi.RemoteImagePush{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode RemoteImagePush from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		if _, dperr := gcpInternal.RemoteImagePush(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); dperr != nil {
			p.progress.Error("provision", dperr.Error())
			return nil, dperr
		}

	case gcpApi.TemplateTypeGcpCloudrun:
		if raw := req.GetComponentRaw(); len(raw) > 0 {
			tpl, componentRaw, derr := decodeCloudrunComponentRequest(req)
			if derr != nil {
				return nil, derr
			}
			provider, perr := buildProvider(&tpl.Credentials)
			if perr != nil {
				p.progress.Error("provision", perr.Error())
				return nil, perr
			}
			input := api.ResourceInput{
				Descriptor: &api.ResourceDescriptor{
					Type:   req.GetResourceType(),
					Name:   req.GetResourceName(),
					Config: api.Config{Config: tpl},
				},
				StackParams:  stackParams,
				ComponentRaw: componentRaw,
			}
			if _, cerr := gcpInternal.CloudrunComponent(rctx.Pulumi, stack, input, pApi.ProvisionParams{Log: logger.New(), Provider: provider}); cerr != nil {
				p.progress.Error("provision", cerr.Error())
				return nil, cerr
			}
			break
		}
		// Template Provision: by the time this fires, SC core has already
		// run the plugin's ConvertStackConfig handler against the parent
		// CloudRunTemplate + client StackConfigCompose, so req.Inputs
		// carries a serialised CloudRunInput. The body builds its own GCP
		// provider inline (same shape every GCP template uses) and reads
		// the parent-stack artifact-registry URL via params.ParentStack.
		// A registrar bridge is optional (only for stacks with a
		// `domain:` on the compose config).
		cfg := &gcpApi.CloudRunInput{}
		if derr := decodeTemplateInputs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode CloudRunInput from Provision inputs")
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		params := pApi.ProvisionParams{
			Log:            logger.New(),
			ComputeContext: runtime.NewProvisionCollector(req),
			// Parent-stack info: api #567's parent_info_json carries
			// FullReference + StackName + ParentEnv across the bus so
			// Cloudrun can read the artifact-registry URL from parent
			// stack exports. Nil on older SC cores; the body nil-guards.
			ParentStack: parent,
		}
		// Optional registrar bridge: only if the stack declares a domain.
		if rpn := req.GetRegistrarPluginName(); rpn != "" {
			p.mu.Lock()
			broker := p.broker
			p.mu.Unlock()
			if broker == nil {
				return nil, errors.New("registrar bridge requested but SetBroker was never called; plugin wiring is broken")
			}
			peer, prerr := scPlugin.NewPeerClient(stdctx, broker, req.GetHeader())
			if prerr != nil {
				return nil, errors.Wrap(prerr, "open PeerClient to SC core for registrar bridge")
			}
			defer peer.Close()
			params.Registrar = newSCCoreRegistrar(peer, req.GetHeader(), rpn, req.GetRegistrarType(), req.GetRegistrarMainDomain())
		}
		if _, cerr := gcpInternal.Cloudrun(rctx.Pulumi, stack, input, params); cerr != nil {
			p.progress.Error("provision", cerr.Error())
			return nil, cerr
		}

	case gcpApi.TemplateTypeStaticWebsite:
		// gcp-static-website needs a GCP provider (GCS bucket + IAM) AND
		// a registrar bridge (CNAME + override-header rule). The bridge
		// dispatches params.Registrar.* calls back through SC core's
		// SCCore.PeerInvoke endpoint — the host routes them to whichever
		// plugin owns the stack's registrar type (cloudflare, cloudru-dns,
		// yc-dns).
		cfg := &gcpApi.StaticSiteInput{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode StaticSiteInput from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.TemplateConfig.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		params := pApi.ProvisionParams{
			Log:            logger.New(),
			ComputeContext: runtime.NewProvisionCollector(req),
			Provider:       provider,
		}
		// Registrar bridge: dial SC core via the hashicorp/go-plugin
		// broker, build the scCoreRegistrar bridge, close the peer when
		// the Provision call returns. SetBroker fills p.broker on
		// plugin startup; nil means the host didn't dial us yet, which
		// shouldn't happen inside Provision.
		if rpn := req.GetRegistrarPluginName(); rpn != "" {
			p.mu.Lock()
			broker := p.broker
			p.mu.Unlock()
			if broker == nil {
				return nil, errors.New("registrar bridge requested but SetBroker was never called; plugin wiring is broken")
			}
			peer, prerr := scPlugin.NewPeerClient(stdctx, broker, req.GetHeader())
			if prerr != nil {
				return nil, errors.Wrap(prerr, "open PeerClient to SC core for registrar bridge")
			}
			defer peer.Close()
			params.Registrar = newSCCoreRegistrar(peer, req.GetHeader(), rpn, req.GetRegistrarType(), req.GetRegistrarMainDomain())
		}
		if _, swerr := gcpInternal.StaticWebsite(rctx.Pulumi, stack, input, params); swerr != nil {
			p.progress.Error("provision", swerr.Error())
			return nil, swerr
		}

	case gcpApi.ResourceTypeGkeAutopilot:
		// GKE Autopilot cluster lives under a PARENT stack; GkeAutopilot
		// builds the cluster + CloudNAT + egress IP + Caddy ACME storage
		// and exports kubeconfig + registry URL for consumer stacks.
		cfg := &gcpApi.GkeAutopilotResource{}
		if derr := decodeInputsAs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode GkeAutopilotResource from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		params := pApi.ProvisionParams{
			Log:            logger.New(),
			ComputeContext: runtime.NewProvisionCollector(req),
			Provider:       provider,
		}
		if _, gerr := gcpInternal.GkeAutopilot(rctx.Pulumi, stack, input, params); gerr != nil {
			p.progress.Error("provision", gerr.Error())
			return nil, gerr
		}

	case gcpApi.TemplateTypeGkeAutopilot:
		// gcp-gke-autopilot template consumes a parent-stack GKE
		// cluster + artifact registry and deploys a compose-style
		// Deployment/Service/Ingress into the cluster. Needs both a
		// GCP provider (for OAuth2 docker auth to the Artifact
		// Registry) AND the registrar bridge for Caddy override-header
		// rules.
		cfg := &gcpApi.GkeAutopilotInput{}
		if derr := decodeTemplateInputs(req.GetInputs(), cfg); derr != nil {
			return nil, errors.Wrap(derr, "decode GkeAutopilotInput from Provision inputs")
		}
		provider, perr := buildProvider(&cfg.GkeAutopilotTemplate.Credentials)
		if perr != nil {
			p.progress.Error("provision", perr.Error())
			return nil, perr
		}
		input := api.ResourceInput{
			Descriptor: &api.ResourceDescriptor{
				Type:   req.GetResourceType(),
				Name:   req.GetResourceName(),
				Config: api.Config{Config: cfg},
			},
			StackParams: stackParams,
		}
		params := pApi.ProvisionParams{
			Log:            logger.New(),
			ComputeContext: runtime.NewProvisionCollector(req),
			Provider:       provider,
			// Parent-stack info: api #567's parent_info_json field carries
			// FullReference + StackName + ParentEnv across the bus so the
			// GKE Autopilot template body can read kubeconfig + registry
			// URL from the parent stack. Nil on older SC cores; the
			// template body nil-guards.
			ParentStack: parent,
		}
		if rpn := req.GetRegistrarPluginName(); rpn != "" {
			p.mu.Lock()
			broker := p.broker
			p.mu.Unlock()
			if broker == nil {
				return nil, errors.New("registrar bridge requested but SetBroker was never called; plugin wiring is broken")
			}
			peer, prerr := scPlugin.NewPeerClient(stdctx, broker, req.GetHeader())
			if prerr != nil {
				return nil, errors.Wrap(prerr, "open PeerClient to SC core for registrar bridge")
			}
			defer peer.Close()
			params.Registrar = newSCCoreRegistrar(peer, req.GetHeader(), rpn, req.GetRegistrarType(), req.GetRegistrarMainDomain())
		}
		if _, gerr := gcpInternal.GkeAutopilotStack(rctx.Pulumi, stack, input, params); gerr != nil {
			p.progress.Error("provision", gerr.Error())
			return nil, gerr
		}

	default:
		return nil, errors.Errorf("unsupported gcp resource type %q", req.GetResourceType())
	}

	outputs, herr := runtime.HarvestExports(stdctx, rctx.Pulumi)
	if herr != nil {
		return nil, errors.Wrap(herr, "harvest provision exports")
	}

	p.progress.Info("provision", fmt.Sprintf("resource %q registered (%d output(s))", req.GetResourceName(), len(outputs)))
	return &scpluginv1.ProvisionResponse{Outputs: outputs}, nil
}

// ComputeProcess is called by SC core for each dependency resource a
// consuming stack declares. The gcp template demonstrates the
// canonical shape every real plugin's ComputeProcess body should
// wear: open an sdk.Context, decode the parent + input helpers, hand
// a ComputeProcessor to runtime.RunComputeProcess, and let the shared
// library own the drain + marshal sequence.
//
// Why RunComputeProcess, not a hand-rolled collector:
//
//   - The shared runtime.Collector captures sdk.Output chains passed
//     via AddOutput and the drain blocks on them BEFORE marshalling
//     the response. A per-plugin reimplementation that forgot to
//     capture (AddOutput as a no-op) silently discards every
//     ApplyT-wrapped env mutation — trap 16, live-caught 2026-11-02
//     on sc-plugin-aws's S3 processor (agent-native-pdf-rendering
//     f4355798). The shared library's drain is package-private, so a
//     plugin author CANNOT forget by construction.
//
//   - runtime.ParentInfoFromRequest decodes req.ParentInfoJson (JSON of
//     pApi.ParentInfo), the only wire path for parent-stack reference
//     metadata. The decode uses encoding/json; a yaml.Unmarshal would
//     silently land every field empty.
//
//   - runtime.ResourceInputForComputeProcess builds the api.ResourceInput
//     a real driver reads, and swaps the child env for the parent's
//     when ParentInfo.ParentEnv is set — so lookup keys under isolated
//     stacks resolve against `<stack>--staging--<key>` (parent) rather
//     than `<stack>--108b3f--<key>` (child). (Trap 5, forge-storage
//     isolated deploy 2026-11-01.)
//
// What is NOT demonstrated here (not representable on the bus — see
// pkg/plugin/compute.go doc): sdk.Resource dependencies via
// AddDependency, pre/post-processors. Those stay in-plugin and get
// applied against the plugin's own sdk.Context before Build.
func (p *gcpPlugin) ComputeProcess(stdctx context.Context, req *scpluginv1.ComputeProcessRequest) (resp *scpluginv1.ComputeProcessResponse, err error) {
	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)
	p.progress.Info("compute-process", fmt.Sprintf("resource=%q type=%q", req.GetResourceName(), req.GetResourceType()))

	parent, err := runtime.ParentInfoFromRequest(req)
	if err != nil {
		p.progress.Error("compute-process", "parent decode: "+err.Error())
		return nil, err
	}
	if parent != nil && parent.ParentEnv != "" {
		p.progress.Info("compute-process", fmt.Sprintf("parent env %q (child env %q)", parent.ParentEnv, req.GetHeader().GetEnvironment()))
	}
	// Decode into the typed config for this resource + pick the
	// matching compute processor. Each resource type decodes into its
	// own /api config type, so decode + processor dispatch is one
	// switch. Phase 4b covers gcp-bucket + gcp-pubsub.
	var (
		cfg       any
		processor func(*sdk.Context, api.Stack, api.ResourceInput, pApi.ComputeContextCollector, pApi.ProvisionParams) (*api.ResourceOutput, error)
	)
	switch req.GetResourceType() {
	case gcpApi.ResourceTypeBucket:
		bucketCfg := &gcpApi.GcpBucket{}
		if derr := decodeInputsAs(req.GetInputs(), bucketCfg); derr != nil {
			return nil, errors.Wrap(derr, "decode GcpBucket from ComputeProcess inputs")
		}
		cfg = bucketCfg
		processor = gcpInternal.BucketComputeProcessor
	case gcpApi.ResourceTypePubSub:
		pubsubCfg := &gcpApi.PubSubConfig{}
		if derr := decodeInputsAs(req.GetInputs(), pubsubCfg); derr != nil {
			return nil, errors.Wrap(derr, "decode PubSubConfig from ComputeProcess inputs")
		}
		cfg = pubsubCfg
		processor = gcpInternal.PubSubTopicsProcessor
	case gcpApi.ResourceTypeRedis:
		redisCfg := &gcpApi.RedisConfig{}
		if derr := decodeInputsAs(req.GetInputs(), redisCfg); derr != nil {
			return nil, errors.Wrap(derr, "decode RedisConfig from ComputeProcess inputs")
		}
		cfg = redisCfg
		processor = gcpInternal.RedisComputeProcessor
	case gcpApi.ResourceTypePostgresGcpCloudsql:
		pgCfg := &gcpApi.PostgresGcpCloudsqlConfig{}
		if derr := decodeInputsAs(req.GetInputs(), pgCfg); derr != nil {
			return nil, errors.Wrap(derr, "decode PostgresGcpCloudsqlConfig from ComputeProcess inputs")
		}
		cfg = pgCfg
		processor = gcpInternal.PostgresComputeProcessor
	case gcpApi.ResourceTypeGkeAutopilot:
		gkeCfg := &gcpApi.GkeAutopilotResource{}
		if derr := decodeInputsAs(req.GetInputs(), gkeCfg); derr != nil {
			return nil, errors.Wrap(derr, "decode GkeAutopilotResource from ComputeProcess inputs")
		}
		cfg = gkeCfg
		processor = gcpInternal.GkeAutopilotComputeProcessor
	default:
		return nil, errors.Errorf("unsupported gcp resource type %q for ComputeProcess (walking-skeleton covers %q, %q, %q, %q, %q)",
			req.GetResourceType(),
			gcpApi.ResourceTypeBucket, gcpApi.ResourceTypePubSub, gcpApi.ResourceTypeRedis,
			gcpApi.ResourceTypePostgresGcpCloudsql, gcpApi.ResourceTypeGkeAutopilot)
	}
	input := runtime.ResourceInputForComputeProcess(req, parent, cfg)

	// Core builds the cloud provider for a `uses:` dependency only for
	// in-tree types; for a plugin-owned type it leaves params.Provider nil
	// and the plugin has to build it, with core's own name so the provider
	// URN stays byte-identical to stacks deployed before the split.
	provider, perr := p.computeProcessProvider(rctx.Pulumi, req, parent, cfg)
	if perr != nil {
		p.progress.Error("compute-process", perr.Error())
		return nil, perr
	}

	// Drain + marshal are OWNED by RunComputeProcess. A plugin author
	// cannot forget to await captured outputs — toResponse and
	// awaitOutputs are package-private in api/pkg/plugin/runtime.
	resp, _, err = runtime.RunComputeProcess(
		stdctx, rctx,
		api.Stack{Name: req.GetHeader().GetStackName()}, input,
		pApi.ProvisionParams{Log: logger.New(), ParentStack: parent, Provider: provider},
		processor,
	)
	if err != nil {
		p.progress.Error("compute-process", err.Error())
		return nil, err
	}
	p.progress.Info("compute-process", fmt.Sprintf("emitted %d env var(s) + %d tpl extension(s)", len(resp.GetEnvVars()), len(resp.GetTplExtensions())))
	return resp, nil
}

// provisionStack builds the api.Stack a template body receives. A plugin gets
// only a name on the request header, so stack.Client would be empty, and
// everything the image build reads off it takes its zero value: no scan, no
// signature, no SBOM, no provenance, and a deploy that stays green. Core sends
// the part of the client descriptor the build reads (`security`, `imageBuild`)
// in client_config_json; an older core sends none, which gives the zero
// descriptor, the behaviour before the field existed.
func provisionStack(req *scpluginv1.ProvisionRequest) (api.Stack, error) {
	client, err := api.ClientDescriptorFromPluginConfig(req.GetClientConfigJson())
	if err != nil {
		return api.Stack{}, errors.Wrap(err, "decode client config from Provision request")
	}
	return api.Stack{Name: req.GetHeader().GetStackName(), Client: client}, nil
}

// provisionStackParams builds `input.StackParams` for a Provision request.
//
// StackName is the PARENT CLI name ("landing"), not the CHILD stack name
// ("landing--staging") that `stack.Name` and the provider URN carry.
// Templates name everything off it (namespace, Deployment, Service, the
// Kubernetes provider), so the child name renames every live resource: a plan
// that deletes `landing` and creates `landing-staging`. The in-tree path set
// StackParams.StackName to the CLI value. Older SC cores send no
// cli_stack_name; fall back to the child, which is at least non-empty.
func provisionStackParams(h *scpluginv1.RequestHeader) *api.StackParams {
	name := h.GetCliStackName()
	if name == "" {
		name = h.GetStackName()
	}
	return &api.StackParams{StackName: name, Environment: h.GetEnvironment()}
}

// computeProcessCredentials returns the credentials block of a resource config
// decoded for ComputeProcess. Every GCP resource type embeds one.
func computeProcessCredentials(cfg any) *gcpApi.Credentials {
	switch c := cfg.(type) {
	case *gcpApi.GcpBucket:
		return &c.Credentials
	case *gcpApi.PubSubConfig:
		return &c.Credentials
	case *gcpApi.RedisConfig:
		return &c.Credentials
	case *gcpApi.PostgresGcpCloudsqlConfig:
		return &c.Credentials
	case *gcpApi.GkeAutopilotResource:
		return &c.Credentials
	}
	return nil
}

// computeProcessProviderName is the Pulumi name core gave the cloud provider of
// a `uses:` dependency before the split (initProvider in core's provision.go):
// "<child stack>--<type>--<resource>[--<dependsOn>]--<parent env>--provider",
// to which the provider constructor appends "--<parent env>".
func computeProcessProviderName(req *scpluginv1.ComputeProcessRequest, parent *pApi.ParentInfo) (name, env string) {
	env = req.GetHeader().GetEnvironment()
	resName := req.GetResourceName()
	if parent != nil {
		if parent.ParentEnv != "" {
			env = parent.ParentEnv
		}
		if parent.DependsOnResource != nil {
			resName += "--" + parent.DependsOnResource.Name
		}
	}
	return fmt.Sprintf("%s--%s--%s--%s--provider", req.GetHeader().GetStackName(), req.GetResourceType(), resName, env), env
}

func (p *gcpPlugin) computeProcessProvider(ctx *sdk.Context, req *scpluginv1.ComputeProcessRequest, parent *pApi.ParentInfo, cfg any) (sdk.ProviderResource, error) {
	creds := computeProcessCredentials(cfg)
	if creds == nil {
		return nil, errors.Errorf("no credentials on the %q config for ComputeProcess", req.GetResourceType())
	}
	name, env := computeProcessProviderName(req, parent)
	stack := api.Stack{Name: req.GetHeader().GetStackName()}
	out, err := gcpInternal.Provider(ctx, stack, api.ResourceInput{
		Descriptor: &api.ResourceDescriptor{
			Type:   gcpApi.ProviderType,
			Name:   name,
			Config: api.Config{Config: creds},
		},
		StackParams: &api.StackParams{StackName: stack.Name, Environment: env},
	}, pApi.ProvisionParams{Log: logger.New()})
	if err != nil {
		return nil, errors.Wrap(err, "build gcp provider inside ComputeProcess")
	}
	provider, ok := out.Ref.(sdk.ProviderResource)
	if !ok {
		return nil, errors.Errorf("gcp Provider returned %T, not sdk.ProviderResource", out.Ref)
	}
	return provider, nil
}

// PreDestroy is called by SC core before Pulumi's destroy phase, with
// stack outputs + the per-env client descriptor + destroy params all
// packed onto the wire (Phase 1e v2). The gcp stub narrates what
// crossed; a real plugin runs cloud-specific cleanup (mongodb drops
// databases named in service-user outputs, etc.).
//
// Deliberately NOT returning a gRPC error even when the hook decides
// not to run — SC core's sidecar is fire-and-forget on the response,
// so an error here would only show up in the plugin's own log and
// never block the destroy.
// ConvertStackConfig is the plugin-side half of SC core's A2 path for
// turning a merged StackConfig* into the plugin's typed Input. SC
// core only dials this when the template type is plugin-owned
// (api.IsPluginOwnedType returns a binding whose PluginName matches
// this plugin). Dispatches on template_type to the right ToXxxConfig
// closure, marshals the typed Input back as an InputValue tree, and
// lifts the three structured fields SC core wraps in
// pluginPreparedInput (base_dns_zone, uses, depends_on_resources)
// from the typed Input's DnsConfigAware/ResourceAware/
// WithDependsOnResources interface methods.
//
// Template types currently owned by sc-plugin-gcp: cloudrun. Future
// phases 4f/4g will add gcp-static-website + gcp-gke-autopilot as
// additional cases.
func (p *gcpPlugin) ConvertStackConfig(ctx context.Context, req *scpluginv1.ConvertStackConfigRequest) (*scpluginv1.ConvertStackConfigResponse, error) {
	templateType := req.GetTemplateType()
	stackName := req.GetStackName()
	stackDir := req.GetStackDir()
	p.progress.Info("convert-stack-config", fmt.Sprintf("template=%q stack=%q dir=%q", templateType, stackName, stackDir))

	tplCfg := &gcpApi.TemplateConfig{}
	if err := decodeInputsAs(req.GetTemplateConfig(), tplCfg); err != nil {
		return nil, errors.Wrapf(err, "decode template_config for %q", templateType)
	}

	var typedInput any
	var cerr error
	switch templateType {
	case gcpApi.TemplateTypeGcpCloudrun:
		// cloudrun uses CloudRunTemplate (extends base TemplateConfig with
		// Region + ArtifactRegistryResource). Decode into the extended
		// shape; ToCloudRunConfig tolerates the base TemplateConfig fallback
		// for legacy stub-era server.yamls.
		tplCloudRun := &gcpApi.CloudRunTemplate{}
		if err := decodeInputsAs(req.GetTemplateConfig(), tplCloudRun); err != nil {
			return nil, errors.Wrapf(err, "decode CloudRunTemplate for %q", templateType)
		}
		stackCfg := &api.StackConfigCompose{}
		if err := decodeInputsAs(req.GetStackConfig(), stackCfg); err != nil {
			return nil, errors.Wrap(err, "decode StackConfigCompose")
		}
		composeCfg, rerr := compose.ReadDockerCompose(ctx, stackDir, stackCfg.DockerComposeFile)
		if rerr != nil {
			return nil, errors.Wrapf(rerr, "read docker-compose from %q/%q", stackDir, stackCfg.DockerComposeFile)
		}
		typedInput, cerr = gcpApi.ToCloudRunConfig(tplCloudRun, composeCfg, stackCfg)
	case gcpApi.TemplateTypeStaticWebsite:
		// `StackConfigStatic.Site` is a NAMED field tagged
		// `json:",inline" yaml:",inline"`. SC-core sender json.Marshals
		// it as `"Site":{...}` nested (encoding/json ignores `,inline`);
		// the default yaml-roundtrip decode on this side can't flatten
		// it and leaves Site zero, which then empties the Domain mirror
		// `ToStaticSiteConfig` populates — producing an empty Record
		// URN on the Provision side. Use the JSON roundtrip so Site
		// survives (5th exposure of the inline-tag asymmetry).
		stackCfg := &api.StackConfigStatic{}
		if err := decodeInputsAsJSON(req.GetStackConfig(), stackCfg); err != nil {
			return nil, errors.Wrap(err, "decode StackConfigStatic")
		}
		typedInput, cerr = gcpApi.ToStaticSiteConfig(tplCfg, stackDir, stackName, stackCfg)
	case gcpApi.TemplateTypeGkeAutopilot:
		// gcp-gke-autopilot template takes a StackConfigCompose and a
		// GkeAutopilotTemplate (distinct from the base TemplateConfig —
		// embeds Credentials plus `gkeClusterResource` +
		// `artifactRegistryResource` pointers to the parent-stack
		// resources this template consumes).
		tplGke := &gcpApi.GkeAutopilotTemplate{}
		if err := decodeInputsAs(req.GetTemplateConfig(), tplGke); err != nil {
			return nil, errors.Wrapf(err, "decode GkeAutopilotTemplate for %q", templateType)
		}
		stackCfg := &api.StackConfigCompose{}
		if err := decodeInputsAs(req.GetStackConfig(), stackCfg); err != nil {
			return nil, errors.Wrap(err, "decode StackConfigCompose")
		}
		composeCfg, rerr := compose.ReadDockerCompose(ctx, stackDir, stackCfg.DockerComposeFile)
		if rerr != nil {
			return nil, errors.Wrapf(rerr, "read docker-compose from %q/%q", stackDir, stackCfg.DockerComposeFile)
		}
		typedInput, cerr = gcpApi.ToGkeAutopilotConfig(tplGke, composeCfg, stackCfg)
	default:
		return nil, errors.Errorf("sc-plugin-gcp does not own template type %q", templateType)
	}
	if cerr != nil {
		return nil, errors.Wrapf(cerr, "convert %q for stack %q", templateType, stackName)
	}

	resp := &scpluginv1.ConvertStackConfigResponse{
		Input: scPlugin.PlainToInputs(typedInput),
	}
	if dca, ok := typedInput.(api.DnsConfigAware); ok {
		resp.BaseDnsZone = dca.OverriddenBaseZone()
	}
	if ra, ok := typedInput.(api.ResourceAware); ok {
		resp.Uses = ra.Uses()
	}
	if wdr, ok := typedInput.(api.WithDependsOnResources); ok {
		for _, dep := range wdr.DependsOnResources() {
			raw, jerr := json.Marshal(dep)
			if jerr != nil {
				return nil, errors.Wrap(jerr, "marshal depends-on entry")
			}
			resp.DependsOnResourcesJson = append(resp.DependsOnResourcesJson, raw)
		}
	}
	return resp, nil
}

// InitStateStore — pre-engine. SC core calls this in login, before the
// Pulumi backend is opened, for a `state-storage: {type: gcp-bucket}`
// provisioner. The response carries the gs:// backend URL and the env core
// must export for the engine and the processes it starts; with
// `provision: true` the bucket is created or its state history bounded here.
func (p *gcpPlugin) InitStateStore(ctx context.Context, req *scpluginv1.InitStateStoreRequest) (*scpluginv1.InitStateStoreResponse, error) {
	cfg := &gcpApi.StateStorageConfig{}
	if err := decodeInputsAs(req.GetConfig(), cfg); err != nil {
		return nil, errors.Wrap(err, "decode StateStorageConfig")
	}
	if cfg.GetBucketName() == "" {
		return nil, errors.New("gcp-bucket state storage requires bucketName")
	}
	p.progress.Info("state-store", fmt.Sprintf("configuring gcp-bucket backend (bucket=%q provision=%t)", cfg.GetBucketName(), cfg.IsProvisionEnabled()))

	envVars, err := gcpInternal.InitStateStore(ctx, cfg, logger.New())
	if err != nil {
		p.progress.Error("state-store", err.Error())
		return nil, err
	}
	env := make(map[string]*scpluginv1.InputValue, len(envVars))
	for k, v := range envVars {
		env[k] = &scpluginv1.InputValue{
			Value:  &scpluginv1.InputValue_StringValue{StringValue: v},
			Secret: k == "GOOGLE_CREDENTIALS",
		}
	}
	return &scpluginv1.InitStateStoreResponse{BackendUrl: cfg.StorageUrl(), Env: env}, nil
}

// InitSecretsProvider — pre-engine. SC core calls this before login for a
// provisioner whose secrets-provider type this plugin advertises.
//
// The request carries the secrets-provider config only on cores that send it;
// older ones send none. With `provision: true`, or with no config at all, the
// response is empty on purpose: core then resolves the gcpkms:// URL itself,
// from the stack's `--sc` secrets stack (provisioning the key through the
// Provision RPC the first time). With `provision: false` and a keyName, that
// keyName is the full gcpkms:// URL and is returned as is.
func (p *gcpPlugin) InitSecretsProvider(_ context.Context, req *scpluginv1.InitSecretsProviderRequest) (*scpluginv1.InitSecretsProviderResponse, error) {
	if req.GetSecretsProviderType() != gcpApi.SecretsProviderTypeGcpKms || len(req.GetConfig()) == 0 {
		return &scpluginv1.InitSecretsProviderResponse{}, nil
	}
	cfg := &gcpApi.SecretsProviderConfig{}
	if err := decodeInputsAs(req.GetConfig(), cfg); err != nil {
		return nil, errors.Wrap(err, "decode SecretsProviderConfig")
	}
	if cfg.IsProvisionEnabled() {
		return &scpluginv1.InitSecretsProviderResponse{}, nil
	}
	return &scpluginv1.InitSecretsProviderResponse{ProviderUrl: cfg.KeyUrl()}, nil
}

func (p *gcpPlugin) PreDestroy(ctx context.Context, req *scpluginv1.PreDestroyRequest) (*scpluginv1.PreDestroyResponse, error) {
	if err := gcpInternal.PreDestroy(ctx, p.progress, req); err != nil {
		p.progress.Error("pre-destroy", err.Error())
	}
	return &scpluginv1.PreDestroyResponse{}, nil
}

// VmHosts converges a VM resource whose `provider:` names a driver this
// plugin advertises (gcp-vm). The gcp stub returns one byo-shaped
// host with a TEST-NET address — enough to exercise the plugin bus's
// VmHostsResponse shape without reaching a real cloud.
//
// A real VM-driving plugin registers cloud resources (instance, floating
// IP, deploy key), parses their outputs via plugin.OutputRefTo /
// AddressOutput / PrivateKeyOf, and composes the VmHostBuilder chain.
// See api/pkg/plugin/vmhosts.go for the builder surface.
func (p *gcpPlugin) VmHosts(stdctx context.Context, req *scpluginv1.VmHostsRequest) (resp *scpluginv1.VmHostsResponse, err error) {
	p.progress.Info("vm-hosts", fmt.Sprintf("provisioning gcp vm %q (driver=%s)", req.GetResourceName(), req.GetDriver()))

	rctx, err := runtime.NewContext(stdctx, req.GetHeader(), runtime.WithLocalEngineFallback(p.progress))
	if err != nil {
		return nil, err
	}
	defer runtime.Settle(rctx, &resp, &err)

	r, verr := gcpInternal.VmHosts(rctx.Pulumi, req.GetResourceName())
	if verr != nil {
		p.progress.Error("vm-hosts", fmt.Sprintf("vm %q failed: %v", req.GetResourceName(), verr))
		return nil, verr
	}
	p.progress.Info("vm-hosts", fmt.Sprintf("vm %q ready, %d host(s)", req.GetResourceName(), len(r.GetHosts())))
	return r, nil
}

// LogStream drains the plugin's progress Publisher onto the gRPC stream.
// SC core opens one of these per plugin after Schema() returns. Ends when
// the stream context cancels (SC core teardown) or Serve stops accepting.
func (p *gcpPlugin) LogStream(_ *scpluginv1.LogStreamRequest, stream scpluginv1.SCCloudPlugin_LogStreamServer) error {
	ctx := stream.Context()
	for {
		batch, ok := p.progress.Drain()
		if !ok {
			return nil
		}
		for _, ev := range batch {
			if err := stream.Send(ev); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// strVal reads a string input from the plugin bus's typed input map.
// Keep for simple field reads; for a config with nested maps or lists
// use runtime.DecodeInputs[T any](req.GetInputs(), &target) instead —
// it round-trips through scPlugin.InputsToPlain + yaml, which the
// per-plugin scalar-only variants aws/mongodb/cloudru carried pre-cascade
// lost on nested fields (trap 14).
func strVal(v *scpluginv1.InputValue) string {
	if v == nil {
		return ""
	}
	return v.GetStringValue()
}

// scCoreRegistrarBridge is a COMMENTED STUB of the cross-plugin registrar
// bridge pattern a composite plugin needs. The aws plugin delegates
// NewDnsRecord / NewOverrideHeaderRule / ProvisionDomainForEndpoint to
// the operator-configured registrar (typically `cloudflare`) via this
// shape. Enable by uncommenting and wiring into the handler methods.
//
// # Trap 15 — the forcing-function pattern
//
// Every bridge method returns a `*api.ResourceOutput{Ref: urnOut}` where
// `urnOut` is an ApplyT chain containing the PeerInvoke RPC. Callers in
// aws / Lambda / ECS templates discard the ResourceOutput — they only
// check the error. With no downstream consumer of `urnOut`, Pulumi SDK
// DEAD-STRIPS the orphan Output chain and the PeerInvoke never fires.
// The deploy reads green with the DNS record silently never registered.
// Live-caught on forge-notifier run 41339900839 (2026-11-01); fixed in
// sc-plugin-aws v2026.11.01-e377550.
//
// The fix is a `ctx.Export(unique-key, urnOut)` inside each bridge
// method, as a forcing function. Keys must be unique per
// (stack, resource/endpoint/rule) so stacks with multiple records don't
// collide. Any ctx.Export works — the forcing function is the stack-
// output evaluation.
//
/*
import (
	hplugin "github.com/hashicorp/go-plugin"
	pApi "github.com/simple-container-com/api/pkg/clouds/pulumi/api"
)

type scCoreRegistrarBridge struct {
	peer       scPlugin.PeerClient
	pluginName string
}

func (p *gcpPlugin) newRegistrarBridge(stdctx context.Context, h *scpluginv1.RequestHeader, peerPluginName string) (*scCoreRegistrarBridge, error) {
	peer, err := scPlugin.NewPeerClient(stdctx, p.broker, h)
	if err != nil {
		return nil, errors.Wrap(err, "dial SCCore for peer bridge")
	}
	return &scCoreRegistrarBridge{peer: peer, pluginName: peerPluginName}, nil
}

func (r *scCoreRegistrarBridge) NewDnsRecord(ctx *sdk.Context, stack api.StackParams, recordName, recordType string, target sdk.StringOutput) (*api.ResourceOutput, error) {
	urnOut := target.ApplyT(func(resolvedTarget string) (string, error) {
		resp, err := r.peer.NewDnsRecord(ctx.Context(), r.pluginName, &scpluginv1.NewDnsRecordRequest{
			Header:        headerFromStack(ctx, stack),
			RecordName:    recordName,
			RecordType:    recordType,
			ValueResolved: resolvedTarget,
		})
		if err != nil { return "", err }
		return resp.GetUrn(), nil
	}).(sdk.StringOutput)

	// TRAP 15 FORCING FUNCTION — DO NOT REMOVE.
	// Without this, callers that discard the ResourceOutput let Pulumi
	// dead-strip the ApplyT and the PeerInvoke RPC never fires. The
	// deploy reads green with no DNS record created.
	ctx.Export(fmt.Sprintf("%s-%s-bridge-record-urn", stack.StackName, recordName), urnOut)

	return &api.ResourceOutput{Ref: urnOut}, nil
}
*/

// Reference used only to anchor the vm package import — a real plugin
// uses vm.Drivers[name].ToProto in Schema(). Prevents an unused-import
// warning while the stub is still a stub.
var _ = vm.ResourceTypeVm

// Reference used only to anchor the api package import for operators who
// grep. A real plugin's ProvisionRegistrar builds an api.RegistrarDescriptor,
// NewDnsRecord an api.DnsRecord, etc.
var _ = api.Credentials{}

// decodeInputsAs lifts the plugin bus's input map into a typed struct.
// Mirrors the sc-plugin-mongodb helper of the same name — a nested
// `<struct>Json` scalar fallback is preferred when the config tier
// emits one (older SC cores dropped nested maps and lists), otherwise a
// yaml round-trip through scPlugin.InputsToPlain carries structured
// fields. GcpBucket today has no explicit JSON fallback, so the
// structured path always wins.
const secretVersionType = "gcp:secretmanager/secretVersion:SecretVersion"

// decodeCloudrunComponentRequest decodes a Component dispatch into the
// cloudrun template: inputs carry the parent template config (SC core skips
// ConvertStackConfig for Components) and component_raw carries the merged
// Component config.
func decodeCloudrunComponentRequest(req *scpluginv1.ProvisionRequest) (*gcpApi.CloudRunTemplate, map[string]any, error) {
	tpl := &gcpApi.CloudRunTemplate{}
	if err := decodeInputsAs(req.GetInputs(), tpl); err != nil {
		return nil, nil, errors.Wrap(err, "decode CloudRunTemplate from component dispatch inputs")
	}
	var raw map[string]any
	if err := json.Unmarshal(req.GetComponentRaw(), &raw); err != nil {
		return nil, nil, errors.Wrap(err, "unmarshal ProvisionRequest.component_raw JSON")
	}
	if raw == nil {
		return nil, nil, errors.New("component_raw is empty")
	}
	return tpl, raw, nil
}

func decodeInputsAs[T any](inputs map[string]*scpluginv1.InputValue, out *T) error {
	plain := scPlugin.InputsToPlain(inputs)
	b, err := yaml.Marshal(plain)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(b, out)
}

// decodeTemplateInputs decodes a deployment template's inputs. SC core
// serialises the template config with encoding/json, so a time.Duration (a
// healthcheck `interval`) arrives as a number of nanoseconds. yaml.v3 refuses
// a numeric Duration, whatever its spelling ("3e+10", "30000000000"), so the
// YAML round-trip fails every stack that declares a healthcheck interval. JSON
// reads the number as nanoseconds, which is what core wrote.
func decodeTemplateInputs[T any](inputs map[string]*scpluginv1.InputValue, out *T) error {
	return decodeInputsAsJSON(inputs, out)
}

// decodeInputsAsJSON decodes bus inputs via a JSON round-trip — symmetric
// with the SC-core sender (`PlainToInputs` calls `json.Marshal`). Use
// this for structs whose nested embeds are `json:",inline"` on NAMED
// fields (e.g. `api.StackConfigStatic.Site`). yaml.v3 flattens on
// `,inline`; `encoding/json` ignores it and emits the Go field name as
// a nested object key. The default yaml-roundtrip can then NOT flatten
// the nested block (yaml.v3's `,inline` decoder expects fields FLAT at
// the parent), so the named field stays zero. JSON honours the Go
// field name on both ends and decodes the nested object correctly.
//
// Live-caught 2026-11-09 on api/main's release pipeline: #568's
// dist.simple-container.com publish was planning a cloudflare Record
// rename from `dist.simple-container.com-record` to `-record`
// (name=""), 400 "DNS name is invalid" from CF, no live record
// destroyed because create failed first. 5th exposure of the plugin-
// bus inline-tag asymmetry — the Provision-side StaticSiteInput was
// patched (#3) but the ConvertStackConfig-side StackConfigStatic decode
// still lost Site.Domain, so ToStaticSiteConfig's mirror population
// wrote "" into the Domain scalar the Provision path reads.
func decodeInputsAsJSON[T any](inputs map[string]*scpluginv1.InputValue, out *T) error {
	plain := scPlugin.InputsToPlain(inputs)
	b, err := json.Marshal(plain)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

func main() {
	impl := &gcpPlugin{progress: scPlugin.NewPublisher(0)}
	scPlugin.Serve(scPlugin.ServerConfig{
		Impl: impl,
		Logger: hclog.New(&hclog.LoggerOptions{
			Name:   "sc-plugin-gcp",
			Level:  hclog.Warn,
			Output: os.Stderr,
		}),
	})
}
