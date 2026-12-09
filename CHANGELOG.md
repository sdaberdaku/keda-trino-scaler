# Changelog

## 1.1.0

- Access token authentication: `TRINO_ACCESS_TOKEN`, or `TRINO_ACCESS_TOKEN_FILE`, which is read again for every query.
- Chart option to send a projected, rotating ServiceAccount token as the access token.
- OAuth2 client credentials authentication (`TRINO_OAUTH2_*`); the token endpoint is the one host reachable besides the allowed hosts.
- Kerberos authentication (`TRINO_KERBEROS_*`).
- Connections are reused across queries, so an OAuth2 token and a Kerberos login last until they expire or are rejected.
- Client certificate authentication (`TRINO_CLIENT_CERT_FILE`, `TRINO_CLIENT_KEY_FILE`), loaded again on every TLS handshake.
- Custom CA for the Trino server certificate (`TRINO_CA_FILE`), added to the system roots.
- Extra headers on every request to Trino (`TRINO_EXTRA_HEADERS`).
- A trigger with an `http://` `serverAddress` is rejected whenever a credential, a client certificate or an extra header is configured, and the HTTP client refuses every plain HTTP request in that case.
- Chart values `trino.serviceAccountToken`, `trino.oauth2`, `trino.tls` and `trino.kerberos`, and the Secret keys `accessToken`, `oauth2ClientSecret` and `extraHeaders`.

## 1.0.0

- KEDA external scaler that runs a SQL query against a Trino coordinator and returns the single number in the result.
- Trigger parameters `serverAddress`, `query`, `targetQueryValue`, `activationTargetQueryValue`, `catalog`, `schema` and `queryTimeout`.
- Host allowlist (`TRINO_ALLOWED_HOSTS`): every request the scaler makes, including the follow-up requests Trino asks for, goes only to listed hosts.
- Result cache of 2 seconds, so the two calls KEDA makes per poll cost one Trino query.
- Rejected triggers are logged with the name and namespace of the ScaledObject.
- Container image for linux/amd64 and linux/arm64.
- Helm chart with restricted pod security settings by default, a configurable replica count, a disruption budget and default spreading across nodes and zones.
- Optional NetworkPolicy in the chart that admits the gRPC port only from KEDA's namespace.
- Integration test on kind with real KEDA and a real Trino cluster.
