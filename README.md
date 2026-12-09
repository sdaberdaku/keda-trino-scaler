# keda-trino-scaler

A KEDA external scaler that runs a SQL query against a Trino coordinator and returns the single number in the result.

KEDA has built-in scalers for several SQL databases but none for Trino. With Trino's JMX connector the coordinator's own metrics are a table, so this scaler can drive Trino's autoscaling from the coordinator directly, without an exporter, a scrape and a time-series store in between. It also scales any other workload on any Trino query, for example the number of rows waiting in a table.

Requirements:

- KEDA 2.20 or later.
- A Trino coordinator that the scaler can reach.
- A Trino user. The scaler authenticates with username and password over HTTPS, or with the username alone over plain HTTP inside a trusted network.

The integration test pins the Trino, KEDA and Kubernetes versions it runs against in `e2e/run.sh`, and Renovate keeps them current.

## Install

The chart is published as an OCI artifact. The scaler holds the Trino credentials itself, because KEDA does not forward `TriggerAuthentication` to external scalers: only the trigger `metadata` reaches the scaler. One scaler deployment serves one set of credentials, so run one deployment per Trino cluster or per credential set.

Create a Secret with the key `username` and, optionally, `password`:

```sh
kubectl -n trino create secret generic keda-trino-scaler-trino \
  --from-literal=username=keda \
  --from-literal=password='<password>'
```

Install the chart and list the Trino hostnames the scaler may query:

```sh
helm install keda-trino-scaler oci://ghcr.io/sdaberdaku/charts/keda-trino-scaler \
  --namespace trino \
  --set trino.existingSecret=keda-trino-scaler-trino \
  --set 'trino.allowedHosts={trino.example.com}'
```

The scaler is stateless apart from its 2-second result cache, which is per pod, so it can run with more than one replica for failover. KEDA keeps one connection per trigger, so more replicas do not spread load. With more than one replica the chart also creates a PodDisruptionBudget that allows one pod to be unavailable, and the pods are spread across nodes (required when more than one node is available) and across zones (preferred).

The allowlist exists so that someone who can create a ScaledObject cannot point the scaler at a host of their choice and collect the password. A trigger whose `serverAddress` host is not listed is rejected, and the scaler logs the rejection with the name and namespace of the ScaledObject.

A trigger reaches the scaler at `scalerAddress`. With the release name above, the Service is `keda-trino-scaler` and the address is `keda-trino-scaler.trino.svc.cluster.local:9090`. If the release name does not contain `keda-trino-scaler`, the Service is named `<release>-keda-trino-scaler`.

Chart values:

| Value | Default | Meaning |
|---|---|---|
| `trino.existingSecret` | none, required | Name of the Secret with `username` and optional `password` |
| `trino.allowedHosts` | none, required | Hostnames the scaler may query |
| `image.repository`, `image.tag`, `image.pullPolicy` | `ghcr.io/sdaberdaku/keda-trino-scaler`, chart `appVersion`, `IfNotPresent` | Container image |
| `imagePullSecrets` | `[]` | Pull secrets |
| `replicaCount` | `1` | Number of scaler pods |
| `service.port` | `9090` | gRPC port of the Service and of the container |
| `networkPolicy.enabled` | `false` | Create a NetworkPolicy that admits ingress to the scaler only from KEDA's namespace |
| `networkPolicy.kedaNamespace` | `keda` | Namespace KEDA runs in, used by the NetworkPolicy |
| `topologySpreadConstraints` | across nodes (required) and zones (preferred) | Rendered with `tpl`. Set to `[]` to disable |
| `resources`, `nodeSelector`, `tolerations`, `affinity` | empty | Scheduling and sizing |
| `podAnnotations`, `podLabels`, `nameOverride`, `fullnameOverride` | empty | Metadata |

The container reads these environment variables, which the chart sets from the values above:

| Env | Required | Meaning |
|---|---|---|
| `TRINO_USERNAME` | yes | Trino user for every query |
| `TRINO_PASSWORD` | no | Sent only over HTTPS. With a password set, an `http://` `serverAddress` is rejected |
| `TRINO_ALLOWED_HOSTS` | yes | Comma-separated hostnames. Any other `serverAddress` host is rejected |
| `LISTEN_ADDRESS` | no | Default `:9090` |

## A first ScaledObject

This ScaledObject scales a Deployment on the number of rows in a table: one replica per row, up to 2, and zero when the table is empty. Scaling to zero works here because the workload is not Trino itself.

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: worker
  namespace: workload
spec:
  scaleTargetRef:
    name: worker
  pollingInterval: 5
  cooldownPeriod: 10
  minReplicaCount: 0
  maxReplicaCount: 2
  triggers:
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        query: SELECT count(*) FROM memory.default.jobs
        targetQueryValue: "1"
```

Plain HTTP without a password also works inside a trusted network, for example `serverAddress: http://trino.trino.svc.cluster.local:8080` with that host in `trino.allowedHosts` and no `password` key in the Secret. The integration test does this.

## Trigger reference

All keys go under the trigger's `metadata`. Unknown keys are ignored.

| Key | Required | Default | Meaning |
|---|---|---|---|
| `scalerAddress` | yes | | `host:port` of the scaler's gRPC port, read by KEDA |
| `serverAddress` | yes | | `http(s)://host[:port]` of the coordinator, with no path, query or user info |
| `query` | yes | | SQL that returns one row with one numeric column |
| `targetQueryValue` | yes | | Target for the HPA, a number greater than 0 |
| `activationTargetQueryValue` | no | `0` | The trigger is active when the value is above this |
| `catalog`, `schema` | no | | Session catalog and schema |
| `queryTimeout` | no | `30s` | Go duration. The query is cancelled on the server when it expires |

The scaler exposes one metric, named `trino`.

Result rules:

- One row and one numeric column (bigint, double, decimal and the like). With several rows the first is used.
- NULL, no rows, more than one column, a non-numeric type, NaN or infinity, a timeout and a Trino error are errors. The scaler never reports 0 for them. KEDA's `fallback` decides what happens.
- A negative result reaches the HPA as 0, because KEDA only uses values above 0. Write queries that return 0 or more.
- A result is reused for 2 seconds, so the two calls KEDA makes per poll cost one Trino query. Errors are not cached.

Set `useCachedMetrics: true`. The HPA then reads KEDA's cached value and does not cause more queries between polls.

## Security model

The scaler runs the SQL that a trigger names, as its own Trino user. Whoever can create a ScaledObject that points at the scaler, in any namespace, can run any query that user may run and read the result as a number through the HPA. The Trino access rules for that user are the data boundary, so grant it only what the triggers need.

The gRPC port has no authentication. Any pod that can reach it can do the same without a ScaledObject. KEDA's operator is the only component that calls the scaler, so restrict the port to KEDA's namespace with the chart's network policy:

```yaml
networkPolicy:
  enabled: true
  kedaNamespace: keda
```

The policy only has an effect if the cluster's network plugin enforces NetworkPolicy.

The host allowlist protects the password. Every request the scaler makes, including the follow-up requests that Trino's protocol asks for, goes only to the listed hostnames, and a password is sent only over HTTPS. The allowlist matches hostnames, not ports.

The trigger's author chooses `queryTimeout`. To bound query time and cost on the Trino side, set limits for the scaler's user there, for example `query_max_execution_time` through Trino's session property manager, and keep the scaler's user in its own small resource group.

## Scaling Trino workers from its own metrics

### Trino-side setup

The integration test (`make e2e`) runs this setup. It also has a `memory` catalog, with one more catalog rule and one more table rule for the row-count example (see "Any workload on any query"). It is shown here as plain Trino files.

A `jmx` catalog, `etc/catalog/jmx.properties`:

```properties
connector.name=jmx
```

A dedicated user, here `keda`, and file-based access control. `etc/access-control.properties`:

```properties
access-control.name=file
security.config-file=etc/rules.json
```

`etc/rules.json`:

```json
{
  "catalogs": [
    {"user": "admin", "allow": "all"},
    {"user": "keda", "catalog": "jmx", "allow": "read-only"},
    {"user": "keda", "allow": "none"}
  ],
  "tables": [
    {"user": "admin", "privileges": ["SELECT", "INSERT", "DELETE", "UPDATE", "OWNERSHIP"]},
    {"user": "keda", "catalog": "jmx", "schema": "current",
     "table": "(trino\\.execution\\.resourcegroups:name=global,type=internalresourcegroup|trino\\.memory:name=general,type=clustermemorypool|trino\\.execution:name=clustersizemonitor|trino\\.node:name=coordinatornodemanager)",
     "privileges": ["SELECT"]},
    {"user": "keda", "privileges": []}
  ]
}
```

Rules are first-match, and each regex must match the whole value. The `keda` table rule names the four MBean tables exactly. The JMX catalog also exposes JVM arguments and system properties, for example `java.lang:type=Runtime`, and a wildcard table name would reach them. The last rule gives `keda` no privileges on anything else. The `admin` rules stand in for your other users: when you add a rule section to an existing rules file, add a catch-all for everyone else, or they lose access.

Two root resource groups. `etc/resource-groups.properties`:

```properties
resource-groups.configuration-manager=file
resource-groups.config-file=etc/resource-groups.json
```

`etc/resource-groups.json`:

```json
{
  "rootGroups": [
    {"name": "global", "softMemoryLimit": "100%", "hardConcurrencyLimit": 100, "maxQueued": 100, "jmxExport": true},
    {"name": "keda", "softMemoryLimit": "100%", "hardConcurrencyLimit": 10, "maxQueued": 10}
  ],
  "selectors": [
    {"user": "keda", "group": "keda"},
    {"group": "global"}
  ]
}
```

Selectors are first-match too, so the `keda` selector comes first. `global` is the group that user queries land in, and `jmxExport` publishes its counters to JMX. The `keda` group is separate, so the scaler's polls are admitted when `global` is full and are not counted in `global`'s running queries.

### The signals

Five queries cover the usual reasons to add workers. The numbers in them (one worker per 10 queries, a pressure threshold of 0.8) are illustrative. Pick your own. With the Trino Helm chart, the triggers go under `server.keda.triggers`, which is how the integration test wires them (see `e2e/trino-values.yaml`).

| Signal | Query result |
|---|---|
| Memory pressure | Share of the cluster memory pool that is reserved, 0 to 1 |
| Required workers | The highest worker count a waiting query asked for, 0 when none wait |
| Blocked nodes | Current workers plus one per worker whose memory pool is full, 0 when none is |
| Running queries | One worker per 10 queries admitted in `global` |
| Queued queries | One worker per 10 queries queued in `global` |

Memory pressure is a ratio, so its trigger uses `metricType: Value` with a target of `"0.8"`: the HPA scales the current replica count by the ratio of the value to the target. The other four are worker counts, so they use `AverageValue` with a target of `"1"`: one replica per unit.

### As separate triggers

One trigger per signal. The HPA computes a replica count for each and takes the highest.

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: trino-worker
  namespace: trino
spec:
  scaleTargetRef:
    name: trino-worker
  pollingInterval: 10
  minReplicaCount: 1
  maxReplicaCount: 20
  triggers:
    - type: external
      metricType: Value
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "0.8"
        query: |-
          SELECT coalesce(max(CAST(reserveddistributedbytes AS double) / nullif(totaldistributedbytes, 0)), 0)
          FROM jmx.current."trino.memory:name=general,type=clustermemorypool"
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "1"
        query: |-
          SELECT max(requiredworkers)
          FROM jmx.current."trino.execution:name=clustersizemonitor"
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "1"
        query: |-
          SELECT if(m.blocked > 0, n.workers + m.blocked, 0)
          FROM (SELECT max(blockednodes) AS blocked FROM jmx.current."trino.memory:name=general,type=clustermemorypool") m,
               (SELECT max(activeworkercount) AS workers FROM jmx.current."trino.node:name=coordinatornodemanager") n
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "1"
        query: |-
          SELECT ceil(max(runningqueries) / 10e0)
          FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "1"
        query: |-
          SELECT ceil(max(queuedqueries) / 10e0)
          FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"
```

Each trigger has its own target and metric type, and each shows up as its own metric in the HPA. The cost is five Trino queries per poll.

Scaling in stops workers. Configure Trino's graceful shutdown for the workers if running queries must finish first.

### As one query

This folds the five signals into one number with `greatest(...)`. It is not identical to the separate triggers: the memory pressure is converted into a worker count with Trino's active worker count (`activeworkercount`), where the separate trigger lets the HPA use its own current replica count.

```yaml
apiVersion: keda.sh/v1alpha1
kind: ScaledObject
metadata:
  name: trino-worker
  namespace: trino
spec:
  scaleTargetRef:
    name: trino-worker
  pollingInterval: 10
  minReplicaCount: 1
  maxReplicaCount: 20
  triggers:
    - type: external
      metricType: AverageValue
      useCachedMetrics: true
      metadata:
        scalerAddress: keda-trino-scaler.trino.svc.cluster.local:9090
        serverAddress: https://trino.example.com
        targetQueryValue: "1"
        query: |-
          SELECT greatest(
            ceil(n.workers * m.pressure / 0.8),
            coalesce(r.required, 0),
            if(m.blocked > 0, n.workers + m.blocked, 0),
            ceil(g.running / 10e0),
            ceil(g.queued / 10e0))
          FROM (SELECT coalesce(max(CAST(reserveddistributedbytes AS double) / nullif(totaldistributedbytes, 0)), 0) AS pressure,
                       max(blockednodes) AS blocked
                FROM jmx.current."trino.memory:name=general,type=clustermemorypool") m,
               (SELECT max(activeworkercount) AS workers
                FROM jmx.current."trino.node:name=coordinatornodemanager") n,
               (SELECT max(requiredworkers) AS required
                FROM jmx.current."trino.execution:name=clustersizemonitor") r,
               (SELECT max(runningqueries) AS running, max(queuedqueries) AS queued
                FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup") g
```

This costs one Trino query per poll and puts one number in the HPA. The two forms differ in these ways:

- The memory conversion uses Trino's active worker count, the separate trigger uses the HPA's current replica count. The two differ while workers are starting or stopping, and the HPA tolerance applies to a different quantity.
- The active worker count and the running and queued counts can be NULL, and a NULL in any argument of `greatest` makes the whole query return NULL, so the scaler returns an error. The memory-pressure and required-workers parts are wrapped in `coalesce`, and the blocked-nodes part treats NULL as 0. A missing MBean table is not NULL: Trino fails the query with a "table does not exist" error, and the scaler returns an error for that too.
- The HPA shows only the combined value, so you cannot see which signal drove a scale-up without running the parts by hand.

The folded query is executed by the integration test as `keda`, but its scaling behaviour is not tested.

## Any workload on any query

The scaler does not need Trino to be the thing it scales. Any ScaledObject can use any query that returns one number, as in the row-count example above. The Trino user then needs `SELECT` on the tables the query reads, and nothing else.

For the row-count example the integration test adds a `memory` catalog and two rules to the access rules above. The `keda` catalog rule allows both catalogs, and a table rule allows `memory.default.jobs`. Both go before the `keda` deny-all rule:

```json
{"user": "keda", "catalog": "(jmx|memory)", "allow": "read-only"}
```

```json
{"user": "keda", "catalog": "memory", "schema": "default", "table": "jobs", "privileges": ["SELECT"]}
```

The first replaces the `keda` `jmx` rule in `catalogs`. The second goes in `tables`.

## What to know

- Every poll is a real Trino query. It needs at least one worker, it takes a resource-group slot, it appears in the query list and in event listeners, and it carries the source `keda-trino-scaler` so you can filter it.
- A coordinator that runs no splits cannot answer any query with zero workers. Trino workers cannot be scaled from zero this way. Keep `minReplicaCount: 1`.
- KEDA polls all triggers of a ScaledObject at the same time, and each poll is itself a running query. For that reason the examples count running and queued queries from a user-facing resource group with `jmxExport: true` that the scaler's user is not part of, and not from the global `QueryManager` MBean, where the polls would count each other.
- When a query fails, the scaler returns an error and KEDA applies the ScaledObject's `fallback` if one is set.
- Trino creates a resource group, and exports its MBean, when the first query is assigned to it. After every coordinator start, the `global` group's table does not exist until a user query has run. Until then the running-queries and queued-queries triggers and the folded query fail with a "table does not exist" error, and KEDA sees a failing trigger. Choose `fallback.replicas` with that in mind (it applies after `failureThreshold` failed polls), or run any query as a normal user after the coordinator starts.

## Not supported

- Authentication other than username and password: no JWT, OAuth2, Kerberos or client certificates.
- A custom CA for the Trino server certificate.
- More than one set of credentials per scaler deployment.
- Push scaling (`external-push`).
- TLS on the scaler's gRPC port.

## Development

```sh
make test        # go vet and go test -race
make chart-lint  # helm lint, required values and rendered content
make e2e         # builds the image and runs the integration test
```

Renovate updates the Go modules, the base images, the GitHub Actions and the versions pinned for the integration test. Minor and patch updates merge on their own once CI passes. Major updates wait for review.

`make test` and `make build` use a local Go toolchain if there is one and a Go container otherwise. `make chart-lint` needs helm and python3 with PyYAML.

`make e2e` runs on Linux and needs Docker, kubectl, helm and curl. It downloads a Linux `kind` binary into `.bin/` and writes its own kubeconfig, `.bin/e2e-kubeconfig`, so it never touches your current kubeconfig. It creates a kind cluster, installs KEDA, the scaler and a Trino cluster, and checks that:

- `keda` can run the row-count query and the five signal queries plus the folded query, each returning a number. It is denied the JVM runtime MBean, a wildcard table name, the `QueryManager` MBean and another catalog.
- A pod in another namespace cannot open a TCP connection to the scaler, while the same probe reaches the Trino coordinator. The scaling checks below pass with the network policy on, which shows that KEDA still reaches the scaler.
- A second workload scales 0 to 2 and back to 0 on a row count.
- Trino workers scale from 1 to 3 under load and back to 1. This exercises the running-queries signal. The other signal queries and the folded query are only executed as `keda` and checked for a numeric result.
- A trigger naming a host outside the allowlist is rejected.

The cluster is deleted at the end. Set `KEEP_CLUSTER=1` to keep it for inspection, then use `KUBECONFIG=.bin/e2e-kubeconfig`.

## License

Apache-2.0. See [LICENSE](LICENSE).
