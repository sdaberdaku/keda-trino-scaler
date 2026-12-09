#!/bin/sh
# Gate for the Helm chart: lint, required-value failures, and rendered content.
set -eu
CHART=charts/keda-trino-scaler
REQ="--set trino.existingSecret=trino-creds --set trino.allowedHosts={trino.example.com,trino2.example.com}"

fail() { echo "chart-lint FAILED: $*" >&2; exit 1; }

python3 -c 'import yaml' 2>/dev/null || fail "python3 with PyYAML is required"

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
echo "$rendered" | grep -q 'replicas: 1$' || fail "default render lacks replicas: 1"
echo "$rendered" | grep -q 'kind: PodDisruptionBudget' && fail "PodDisruptionBudget rendered with one replica"
# Spread constraints: the default, another release name, off, and a user list. The checks need real YAML parsing.
spread() { # RENDERED: print the Deployment's constraints and selector as JSON
	python3 -c 'import sys, json, yaml
dep = [d for d in yaml.safe_load_all(sys.argv[1]) if d and d["kind"] == "Deployment"][0]
print(json.dumps({"tsc": dep["spec"]["template"]["spec"].get("topologySpreadConstraints"), "sel": dep["spec"]["selector"]["matchLabels"]}))' "$1"
}
check() { # JSON CONDITION on tsc (the constraints) and sel (the Deployment selector)
	python3 -c 'import sys, json
d = json.loads(sys.argv[1]); tsc, sel = d["tsc"], d["sel"]
assert '"$2" "$1"
}
echo "$rendered" | grep -q '{{' && fail "the default render contains an unresolved {{"
check "$(spread "$rendered")" '{c["topologyKey"]: c["whenUnsatisfiable"] for c in tsc} == {"kubernetes.io/hostname": "DoNotSchedule", "topology.kubernetes.io/zone": "ScheduleAnyway"} and all(c["labelSelector"]["matchLabels"] == sel for c in tsc)' \
	|| fail "default topologySpreadConstraints are wrong"
foo=$(helm template foo $CHART $REQ)
check "$(spread "$foo")" 'all(c["labelSelector"]["matchLabels"] == sel and sel["app.kubernetes.io/instance"] == "foo" for c in tsc) and len(tsc) == 2' \
	|| fail "topologySpreadConstraints do not follow the release name"
off=$(helm template t $CHART $REQ --set-json 'topologySpreadConstraints=[]')
check "$(spread "$off")" 'tsc is None' || fail "topologySpreadConstraints=[] still renders constraints"
tmp=$(mktemp -d)
cat > "$tmp/values.yaml" <<'YAML'
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: example.com/rack
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        own: '{{ .Release.Name }}'
YAML
own=$(helm template rel $CHART $REQ -f "$tmp/values.yaml")
rm -rf "$tmp"
check "$(spread "$own")" '[(c["topologyKey"], c["labelSelector"]["matchLabels"]) for c in tsc] == [("example.com/rack", {"own": "rel"})]' \
	|| fail "user topologySpreadConstraints not rendered with tpl"
echo "$own" | grep -q 'kubernetes.io/hostname' && fail "default spread rendered next to the user's"
two=$(helm template t $CHART $REQ --set replicaCount=2)
echo "$two" | grep -q 'replicas: 2$' || fail "replicaCount=2 does not render replicas: 2"
echo "$two" | grep -q 'kind: PodDisruptionBudget' || fail "no PodDisruptionBudget with replicaCount=2"
echo "$two" | grep -q 'maxUnavailable: 1' || fail "PodDisruptionBudget lacks maxUnavailable: 1"
echo "chart-lint OK"
