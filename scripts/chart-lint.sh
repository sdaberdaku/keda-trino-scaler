#!/bin/sh
# Gate for the Helm chart: lint, required-value failures, and rendered content.
set -eu
CHART=charts/keda-trino-scaler
REQ="--set trino.existingSecret=trino-creds --set trino.allowedHosts={trino.example.com,trino2.example.com}"

fail() { echo "chart-lint FAILED: $*" >&2; exit 1; }

helm lint $CHART $REQ

# Each required value missing must fail the render and be named in the error.
out=$(helm template t $CHART --set 'trino.allowedHosts={trino.example.com}' 2>&1) \
	&& fail "render without trino.existingSecret succeeded"
echo "$out" | grep -q 'trino.existingSecret' || fail "error does not name trino.existingSecret: $out"
out=$(helm template t $CHART --set trino.existingSecret=trino-creds 2>&1) \
	&& fail "render without trino.allowedHosts succeeded"
echo "$out" | grep -q 'trino.allowedHosts' || fail "error does not name trino.allowedHosts: $out"

rendered=$(helm template t $CHART $REQ)
for want in TRINO_USERNAME TRINO_PASSWORD TRINO_ALLOWED_HOSTS 'optional: true' \
	'readOnlyRootFilesystem: true' 'trino.example.com,trino2.example.com'; do
	echo "$rendered" | grep -q -- "$want" || fail "render lacks: $want"
done
echo "$rendered" | grep -q 'kind: NetworkPolicy' && fail "NetworkPolicy rendered with the default values"
np=$(helm template t $CHART $REQ --set networkPolicy.enabled=true --set networkPolicy.kedaNamespace=keda-system)
echo "$np" | grep -q 'kind: NetworkPolicy' || fail "no NetworkPolicy with networkPolicy.enabled=true"
for want in 'kubernetes.io/metadata.name: "keda-system"' 'port: 9090'; do
	echo "$np" | grep -q -- "$want" || fail "NetworkPolicy lacks: $want"
done
echo "chart-lint OK"
