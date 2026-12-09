# keda-trino-scaler Implementation Plan

**Goal:** A KEDA external scaler that runs a Trino query and returns its single number, shipped as an
image and a Helm chart, proven by a kind test that scales a real Trino cluster up and down.

**Architecture:** One flat Go package `main`: `scaler.go` implements KEDA's `ExternalScaler` gRPC
service (metadata parsing, host allowlist, query through the Trino Go client, 2-second result cache);
`main.go` reads env config and serves gRPC plus the health service. Generated gRPC stubs live in
`externalscaler/`.

**Tech Stack:** Go 1.27, `github.com/trinodb/trino-go-client` v1.6.0, `google.golang.org/grpc`
v1.85.0, `google.golang.org/protobuf` v1.36.12, Helm chart, kind v0.33.0, KEDA chart 2.20.2, Trino
chart 1.45.0 (Trino 484).

**Spec:** `docs/specs/2026-12-09-keda-trino-scaler-design.md`

## Global Constraints

- Module path `github.com/sdaberdaku/keda-trino-scaler`, `go 1.27`, license Apache-2.0.
- No Go toolchain is assumed on the host. Every Go command runs through `make`, which uses a local
  `go` if present and otherwise the `golang:1.27` container.
- Dependencies: only the three listed above plus the standard library. Anything else needs a reason
  in the task report.
- Constants: metric name `trino`, cache TTL `2s`, default `queryTimeout` `30s`, source
  `keda-trino-scaler`, default listen address `:9090`.
- Env names: `TRINO_USERNAME`, `TRINO_PASSWORD`, `TRINO_ALLOWED_HOSTS`, `LISTEN_ADDRESS`.
- Metadata keys: `serverAddress`, `query`, `targetQueryValue`, `activationTargetQueryValue`,
  `catalog`, `schema`, `queryTimeout`. Unknown keys (KEDA adds `scalerAddress` and others) are ignored.
- gRPC codes: bad metadata or disallowed host -> `InvalidArgument`; query failure -> `Unavailable`.
- The scaler never returns 0 for a failed or empty result.
- Public repository: examples use `trino.example.com` and the user `keda`; no company names, no
  internal hostnames, no tool or assistant attribution in files or commit messages.
- Commit after each task with a conventional message (`feat:`, `test:`, `ci:`, `docs:`, `chore:`).

## Review Focus

1. `serverAddress` carrying credentials, a path or a query string (`https://u:p@host/x?y`): rejected
   as `InvalidArgument`, never forwarded. (Task 2)
2. Allowlist comparison: `https://TRINO.Example.com:8443` matches the entry `trino.example.com`
   (case-insensitive, port ignored); `trino.example.com.evil.net` does not. (Task 2)
3. Result types: `count(*)` returns bigint, `ceil(x / 2e0)` double, decimals arrive as strings. All
   three become a float; a varchar that is not a number is an error. (Task 2)
4. Many callers at once: 20 concurrent `GetMetrics` calls for the same trigger produce one Trino
   query. (Task 2)
5. A Trino-side failure (access denied, syntax error) reaches the operator: the gRPC error message
   contains Trino's own message. (Task 2)

---

### Task 1: Module, gRPC stubs, Makefile

**Files:**
- Create: `go.mod`, `go.sum`, `Makefile`, `.gitignore`, `LICENSE`
- Create: `externalscaler/externalscaler.proto`, `externalscaler/externalscaler.pb.go`,
  `externalscaler/externalscaler_grpc.pb.go`

**Interfaces:**
- Produces: package `github.com/sdaberdaku/keda-trino-scaler/externalscaler` with
  `ExternalScalerServer`, `UnimplementedExternalScalerServer`, `RegisterExternalScalerServer`,
  `NewExternalScalerClient`, and messages `ScaledObjectRef{Name, Namespace, ScalerMetadata}`,
  `IsActiveResponse{Result}`, `GetMetricSpecResponse{MetricSpecs}`,
  `MetricSpec{MetricName, TargetSizeFloat}`, `GetMetricsRequest{ScaledObjectRef, MetricName}`,
  `GetMetricsResponse{MetricValues}`, `MetricValue{MetricName, MetricValueFloat}`.
- Produces: make targets `proto`, `test`, `build`, `image`, `chart-lint`, `e2e` (the last three may
  be stubs that later tasks fill).

- [ ] **Step 1:** Fetch the contract unchanged from KEDA v2.20.2
  (`pkg/scalers/externalscaler/externalscaler.proto`), add a header comment naming the source and its
  Apache-2.0 license, and set `option go_package` to the module's `externalscaler` package.
- [ ] **Step 2:** `Makefile`: `GO_IMAGE ?= golang:1.27`; a `GO` variable that is `go` when found on
  `PATH`, otherwise `docker run --rm` of `GO_IMAGE` with the repo mounted, the caller's uid/gid, and
  build and module caches in a host cache directory. `proto` installs `protoc`,
  `protoc-gen-go` v1.36.12 and `protoc-gen-go-grpc` (pin the version `@latest` resolves to) inside
  the container and generates with `paths=source_relative`. `test` runs `go vet ./...` and
  `go test -race ./...`. `build` writes `bin/keda-trino-scaler`.
- [ ] **Step 3:** `make proto`, then `go mod tidy` through `make`. Commit the generated files.
- [ ] **Step 4:** `.gitignore` (`bin/`, `.bin/`, `*.tgz`), `LICENSE` (Apache-2.0 full text).
- [ ] **Step 5: Verify.** `make proto && git diff --exit-code externalscaler/` shows no change;
  `make test` exits 0.
- [ ] **Step 6:** Commit `chore: module, external scaler stubs, makefile`.

### Task 2: The scaler

**Files:**
- Create: `scaler.go`
- Test: `scaler_test.go`

**Interfaces:**
- Consumes: Task 1's `externalscaler` package.
- Produces:

```go
type Config struct {
    Username     string
    Password     string
    AllowedHosts []string     // hostnames, compared case-insensitively
    HTTPClient   *http.Client // nil = the Trino client's default; tests inject a TLS test client
}

func NewScaler(cfg Config) *Scaler

// *Scaler implements externalscaler.ExternalScalerServer:
//   IsActive(ctx, *ScaledObjectRef) (*IsActiveResponse, error)
//   GetMetricSpec(ctx, *ScaledObjectRef) (*GetMetricSpecResponse, error)
//   GetMetrics(ctx, *GetMetricsRequest) (*GetMetricsResponse, error)
// StreamIsActive comes from the embedded UnimplementedExternalScalerServer.
```

- [ ] **Step 1: Test helper.** `fakeTrino(t, handler)` built on `httptest` (plain and TLS variants)
  serving `POST /v1/statement`. A success answers in one response, without `nextUri`: one column of
  the given Trino type and one row. A failure answers with Trino's `error` object. Read the Trino Go
  client v1.6.0 in the module cache and shape the JSON to what it accepts; the helper counts requests
  and records headers.
- [ ] **Step 2: Failing tests.** Each builds `NewScaler` against the fake and calls the gRPC methods
  directly.

| Test | Assertion |
|---|---|
| `TestGetMetricSpec` | metadata `targetQueryValue: "2.5"` -> one spec, `MetricName == "trino"`, `TargetSizeFloat == 2.5`; no Trino request made |
| `TestGetMetricsValueTypes` | fake returns bigint `7`, double `3.5`, decimal `"12.25"` -> `MetricValueFloat` 7, 3.5, 12.25, `MetricName` echoes the request's |
| `TestIsActive` | value 3 with `activationTargetQueryValue` unset -> true; `"3"` -> false; `"2.9"` -> true; value 0 unset -> false |
| `TestRequestShape` | over the TLS fake with `Password: "s3cret"`: request has basic auth `keda:s3cret`, `X-Trino-Source: keda-trino-scaler`, `X-Trino-Catalog`/`X-Trino-Schema` from metadata, body equals the query |
| `TestCachePairCostsOneQuery` | `GetMetrics` then `IsActive` -> fake saw 1 request; a different query -> 2 |
| `TestCacheExpires` | scaler built with a short TTL (unexported field set in the test); second call after it -> 2 requests |
| `TestCacheConcurrent` | 20 goroutines `GetMetrics` -> 1 request, all get the same value |
| `TestErrorsAreNotCached` | fake fails once then succeeds -> first call errors, second returns the value |
| `TestBadResults` | NULL, zero rows, two columns, varchar `"abc"`, `NaN`, `Infinity` -> each `codes.Unavailable` |
| `TestTrinoErrorMessage` | fake error `Access Denied: Cannot select from table` -> `codes.Unavailable`, message contains that text |
| `TestQueryTimeout` | fake sleeps 500ms, `queryTimeout: 50ms` -> `codes.Unavailable` in well under 500ms |
| `TestMetadataValidation` | each is `codes.InvalidArgument`: missing `serverAddress`, missing `query`, missing or non-numeric or `<= 0` `targetQueryValue`, non-numeric `activationTargetQueryValue`, `queryTimeout` of `abc` or `0s`, scheme `ftp`, `https://u:p@host`, `https://host/path`, `https://host?x=1` |
| `TestAllowlist` | allowed `trino.example.com`: `https://TRINO.Example.com:8443` passes; `https://trino.example.com.evil.net` and `https://other` are `InvalidArgument` and the fake sees no request |
| `TestPasswordNeedsTLS` | `Password` set and `http://` address -> `InvalidArgument` naming HTTPS; empty `Password` and `http://` -> works |

- [ ] **Step 3:** `make test`: the tests fail to compile or fail.
- [ ] **Step 4: Implement `scaler.go`.** Decisions the tests do not fix: open the Trino connection
  per query and close it (no handle cache; the HTTP client pools connections); pass the request
  context with a `queryTimeout` deadline so the client cancels the query on the server; cache entries
  hold their own lock so one slow query does not block other triggers; log each query's duration and
  outcome with `log/slog` (never the password).
- [ ] **Step 5:** `make test` passes, including `-race`.
- [ ] **Step 6:** Commit `feat: trino external scaler`.

### Task 3: Entry point and image

**Files:**
- Create: `main.go`, `Dockerfile`, `.dockerignore`
- Test: `main_test.go`

**Interfaces:**
- Consumes: `Config`, `NewScaler` from Task 2.
- Produces:

```go
func loadConfig(getenv func(string) string) (cfg Config, listen string, err error)
func newServer(s *Scaler) *grpc.Server // ExternalScaler + grpc health, status SERVING
```

- Produces: `make image` builds `keda-trino-scaler:dev` (override with `IMAGE=`).

- [ ] **Step 1: Failing tests.**

| Test | Assertion |
|---|---|
| `TestLoadConfig` | all set -> fields filled, `TRINO_ALLOWED_HOSTS=" A.example.com, b.example.com "` -> `["a.example.com","b.example.com"]`, listen `:9090` by default and `LISTEN_ADDRESS` when set |
| `TestLoadConfigErrors` | missing `TRINO_USERNAME` -> error naming it; missing or empty `TRINO_ALLOWED_HOSTS` -> error naming it |
| `TestServer` | `newServer` on `127.0.0.1:0`: health `Check` returns `SERVING`; `GetMetricSpec` through a gRPC client returns `trino`; `StreamIsActive` returns `codes.Unimplemented` |

- [ ] **Step 2:** `make test` fails.
- [ ] **Step 3: Implement `main.go`.** `main` exits 1 with the config error on stderr, logs JSON with
  `log/slog`, and stops gracefully on SIGTERM/SIGINT.
- [ ] **Step 4:** `Dockerfile`: build stage on `golang:1.27` pinned to the build platform,
  cross-compiling with `CGO_ENABLED=0`, `-trimpath`, `-ldflags "-s -w"`; final stage
  `gcr.io/distroless/static-debian12:nonroot`, `EXPOSE 9090`.
- [ ] **Step 5: Verify.** `make test` passes. `make image` builds.
  `docker run --rm keda-trino-scaler:dev` exits 1 and prints the missing variable.
- [ ] **Step 6:** Commit `feat: entry point and container image`.

### Task 4: Helm chart

**Files:**
- Create: `charts/keda-trino-scaler/Chart.yaml`, `values.yaml`, `.helmignore`,
  `templates/_helpers.tpl`, `templates/deployment.yaml`, `templates/service.yaml`,
  `templates/serviceaccount.yaml`

**Interfaces:**
- Produces: chart `keda-trino-scaler`, version and appVersion `0.1.0`. Values:

```yaml
image:
  repository: ghcr.io/sdaberdaku/keda-trino-scaler
  tag: ""                # defaults to the chart appVersion
  pullPolicy: IfNotPresent
imagePullSecrets: []
trino:
  allowedHosts: []       # required: hostnames the scaler may query
  existingSecret: ""     # required: Secret with key `username` and optional key `password`
service:
  port: 9090
resources: {}
nodeSelector: {}
tolerations: []
affinity: {}
podAnnotations: {}
podLabels: {}
```

- Produces: Service named after the release fullname, port name `grpc`.

- [ ] **Step 1:** Templates. Deployment: one replica, env `TRINO_USERNAME` and `TRINO_PASSWORD` from
  the Secret (`password` key `optional: true`), `TRINO_ALLOWED_HOSTS` joined with commas, native
  `grpc` readiness and liveness probes on the service port, `runAsNonRoot`, read-only root
  filesystem, all capabilities dropped, seccomp `RuntimeDefault`, service account token not mounted.
  Empty `trino.allowedHosts` or `trino.existingSecret` fails the render with a message naming the
  value.
- [ ] **Step 2: `make chart-lint`.** `helm lint` with both required values set; `helm template`
  without each required value exits non-zero; the rendered Deployment contains the three env names,
  `optional: true` on the password and `readOnlyRootFilesystem: true`.
- [ ] **Step 3:** `make chart-lint` passes.
- [ ] **Step 4:** Commit `feat: helm chart`.

### Task 5: Integration test on kind

**Files:**
- Create: `e2e/run.sh`, `e2e/trino-values.yaml`, `e2e/scaler-values.yaml`, `e2e/workload.yaml`,
  `e2e/rejected.yaml`
- Modify: `Makefile` (`e2e` target)

**Interfaces:**
- Consumes: `make image`, the chart from Task 4.
- Produces: `make e2e` exits 0 only when all four cases pass. `KEEP_CLUSTER=1` keeps the cluster.
  The Trino access rules and resource groups in `e2e/trino-values.yaml` are the reference the README
  copies in Task 7.

Pinned versions, each on its own line with a `# renovate:` comment: kind `v0.33.0` (downloaded to
`.bin/kind`; never the host's kind), node image `kindest/node:v1.35.8`, KEDA chart `2.20.2`, Trino
chart `1.45.0`. `kubectl`, `helm` and `docker` come from `PATH`.

Layout: cluster `keda-trino-scaler-e2e`; KEDA in namespace `keda`; Trino and the scaler together in
namespace `trino`; the second workload in namespace `workload`.

Trino (official `trino/trino` chart; read `helm show values` for the keys):
- one coordinator that runs no splits, workers owned by the chart's `server.keda` block: min 1,
  max 3, `pollingInterval: 5`, scale-down stabilization 30s, `fallback` unset.
- catalogs `jmx`, `tpch`, `memory`; small heaps and matching memory limits (2G heap per node is
  enough); worker CPU capped so the coordinator stays responsive under load.
- no authentication (plain HTTP, any `X-Trino-User`); `admin` does setup, `keda` is the scaler.
- file-based access control:

```json
{
  "catalogs": [
    {"user": "admin", "allow": "all"},
    {"user": "keda", "catalog": "(jmx|memory)", "allow": "read-only"},
    {"user": "keda", "allow": "none"}
  ],
  "tables": [
    {"user": "admin", "privileges": ["SELECT", "INSERT", "DELETE", "UPDATE", "OWNERSHIP"]},
    {"user": "keda", "catalog": "jmx", "schema": "current",
     "table": "trino\\.execution\\.resourcegroups:name=global,type=internalresourcegroup",
     "privileges": ["SELECT"]},
    {"user": "keda", "catalog": "memory", "schema": "default", "table": "jobs", "privileges": ["SELECT"]},
    {"user": "keda", "privileges": []}
  ]
}
```

- resource groups: root `global` (`jmxExport: true`, concurrency 100) and root `keda` (concurrency
  10, max queued 10); selectors `user: keda -> keda` first, then everything `-> global`.

Scaler: this repo's chart, image built by `make image` and loaded into kind, Secret with only
`username: keda`, `trino.allowedHosts: [trino.trino.svc.cluster.local]`.

Cases, in this order (the memory connector loses its data when the worker set changes, so the row
count case runs while Trino is still at one worker):

1. **Access rules.** As `keda` through the coordinator: the Trino trigger query below succeeds;
   `SELECT * FROM jmx.current."java.lang:type=runtime"`,
   `SELECT * FROM jmx.current."trino.execution.resourcegroups:*"`, and
   `SELECT 1 FROM tpch.tiny.nation` each fail with `Access Denied`.
2. **Row count, activation path.** `workload.yaml`: a pause-image Deployment with a ScaledObject, min
   0, max 2, `pollingInterval: 5`, `cooldownPeriod: 10`, query
   `SELECT count(*) FROM memory.default.jobs`, `targetQueryValue: "1"`. Empty table: stays at 0 for
   30s. Insert 3 rows as `admin`: reaches 2. Delete the rows: returns to 0. Then delete this
   ScaledObject.
3. **Trino scales itself.** Trigger in the Trino chart's `server.keda.triggers`:
   `SELECT ceil(max(runningqueries) / 2e0) FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"`,
   `targetQueryValue: "1"`, `metricType: AverageValue`, `useCachedMetrics: true`. A Job runs 6
   concurrent `SELECT count(*) FROM tpch.sf10000.lineitem` as `admin` with
   `query_max_execution_time` of 4 minutes. `trino-worker` reaches 3 replicas and
   `system.runtime.nodes` reports 3 active workers; after the queries end it returns to 1. It is
   never 0.
4. **Disallowed host.** `rejected.yaml`: a ScaledObject whose `serverAddress` is
   `http://not-allowed.example.com:8080`. Its `Ready` condition becomes `False` and the scaler log
   names the rejected host.

- [ ] **Step 1:** Write the values and manifests above.
- [ ] **Step 2:** `e2e/run.sh` with `set -euo pipefail`: create cluster, install, run the cases.
  Waits are polling loops with a timeout and a message; no bare `sleep` as a wait. On failure print
  the ScaledObjects, HPAs, scaler logs and KEDA operator logs. Delete the cluster on exit unless
  `KEEP_CLUSTER=1`.
- [ ] **Step 3:** Run `make e2e` until it passes twice in a row.
- [ ] **Step 4:** Commit `test: kind integration test with a real trino cluster`.

Stop and report instead of working around it if: the pinned table rule lets the wildcard table
through, `keda` cannot run the trigger query with these rules, or the resource-group MBean table is
not named as written. Those change the documented setup.

### Task 6: CI, release, Renovate

**Files:**
- Create: `.github/workflows/ci.yml`, `.github/workflows/release.yml`, `renovate.json`

**Interfaces:**
- Consumes: make targets `test`, `chart-lint`, `e2e`, `image`.
- Produces: required check `ci-ok`; a tag `vX.Y.Z` publishes
  `ghcr.io/sdaberdaku/keda-trino-scaler:X.Y.Z` (amd64 + arm64), the chart at
  `oci://ghcr.io/sdaberdaku/charts/keda-trino-scaler` version `X.Y.Z`, and a GitHub Release.

- [ ] **Step 1:** `ci.yml`: on pull requests (draft pull requests are skipped) and pushes to `main`.
  Jobs `test` (`make test`, `make chart-lint`), `e2e` (`make e2e`), and `ci-ok`, which needs both and
  fails unless both succeeded. Least-privilege `permissions`, a concurrency group per ref, actions
  pinned by commit SHA with the version in a comment.
- [ ] **Step 2:** `release.yml`: on tags `v*.*.*`. Fails unless the tag equals the chart `version`
  and `appVersion` and `CHANGELOG.md` has a section for it. Builds and pushes the multi-arch image,
  packages and pushes the chart, creates the GitHub Release with that changelog section as notes.
- [ ] **Step 3:** `renovate.json`: `config:recommended`; Go modules, Dockerfile, GitHub Actions
  digests; a regex manager for the `# renovate:` lines in `e2e/run.sh` and `GO_IMAGE` in the Makefile.
- [ ] **Step 4: Verify.** `actionlint` (container `rhysd/actionlint`) reports nothing;
  `jq . renovate.json` parses.
- [ ] **Step 5:** Commit `ci: workflows and renovate`.

### Task 7: README and changelog

**Files:**
- Create: `README.md`, `CHANGELOG.md`

- [ ] **Step 1:** `README.md`, in this order: what it is (three sentences); install (chart, Secret,
  allowed hosts); a first ScaledObject (row count example); trigger reference and process
  configuration (the two tables from the spec); "Scaling Trino workers from its own metrics" with the
  Trino-side setup (jmx catalog, user, access rules, resource groups copied from
  `e2e/trino-values.yaml`), the running-queries trigger, and the same signals shown once as separate
  triggers and once as one `greatest(...)` query; "What to know" (needs one worker; polls are
  queries; KEDA polls triggers concurrently; event listeners see the polls; `useCachedMetrics`;
  errors and `fallback`); development (`make test`, `make e2e`); license.
- [ ] **Step 2:** `CHANGELOG.md` with `## 0.1.0` and one line per feature.
- [ ] **Step 3: Verify.** Every YAML and JSON block in the README parses; every metadata key, env
  name and value key matches the code and chart.
- [ ] **Step 4:** Commit `docs: readme and changelog`.

## Deferred

Artifact Hub metadata (`artifacthub-repo.yml`) needs a repository ID that exists only after the
repository is registered there; it is added then.
