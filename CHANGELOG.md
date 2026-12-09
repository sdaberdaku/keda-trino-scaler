# Changelog

## 0.1.0

- KEDA external scaler that runs a SQL query against a Trino coordinator and returns the single number in the result.
- Trigger parameters `serverAddress`, `query`, `targetQueryValue`, `activationTargetQueryValue`, `catalog`, `schema` and `queryTimeout`.
- Host allowlist (`TRINO_ALLOWED_HOSTS`): every request the scaler makes, including the follow-up requests Trino asks for, goes only to listed hosts.
- Result cache of 2 seconds, so the two calls KEDA makes per poll cost one Trino query.
- Rejected triggers are logged with the name and namespace of the ScaledObject.
- Container image for linux/amd64 and linux/arm64.
- Helm chart with restricted pod security settings by default, a configurable replica count, a disruption budget and default spreading across nodes and zones.
- Optional NetworkPolicy in the chart that admits the gRPC port only from KEDA's namespace.
- Integration test on kind with real KEDA and a real Trino cluster.
