# sc-plugin-gcp

The Simple Container plugin for Google Cloud Platform, extracted from
`pkg/clouds/{gcloud,pulumi/gcp}` of
[simple-container-com/api](https://github.com/simple-container-com/api) per
the plugin-first policy in
[`forge/docs/design/2026-10-24/sc-plugin-architecture/`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-10-24/sc-plugin-architecture).

**Status: walking-skeleton, under extraction.** Not yet the authoritative
source — in-tree `pkg/clouds/{gcloud,pulumi/gcp}` still ships with SC
core until every GCP resource + template has landed here. See
[`forge/docs/roadmap/items/sc-plugin-gcp-extraction.md`](https://github.com/simple-container-com/forge/blob/main/docs/roadmap/items/sc-plugin-gcp-extraction.md)
for phase progress.

## Shipped today

| Token | Kind | Phase |
|---|---|---|
| `gcp` | provider | 1 |
| `gcp-service-account` | auth | 4a |
| `gcp-bucket` | resource + state-store + compute processor | 2 |
| `gcp-kms` | secrets-provider | 1 |
| `gcp-secrets-manager` | secrets-provider (runtime secret injection) | 4a |
| `gcp-pubsub` | resource + compute processor | 4b |
| `gcp-redis` | resource + adopt + compute processor | 4c |
| `cloudrun` | template (compose stacks + SC Components, `SupportsComponent`) | 4e |

## `cloudrun` template

Parent template config: `credentials`, `projectId`, `region` (required),
`artifactRegistryResource` (compose stacks only; Components use a pre-built image),
`schedulerRegion` (optional, default `region`), `vpcAccess` (optional, Direct VPC egress
for every service of the template, see below).

`gcp-artifact-registry` takes `serviceAccountKeys: false` to create its admin and
reader service accounts without JSON keys, for orgs enforcing
`iam.disableServiceAccountKeyCreation` (or the managed variant).

Hardened-org switches (all opt-in; leaving one unset does not change existing stacks by itself,
but see the upgrade note below):
- `gcp-cloudsql-postgres`: `edition: ENTERPRISE | ENTERPRISE_PLUS` (new projects default to
  ENTERPRISE_PLUS, which rejects `db-f1-micro`/`db-g1-small`); `proxyWorkloadIdentity: true` runs
  the in-cluster cloud-sql-proxy (app sidecar and db-user-init Job) as a Kubernetes SA bound to its
  Google SA via GKE Workload Identity, with no SA key and no credentials Secret. Consumers also get
  `POSTGRES_INSTANCE_CONNECTION_NAME` (and tpl extension `connection-name`); the parent exports
  `<instance>-connection-name`. `initImage` sets the image of the db-user-init Job; it must
  contain `sh` and `psql`, e.g. `postgres:17-alpine@sha256:<digest>`. Unset, the Job runs
  `alpine:latest` and installs `psql` at run time. Setting it replaces the Job once per consumer
  stack, on that stack's next deploy; the Job only re-runs idempotent `GRANT`s.
- `gcp-bucket`: `uniformBucketLevelAccess: true` for orgs enforcing
  `constraints/storage.uniformBucketLevelAccess`.

**Upgrade note: Cloud SQL proxy on loopback** (releases after `v2026.12.25-68cfcef`). The
cloud-sql-proxy container listens on `127.0.0.1:5432` only, not on the pod IP and not on `::1`.
`POSTGRES_HOST`, `PGHOST`, `POSTGRES_DEP_LOCALHOST_HOST` and the `host` tpl extension are now
`127.0.0.1` instead of `localhost`. On the next deploy of each stack that uses
`gcp-cloudsql-postgres` on Kubernetes, whether or not `initImage` is set:
- the app Deployment rolls once;
- the db-user-init Job is replaced and runs once more (idempotent `GRANT`s). Without `initImage`
  it needs to pull `alpine:latest` and reach the Alpine package repository again.

Replace a hardcoded `localhost` database host with `127.0.0.1`, or read it from `POSTGRES_HOST`.
A client in another pod can no longer connect through this proxy.
Cloud Run consumers have no proxy container; they get one new revision from the changed env value.

Every service gets its own runtime service account (`sc-<hash10>`, no key),
secret env vars as Secret Manager secrets (`<service>-<ENV_NAME>`) mounted via
`secretKeyRef` and pinned to the deployed version, plus
`GOOGLE_CLOUD_PROJECT`, `GOOGLE_CLOUD_REGION`, `SC_COMPUTE=cloudrun` on Components.

Knobs (compose: `cloudExtras:`; Component: top-level `cloudrun:` block):

| Knob | Default (compose / Component) | Notes |
|---|---|---|
| `maxInstances`, `minInstances` | `scale` block or unset / 1, 0 | `min <= max`, `max >= 1` |
| `concurrency` | Cloud Run 80 / 80 | 1..1000 |
| `cpu`, `memory` | unset / `"1"`, `512Mi` (or `maxMemory` MiB) | container limits |
| `cpuIdle` | unset / `true` | `false` = always-on CPU |
| `timeout` | unset / 300 (or `timeout`) | seconds, 1..3600 |
| `ingress` | `all` | `all`, `internal`, `internal-and-cloud-load-balancing` |
| `invoker` | `public` | `public` grants `allUsers` run.invoker; `public-iam-disabled` serves unauthenticated traffic via `invokerIamDisabled` (no `allUsers` binding, works under Domain Restricted Sharing); `authenticated` does neither |
| `invokerMembers` | none | extra run.invoker members (typed, never allUsers) |
| `roles` | none | project-level roles for the service SA |
| `bucketRoles` | none | `[{bucket, role}]` bucket-scoped grants |
| `selfTokenCreator` | `false` | grants the runtime SA `roles/iam.serviceAccountTokenCreator` on itself only (signBlob for GCS signed URLs) |
| `schedules` | none | Cloud Scheduler jobs, see below |
| `schedulerRegion` | template `schedulerRegion`, else `region` | where the Scheduler jobs live; Cloud Scheduler has no `europe-north1`, so set e.g. `europe-west1` there |
| `domainMapping` | `false` | compose `domain:` only: use a v1 DomainMapping instead of the registrar endpoint |
| `vpcAccess` | template `vpcAccess`, else none | Direct VPC egress, see below; replaces the template block as a whole |

Compose `cloudExtras` is decoded strictly: an unknown key (a typo such as
`maxInstance`) fails the deploy, as it does in the Component `cloudrun` block.
Empty or whitespace-only secret values are skipped with a WARN on both paths
(Secret Manager rejects an empty payload). Validation runs before any image is
built. `bucketRoles` entries repeated with the same `(bucket, role)` are granted once.

### Direct VPC egress (`vpcAccess`)

Lets a service reach private-IP-only targets (a Cloud SQL instance with
`publicIp: false`, Memorystore, internal load balancers) through Cloud Run v2
`template.vpcAccess.networkInterfaces`. No Serverless VPC Access connector is created.

```yaml
vpcAccess:
  network: vpc-main            # optional; Cloud Run looks it up from the subnetwork
  subnetwork: run-europe-west1 # required
  egress: PRIVATE_RANGES_ONLY  # or ALL_TRAFFIC; default PRIVATE_RANGES_ONLY
  networkTags: [sc-backup]     # optional, for firewall rules
```

Where it goes: template `config.vpcAccess` in server.yaml (every service of the
template), compose `cloudExtras.vpcAccess`, Component `cloudrun.vpcAccess`. A
per-service block replaces the template block whole (no field merge). Absent
everywhere: the service template has no `vpcAccess`, so existing services plan no diff.

Contract:
- `network`: a name or `projects/P/global/networks/N` (an
  `https://www.googleapis.com/compute/v1/` self-link prefix is accepted).
- `subnetwork`: a name or `projects/P/regions/R/subnetworks/S` (same prefix accepted).
  `R` must equal the template `region`. Required.
- Names resolve to `projects/<P>/...`. `P` is the project of whichever field is a
  full path, else the template `projectId`. Both fields as paths in different
  projects are refused. The plugin sends the resolved paths.
- `egress`: `PRIVATE_RANGES_ONLY` (RFC 1918 and other private ranges go to the VPC,
  the rest straight to the internet) or `ALL_TRAFFIC` (everything goes to the VPC;
  internet then needs Cloud NAT on that subnetwork). Case-insensitive; anything else is refused.
- `networkTags`: GCE tag names (`[a-z][-a-z0-9]{0,62}`), sent sorted and deduplicated.
- Unknown keys fail (strict decode), before any image build or API call.
- Only literal names are taken. `gcp-gke-autopilot-cluster` exports no network or
  subnetwork, and `gcp-cloudsql-postgres` exports no network (its `privateNetwork` is
  config the template cannot read, and has no subnetwork). Referencing an SC resource
  instead would need those resources to export `<res>-network` and `<res>-subnetwork` first.

IAM: the runtime service account needs nothing extra for Direct VPC egress. In
the service project, the Cloud Run service agent already holds what it needs.
On a shared VPC (the subnetwork's project is not `projectId`), the host project
admin must grant the service project's Cloud Run service agent
(`service-<SERVICE_PROJECT_NUMBER>@serverless-robot-prod.iam.gserviceaccount.com`)
`roles/compute.networkUser` on the subnetwork. The plugin logs a WARN naming the host
project and never grants across projects. Firewall rules on the VPC apply to the
service's egress (match on `networkTags` or the subnetwork range).

For Cloud SQL private IP: the instance's `privateNetwork` must be the VPC of
`subnetwork`, and the client connects to the private IP (with the Go connector,
`cloudsqlconn.WithPrivateIP()`); `roles/cloudsql.client` is still needed for the connector.

Schedules: `{name, cron, timeZone=Etc/UTC, path, method=POST, body, headers, appToken, attemptDeadline, retryCount}`.
`retryCount` 0 (the default) is sent as `retryConfig {retryCount: 0, minBackoffDuration: 5s}`:
the provider drops a zero count and GCP then stores no `retryConfig`, which planned an
update on every provision. `5s` is the Cloud Scheduler default.
`cron` is 5-field unix-cron: minute and hour take `0-9 * , / -`, day-of-month also
`? L W`, month and day-of-week also take names (`JAN`, `MON-FRI`).
Each becomes `<service>-<name>` calling `<service-uri><path>` with a Google OIDC
token for the service's own SA in `Authorization` (the SA gets run.invoker) and
`X-SC-Authorization: Bearer <appToken>` when `appToken` is set (stored as a
Pulumi secret; readable in the job config by `cloudscheduler.jobs.get`).

Component dispatch: the template reads `input.ComponentRaw` (`image`, `env`,
`secrets`, `signingKey`, `storage`/`metadata` -> `STORAGE_*`/`METADATA_*`,
`maxMemory`, `timeout`, `cloudrun`), ignores `cloudExtras` (AWS keys), names the
service `<stack>-<component>-<env>` and exports `_endpoint_url`. The service's
`scaling` block is in `ignoreChanges` (the API reads back fields the template never sets), so
a no-change deploy plans no update. SC core wires
`ingress.hostname` through the parent registrar; Cloudflare creates a proxied
CNAME plus a Host-override Worker to `*.run.app`. Compose `domain:` uses the same
registrar call by default and refuses to provision without a registrar.

Precedence on a Component: top-level `secrets`, then `cloudrun.secrets` over them
(`""` removes a key, as in `cloudrun.env`); `signingKey` fills
`SERVICE_JWT_SECRET` only when neither map sets it.

**Ordering: a `bucketRoles` grant on a `gcp-bucket` created in the same provision.**
SC core provisions a stack's resources one at a time in name order, moving a
resource later only for a `${resource:...}` reference or a `uses:` entry. A
Component whose `bucketRoles` names a bucket declared in the same server.yaml is
not ordered after it, so when the Component sorts first (`scc-notifier` <
`scc046-components`) the grant is created before the bucket and fails with 404.
The plugin cannot fix this: the bucket's Provision RPC is only sent after the
Component's returns. Workaround: provision the bucket first (one provision with
only the bucket, then the rest), or give the bucket a name that sorts before the
Components that grant on it.

`gcp:secretmanager/secretVersion:SecretVersion` is advertised in
`ConfigRegeneratedTypes` so per-deploy secret re-mints do not trip SC core's
destructive-replace guard.

## `gcp-artifact-registry`

A Docker repository named `<resource>--<env>`, exported as `<resource>--<env>-url`
(`<location>-docker.pkg.dev/<projectId>/<resource>--<env>`), with an admin
(`repoAdmin`) and a reader service account.

| Knob | Default | Notes |
|---|---|---|
| `projectId`, `credentials`, `location` | required | |
| `docker.immutableTags` | `false` | standard repositories; `docker:` is what makes a standard repository Docker |
| `public` | `false` | `allUsers` reader |
| `domain`, `basicAuth` | none | Cloudflare CNAME + host-override to the registry |
| `cleanupPolicies`, `cleanupPolicyDryRun` | not managed | absent leaves out-of-band retention alone; dry run unless `cleanupPolicyDryRun: false` |
| `serviceAccountKeys` | `true` | `false` creates the SAs without JSON keys |
| `remote` | none | makes it a remote (proxy) repository, see below |

### Remote repository (`remote`)

Proxies and caches an upstream Docker registry (`mode: REMOTE_REPOSITORY`). Cloud Run
in the same project pulls from it with no extra IAM (the Cloud Run service agent
already reads Artifact Registry in its project), so Docker Hub images can be
referenced through Artifact Registry instead of `mirror.gcr.io`:

```yaml
dockerhub:
  type: gcp-artifact-registry
  config:
    projectId: my-project
    credentials: "${auth:gcloud}"
    location: europe-north1
    remote:
      description: Docker Hub proxy
      docker:
        publicRepository: DOCKER_HUB      # or customRepository: https://ghcr.io
      # upstreamCredentials:              # optional; unset pulls anonymously
      #   username: my-dockerhub-user
      #   passwordSecretVersion: projects/my-project/secrets/dockerhub-token/versions/1
```

An image `docker.io/simplecontainer/sc-component-x:tag@sha256:...` is then
`europe-north1-docker.pkg.dev/my-project/dockerhub--<env>/simplecontainer/sc-component-x:tag@sha256:...`
(official images live under `library/`).

- `remote.docker`: exactly one of `publicRepository` (only `DOCKER_HUB`) or
  `customRepository` (an `https://` registry URI, sent as `commonRepository.uri`).
- `remote.upstreamCredentials`: `username` plus `passwordSecretVersion`
  (`projects/P/secrets/S/versions/V`; the token lives in Secret Manager, never in config).
  The plugin grants `roles/secretmanager.secretAccessor` on that secret to the Artifact
  Registry service agent (`service-<PROJECT_NUMBER>@gcp-sa-artifactregistry.iam.gserviceaccount.com`)
  before creating the repository, so the deploying identity needs `secretmanager.secrets.setIamPolicy` there.
- `remote.disableUpstreamValidation`: skips the API's upstream check at create time.
- `remote.description`: description of the upstream.
- Refused with `remote`: a top-level `docker` block (immutable tags are standard-only),
  `public: true` (anyone could pull the upstream through the project, at its cost),
  `domain` and `basicAuth`. `cleanupPolicies` and `serviceAccountKeys` work as on a standard repository.
- Mode and upstream are immutable in Artifact Registry: changing them, or adding
  `remote` to an existing standard repository, replaces the repository and deletes
  what it holds. Declare a new resource instead.

Without `remote` the Repository inputs are exactly what they were before this knob existed.

## GKE control plane access (`controlPlaneAccess`)

On `gcp-gke-autopilot-cluster`. Without the block nothing about the cluster, its
kubeconfig or its consumers changes.

| Key | Effect |
|---|---|
| `dnsEndpoint` | opens the DNS endpoint to callers outside the VPC; IAM `container.clusters.connect` is required |
| `ipEndpoint` | `false` turns the IP endpoints off |
| `authorizedNetworks` | CIDRs allowed on the IP endpoint |
| `allowGcpPublicCidrs` | keeps all Google Cloud public addresses authorised, off by default |
| `kubeconfigEndpoint` | `ip` or `dns`: what the exported kubeconfig uses. Default `ip`, or `dns` when `ipEndpoint` is `false` |
| `caddyIdentifierInState` | confirms that the Caddy provider has its identifier in state; required with `caddy` when the kubeconfig uses `dns` |

Changing the kubeconfig's server address makes pulumi-kubernetes replace every object
in a stack, unless the provider already has a cluster identifier in state. The block
adds that identifier to the kubeconfig, so the order matters:

1. Add the block with `dnsEndpoint: true` only and provision the parent **once with a
   release after `v2026.12.30-b43d183`**, kubeconfig still on `ip`. On a cluster with
   `caddy` this puts the identifier into the state of the Caddy provider. The apply must update that provider,
   not replace it. The preview can report a replacement anyway, when a cluster output that
   feeds the kubeconfig is still unknown at that point. The reliable check is that the
   `server` address in the kubeconfig does not change in this step and that, after the
   apply, the provider has `clusterIdentifier` in state (step 3).
2. Redeploy **every** consumer stack once, with a plugin release that has
   `kubeconfigEndpoint`. An older release ignores the identifier. The preview shows the
   Kubernetes provider updated with `clusterIdentifier` and nothing replaced.
3. **Gate:** check each consumer's state, not its deploy log. Every
   `pulumi:providers:kubernetes` resource built from this cluster must have
   `clusterIdentifier` in its inputs (`pulumi stack export`). Do not go on while one
   is missing: that stack's objects would all be replaced. With `caddy`, check the parent
   too: the provider is `<cluster>--<env>-caddy-kubeprovider`.
4. Set `kubeconfigEndpoint: dns`, provision, redeploy the consumers. With `caddy`, set
   `caddyIdentifierInState: true` in the same change; the switch is refused without it.
5. Restrict `authorizedNetworks` or set `ipEndpoint: false`.

**Rollback:** set `kubeconfigEndpoint: ip` and keep the block; the IP endpoint must be on
and reachable from the deploy runners. Removing the block after the switch to DNS
**replaces every object in every consumer stack, and Caddy**: the server address changes and the
identifier goes away in the same step. The cluster's endpoint settings stay as they were.

**The identifier** is `projects/<projectId>/locations/<location>/clusters/<name>`:

- None of the three may change. A different string replaces every object.
- A cluster destroyed and recreated under the same name keeps the identifier, so the
  provider is no longer replaced and consumer state still lists objects that are gone.
  Run `pulumi refresh` on every consumer before its next deploy.

**With `caddy`: never add the block and move the kubeconfig to DNS in the same provision.**
That **replaces Caddy and its load balancer**, so the ingress address changes and traffic
stops until DNS follows. Both `kubeconfigEndpoint: dns` and `ipEndpoint: false` move the
kubeconfig. The same happens if step 1 ran only with an older release, which did not give
the Caddy provider an identifier. The plugin does not see the previous state, so it refuses
a DNS kubeconfig with `caddy` until `caddyIdentifierInState: true` confirms that step 3 was
checked. The field has no other effect: set wrongly, it lets the replacement through. Keep
it set while the kubeconfig is on DNS. A new cluster created directly on DNS has nothing to
replace, but needs the field too.

**Upgrade note: SC core bump** (releases after `v2026.12.30-b43d183`). Without a
`controlPlaneAccess` block, no Kubernetes provider gets a new input. Two things still
happen once on existing stacks:

- **Clusters with `caddy`:** the next provision of the parent restarts Caddy. A comment in
  its init container script changed in SC core, so the Deployment is updated in place with a
  rolling update. The Service and its load balancer stay.
- **Client stacks with `security.enabled`:** the next deploy runs the image scan, sign,
  verify, SBOM and provenance commands again, even for an image that did not change. They
  need what a deploy of a new image needs (registry access, signing identity or key). A scan
  with `failOn` and without `softFail` uses the current vulnerability data, so it can now
  fail on an image that passed before.

**Adopted clusters:** the block does not change the cluster, it only picks the kubeconfig
endpoint. `dns` is refused while the live cluster keeps the DNS endpoint closed to
external traffic.

## Caddy certificate storage (`caddyStorageAuth`)

On `gcp-gke-autopilot-cluster` with `caddy`. Caddy keeps its ACME certificates in the bucket
`<cluster>--<env>-caddy-acme` and has `roles/storage.objectAdmin` on that bucket only.

| `caddyStorageAuth` | Google service account and key | Bucket access of Caddy's Kubernetes service account |
|---|---|---|
| `key` (default) | created, key mounted into the Caddy pods | no |
| `prepareWorkloadIdentity` | created, key mounted and used | granted, not used yet |
| `workloadIdentity` | none | granted and used, via Workload Identity Federation for GKE |

**Existing cluster:** provision with `prepareWorkloadIdentity`, wait at least 10 minutes, then
provision with `workloadIdentity`. Do not skip the first step: an IAM grant takes minutes to
become effective, Caddy reads its certificates once at start, and it does not retry one it was
refused. Caddy would report ready and serve no TLS for those sites until the next restart. The
second step rolls Caddy, then deletes the key and the service account. A failed rollout leaves
both in place. To roll back, set `prepareWorkloadIdentity`, and restart Caddy if certificates
are missing after it.

`workloadIdentity` and `prepareWorkloadIdentity` also need `resourcemanager.projects.get` on the
project, to read its number. Autopilot clusters always have Workload Identity; the plugin creates
no other kind of cluster, and deploys no Caddy on an adopted one.

**Upgrade note: bucket-scoped role** (releases after `v2026.12.30-8694c5f`). Earlier releases
granted `roles/storage.objectAdmin` on the whole project. On the next provision of the parent:

- The grant on the bucket is created first and the project-level one is deleted last. If the
  first fails, the second stays. Caddy is not restarted by this change.
- The provisioning identity needs `storage.buckets.getIamPolicy` and
  `storage.buckets.setIamPolicy` on the ACME bucket, and
  `resourcemanager.projects.getIamPolicy` and `resourcemanager.projects.setIamPolicy` to remove
  the old grant.
- For about 10 minutes afterwards, do not restart Caddy. Deploying a client stack with a domain
  restarts it too.
- Anything else that used this service account for other buckets loses that access.

## `gcp-redis`

```yaml
cache:
  type: gcp-redis
  config:
    projectId: my-project
    credentials: "${auth:gcloud}"
    region: europe-north1
    memorySizeGb: 1
    authEnabled: true                             # optional
    transitEncryptionMode: SERVER_AUTHENTICATION  # optional; or DISABLED
```

| Config | Env vars in a `uses:` consumer | `${resource:cache.*}` |
|---|---|---|
| always | `REDIS_HOST`, `REDIS_PORT` | `host`, `port` |
| `authEnabled: true` | adds `REDIS_PASSWORD` (secret) | adds `password` |
| `transitEncryptionMode: SERVER_AUTHENTICATION` | adds `REDIS_SCHEME` (`rediss`) and `REDIS_CA_CERT` (PEM, one or more certificates); `REDIS_PORT` is the instance's TLS port | adds `scheme`, `ca-cert` |

With both fields unset, the instance inputs, stack exports and consumer env are what they
were before the fields existed. Provision the parent stack before its consumers: a consumer
refuses to deploy when the parent has not exported the password or the certificate yet.

Changing an existing instance:

- `authEnabled` is updated in place; host and data are kept. Consumers that do not send the
  password yet fail once they reconnect (on Redis 5.0 and older, at once), so redeploy them
  right after the parent. Each time AUTH is turned on, a new password is generated.
- `transitEncryptionMode` **replaces the instance**: the data is lost and the host changes.
  Removing `SERVER_AUTHENTICATION` replaces it too. Consumers must be redeployed.
- AUTH alone sends the password unencrypted; combine it with TLS.
- The CA certificate reaches consumers at deploy time. After Google adds a new CA, refresh
  and provision the parent stack, then redeploy consumers before the old CA expires.

Using the values:

- Use `${resource:<name>.password}` only under `secrets:`; under `env:` it ends up in plain text.
- `REDIS_*` names carry no resource prefix, and the first `gcp-redis` resource to set a name wins.
  A consumer of two of them can get the host of one and the password of the other, so with
  different security settings use the `${resource:<name>.*}` form for each.

With `adopt: true`, these two fields never change the live instance: a value that differs from
it is refused, and an unset field keeps the live AUTH or TLS setting. In that case a warning is
logged, because consumers get no password or CA certificate until the field is set.

## Not shipped yet

- `gcp-cloudsql-postgres`, `gcp-docker-image-push`,
  `gcp-gke-autopilot-cluster` — resource lifts queued (phases 4c-4h).
- `gcp-static-website`, `gcp-gke-autopilot`: template lifts.
  Blocked on
  [`forge/docs/roadmap/items/sc-plugin-template-type-has-no-wire-path.md`](https://github.com/simple-container-com/forge/blob/main/docs/roadmap/items/sc-plugin-template-type-has-no-wire-path.md)
  — `SchemaResponse` has no `template_types` field yet.
- Adoption path for existing buckets (`adopt: true`) — refused with a
  loud error until lifted.

## Release cadence

Releases cut on every merge to `main` via GitHub Actions
(`.github/workflows/release.yml`). CalVer tags of the shape
`vYYYY.MM.DD-<short-sha>` and SemVer-looking tags from manual pushes
both work; the release workflow emits four assets per cut: three
binaries (`linux-amd64`, `linux-arm64`, `darwin-arm64`) and a
`sha256sums.txt`.

Operators pin a release in their stack's `plugins:` block:

```yaml
plugins:
  gcp:
    source:
      type: github-release
      repository: simple-container-com/sc-plugin-gcp
      version: v2026.11.07-482e2e0
```

See [`docs/docs/guides/upgrading-to-plugins.md`](https://github.com/simple-container-com/api/blob/main/docs/docs/guides/upgrading-to-plugins.md)
in api for the operator-facing pin workflow.

## Repo layout

Two Go modules:

- `api/` — the config tier. Lifted types + constants + `init()`
  registrations SC core reads at parse time. Lightweight (no
  pulumi-gcp SDK). SC core depends on this module via its own `go.mod`.
- `plugin/` — the binary + provisioning tier. Imports pulumi-gcp SDK
  (~500 MB in the module cache). Not imported by SC core; invoked as a
  subprocess over the SC plugin bus.

The two-module split is why extracting a plugin is worth the work: an
SC core consumer no longer transitively pulls pulumi-gcp when it only
needs the type discriminators.

## Trap checklist baked in

See [`TRAPS.md`](TRAPS.md) for the fifteen-trap index inherited from
the shared `sc-plugin-echo` template. Three worth calling out for this
plugin specifically:

- **Trap 1 (defer-done cascade).** Every RPC uses
  `runtime.NewContext(stdctx, header, …)` + `defer runtime.Settle(...)`
  rather than `pctx.Close()`. Do not revert.
- **Trap 14 (compute collector loses env vars).** The compute
  processors write through the shared `pApi.ComputeContextCollector`
  passed in; they never reimplement a local collector.
- **Trap 20 (`string` field with structured content, deploy-time
  refusal).** `api.Credentials.Credentials` is a `string` holding the
  service-account JSON document; every opaque-path decode of a GCP
  config inherits the hazard. See
  [`forge/docs/design/2026-11-01/plugin-extraction-playbook/`](https://github.com/simple-container-com/forge/tree/main/docs/design/2026-11-01/plugin-extraction-playbook/)
  Trap 20.

## Development

```bash
cd api    && go test ./...      # config tier tests
cd plugin && go test ./...      # provisioning tier tests
cd plugin && go build ./...     # binary
```

Pulumi-gcp SDK version is pinned in `plugin/go.mod` and must match the
version advertised in `Schema.PulumiPlugins` — a test guards this
(see `plugin/cmd/sc-plugin-gcp/main_test.go:TestSchema_PulumiPluginsVersion_MatchesGoMod`).

Live `sc preview` roundtrip verified 2026-11-06 against a disposable
GCP project (`forge-migration-smoke`): plugin binary downloaded from
GitHub Release via SC's fetcher, Schema RPC answered, Provision
dispatched, pulumi-gcp built the provider, preview planned seven
resources end-to-end. See roadmap item for the full trace.
