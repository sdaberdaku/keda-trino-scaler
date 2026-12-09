# keda-trino-scaler design

Date: 2026-12-09

## Intent

KEDA can scale on PostgreSQL, MySQL or ClickHouse query results, but has no way to ask Trino.
People who autoscale Trino workers today scrape coordinator JMX into Prometheus and point KEDA's
Prometheus scaler at it: an exporter, a scrape, a time-series store and a query API between the
coordinator and the autoscaler, each adding delay and a way to fail.

This project is a KEDA external scaler that runs a SQL query against a Trino coordinator and
returns the single number in the result. With Trino's JMX connector, the coordinator's own metrics
become a table, so the autoscaler reads them at the source. The same scaler scales any workload on
any Trino query (rows waiting in a table, for example).

## Goals

- One query in, one number out, over Trino's HTTP protocol, authenticated with a password, an access
  token, OAuth2 client credentials or Kerberos over HTTPS.
- Works with KEDA 2.20 and later as `type: external`, no change to KEDA.
- Safe to run with a low-privilege Trino user; documents the Trino-side setup that keeps it so.
- Ships as a container image and a Helm chart, with an integration test that scales a real Trino
  cluster up and down on kind.
- Trigger parameters named like KEDA's built-in SQL scalers, so a later built-in port keeps them.

## Non-goals

- Scaling Trino workers from zero. With no workers and a coordinator that does not run splits,
  Trino cannot execute any query, so there is nothing to read. Keep one worker, or use KEDA's
  `fallback`.
- More than one set of Trino credentials per scaler deployment.
- OAuth2 flows that need a user or a browser.
- Several metrics from one query. Combine signals in SQL (`greatest(...)`) or use several triggers.
- Push scaling (`external-push`), TLS on the gRPC port, the scaler's own Prometheus metrics.

## Anti-goals

- The scaler must never report 0 because something went wrong. An error is an error; KEDA's
  `fallback` decides what to do with it.
- The scaler must never send a credential to a host the operator did not list. The OAuth2 client
  secret goes only to the configured token endpoint.

## Constraints

- KEDA does not forward `TriggerAuthentication` to external scalers. Only trigger `metadata` reaches
  the scaler, so credentials live with the scaler.
- KEDA calls `GetMetrics` and then `IsActive` on every poll, and polls all triggers of a
  ScaledObject concurrently.
- The Trino Go client refuses to send a password or an access token over plain HTTP, and refuses its
  own TLS settings when it is given an HTTP client. The scaler builds the HTTP client, so the CA and
  the client certificate live on that client's transport.
- Every poll is a real Trino query: it takes a resource-group slot, counts as a running query and
  reaches event listeners.

## Approaches

1. **External gRPC scaler (chosen).** A small Go service implementing KEDA's `ExternalScaler`
   contract. Works on released KEDA versions today and has its own release cycle. Costs one extra
   Deployment and keeps credentials outside `TriggerAuthentication`.
2. **Built-in KEDA scaler.** The best end state for users (`type: trino`, credentials through
   `TriggerAuthentication`), but it depends on upstream accepting a proposal and on a KEDA release.
   Kept open: parameter names are chosen so the core ports over.
3. **No new code: KEDA's `metrics-api` scaler against Trino's `/metrics` endpoint.** No polling
   queries and it works with zero workers, but one metric per trigger, arithmetic only through
   `scalingModifiers`, and no SQL, so nothing beyond coordinator metrics.

Result shape: one row with one numeric column. A multi-column mode (one query, several metrics) was
considered and dropped: SQL already combines signals, and several triggers already split them.

## Design

### Trigger

```yaml
triggers:
- type: external
  metricType: AverageValue
  useCachedMetrics: true
  metadata:
    scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
    serverAddress: https://trino.example.com
    query: SELECT count(*) FROM memory.default.jobs
    targetQueryValue: "5"
    activationTargetQueryValue: "0"
    catalog: memory
    schema: default
    queryTimeout: 30s
```

| Key | Required | Default | Meaning |
|---|---|---|---|
| `serverAddress` | yes | | `http(s)://host[:port]` of the coordinator |
| `query` | yes | | Returns one row with one numeric column |
| `targetQueryValue` | yes | | Target for the HPA (float) |
| `activationTargetQueryValue` | no | `0` | Active when the value is above this |
| `catalog`, `schema` | no | | Session catalog and schema |
| `queryTimeout` | no | `30s` | Go duration; the query is cancelled on the server when it expires |

`useCachedMetrics: true` is recommended: the HPA then reads KEDA's cached value instead of
triggering more queries between polls.

### Process configuration

| Env | Required | Meaning |
|---|---|---|
| `TRINO_USERNAME` | yes | Trino user for every query |
| `TRINO_PASSWORD` | no | Sent only over HTTPS |
| `TRINO_ACCESS_TOKEN`, `TRINO_ACCESS_TOKEN_FILE` | no | Bearer token; the file is read again for every query. Not both |
| `TRINO_OAUTH2_CLIENT_ID`, `_CLIENT_SECRET`, `_TOKEN_ENDPOINT` | no | OAuth2 client credentials; all three together, the endpoint an `https://` URL |
| `TRINO_OAUTH2_SCOPE` | no | Scope requested from the token endpoint |
| `TRINO_KERBEROS_KEYTAB_FILE`, `_PRINCIPAL`, `_REALM`, `_CONFIG_FILE` | no | Kerberos; all four together |
| `TRINO_KERBEROS_SERVICE_NAME` | no | Default `trino` |
| `TRINO_CLIENT_CERT_FILE`, `TRINO_CLIENT_KEY_FILE` | no | Client certificate, both or neither; loaded on each TLS handshake |
| `TRINO_CA_FILE` | no | PEM CA certificates added to the system roots; read at startup |
| `TRINO_EXTRA_HEADERS` | no | Lines of `Name: value` added to every request to Trino |
| `TRINO_ALLOWED_HOSTS` | yes | Comma-separated hostnames; any other `serverAddress` host is rejected |
| `LISTEN_ADDRESS` | no | Default `:9090` |

At most one of password, access token, OAuth2 and Kerberos; more is a startup error that names the
variables. The certificate, CA and header variables combine with any of them. An unset variable and an
empty one are the same. A header named `Host` or `Authorization`, or starting with `X-Trino-`, is a
startup error that names the header and never echoes a value.

### Behaviour

- The metric is named `trino`. `GetMetricSpec` returns `targetQueryValue`; `GetMetrics` returns the
  query result; `IsActive` is `value > activationTargetQueryValue`.
- A result is cached for 2 seconds per (server, catalog, schema, query), counted from when the query
  finished, so the `GetMetrics` + `IsActive` pair of one poll costs one Trino query. Errors are not
  cached.
- NULL, no rows, more than one column, NaN or infinity, a timeout or any Trino error is returned as
  a gRPC error.
- Bad or missing metadata and a host outside the allowlist are `InvalidArgument`; query failures are
  `Unavailable`.
- Every HTTP request the scaler makes, including the follow-ups Trino's protocol asks for, is refused
  unless its host is allowlisted. The one exception is the OAuth2 token request: the Go client sends it
  through the scaler's HTTP client, so the transport lets a POST to exactly the configured token endpoint
  through, and nothing else on that host.
- Whenever a password, token, OAuth2, Kerberos, client certificate or extra header is configured, a
  trigger with an `http://` `serverAddress` is `InvalidArgument` and names HTTPS, and the HTTP
  transport refuses every request whose scheme is not `https`, because the Go client follows URIs the
  server supplies.
- The scaler keeps one `sql.DB` per (server, catalog, schema) for its lifetime, so the client's OAuth2
  token and Kerberos login are reused. A token from a file that changes replaces the pool; the pool
  is closed when the server stops.
- A token file that is empty, larger than 1 MiB or unreadable fails the query with `Unavailable` and names the file.
- OAuth2: the first request of a query is rejected with 401 and a Bearer challenge, the client posts the
  client credentials to the token endpoint and repeats the request with the token. Kerberos and the
  token are handled by the Go client; the scaler only passes the settings.
- Every query carries the source `keda-trino-scaler`, so it can be recognised in Trino.
- The gRPC port is plaintext and also serves the standard gRPC health service. `StreamIsActive` is
  not implemented.

### Trino-side setup (documented, exercised by the integration test)

- A `jmx` catalog (`connector.name=jmx`) when coordinator metrics are the signal.
- A dedicated user, here `keda`, with file-based access control that allows `SELECT` only on the
  exact tables the trigger queries name. The JMX catalog also exposes JVM arguments and system
  properties (`java.lang:type=Runtime`), so the table rule names MBean tables exactly and ends with a
  deny-all rule for the user.
- A root resource group for that user, so polls are admitted when user groups are full.
- Running and queued counts read from a user-facing resource group with `jmxExport: true`
  (`trino.execution.resourcegroups:name=<group>,type=internalresourcegroup`), not from
  `QueryManager`: polls are queries too, KEDA runs them concurrently, and they would count each
  other. A group that does not contain the scaler's user excludes them by construction.

### Packaging

- Image `ghcr.io/sdaberdaku/keda-trino-scaler`, static binary on a distroless base, amd64 and arm64.
- Chart `oci://ghcr.io/sdaberdaku/charts/keda-trino-scaler`: Deployment, Service, ServiceAccount and an
  optional NetworkPolicy that admits the gRPC port only from KEDA's namespace. Values: image,
  `trino.existingSecret` (keys `username`, optional `password`), `trino.allowedHosts`,
  `networkPolicy.enabled`, `networkPolicy.kedaNamespace`, `replicaCount`, resources and scheduling.
  The authentication methods are values too: `trino.serviceAccountToken` (a projected ServiceAccount
  token as the access token), `trino.oauth2`, `trino.tls` (CA and client certificate Secrets) and
  `trino.kerberos` (keytab Secret, krb5.conf ConfigMap); the Secret may also hold `accessToken`,
  `oauth2ClientSecret` and `extraHeaders`. Mounts are read-only.
  Restricted pod security settings by default. With more than one replica the chart adds a
  PodDisruptionBudget (one pod may be unavailable). `topologySpreadConstraints` defaults to spreading
  across nodes (required) and zones (preferred), is rendered with `tpl`, and `[]` disables it.

## Testing

- Unit tests against a fake `/v1/statement` endpoint: metadata parsing, allowlist, HTTPS with basic
  auth, caching, every error case above.
- Authentication unit tests check what the scaler sends, not how Trino authenticates:
  - Bearer token from the variable and from a file (a changed file is picked up after the cache TTL; an
    empty file is `Unavailable` and no request is sent).
  - A TLS fake that verifies client certificates accepts the scaler's certificate and rejects a scaler
    without one; a fake signed by a test CA is rejected with the default roots and accepted with
    `TRINO_CA_FILE`.
  - Extra headers arrive on the statement and the follow-up request; forbidden names and malformed lines
    are startup errors that never echo a value.
  - OAuth2: a fake coordinator rejects the first request with a Bearer challenge, a fake token endpoint
    receives the client ID and secret, the retried request carries the issued token, the secret never
    reaches the coordinator, the token endpoint host is reachable although it is not allowlisted, and a
    `nextUri` to any other host is refused.
  - Kerberos: the settings reach the Go client's configuration (no KDC is involved).
  - Startup validation: every "together" group with one variable missing, every pair of methods, both
    token forms, an `http://` token endpoint; no error contains a secret.
  - An `http://` `serverAddress` is rejected for every secret-bearing method and still works without one.
  - No password, token, client secret or header value reaches the log.
- Integration test on kind with real KEDA and a real Trino cluster (coordinator and workers):
  1. The `keda` user can run the trigger queries and is denied `java.lang:type=runtime`, a wildcard
     table name and other catalogs.
  2. The five worker-scaling signal queries and their folded form each return one number as `keda`.
  3. Only KEDA's namespace reaches the scaler: a probe pod in another namespace cannot open a TCP
     connection to it, while the same probe reaches the Trino coordinator.
  4. A second workload scales 0 -> 2 -> 0 on a row count (activation path).
  5. Trino workers scale 1 -> 3 under query load and back to 1 when it ends, driven by the resource
     group's running-query count.
  6. A trigger naming a host outside the allowlist is rejected.

## Left to the builder

Internal structure of the Go code, chart template details, how the integration test generates load
and waits, CI layout.
