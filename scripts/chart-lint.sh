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
# Authentication blocks: the default render has none of them, each renders its env, volume and mount, and
# the incomplete combinations fail and name the missing value.
for key in accessToken oauth2ClientSecret extraHeaders; do
	echo "$rendered" | grep -q "key: $key" || fail "default render does not map the Secret key $key"
done
for name in TRINO_ACCESS_TOKEN_FILE TRINO_OAUTH2_CLIENT_ID TRINO_OAUTH2_TOKEN_ENDPOINT TRINO_OAUTH2_SCOPE TRINO_CA_FILE \
	TRINO_CLIENT_CERT_FILE TRINO_CLIENT_KEY_FILE TRINO_KERBEROS_PRINCIPAL TRINO_KERBEROS_REALM TRINO_KERBEROS_KEYTAB_FILE \
	TRINO_KERBEROS_CONFIG_FILE TRINO_KERBEROS_SERVICE_NAME; do
	echo "$rendered" | grep -q "name: $name\$" && fail "default render sets $name"
done
echo "$rendered" | grep -q 'volumes:\|volumeMounts:' && fail "default render has volumes or mounts"
pod() { # RENDERED: print the scaler container and the pod volumes as JSON
	python3 -c 'import sys, json, yaml
dep = [d for d in yaml.safe_load_all(sys.argv[1]) if d and d["kind"] == "Deployment"][0]
spec = dep["spec"]["template"]["spec"]
c = spec["containers"][0]
print(json.dumps({"env": {e["name"]: e.get("value") for e in c["env"]}, "mounts": c.get("volumeMounts", []), "vols": spec.get("volumes", []),
	"sec": c["securityContext"], "automount": spec["automountServiceAccountToken"]}))' "$1"
}
podcheck() { # JSON CONDITION on env, mounts, vols, sec and automount
	python3 -c 'import sys, json
d = json.loads(sys.argv[1]); env, mounts, vols, sec, automount = d["env"], d["mounts"], d["vols"], d["sec"], d["automount"]
assert ('"$2"')' "$1"
}
restricted='sec["readOnlyRootFilesystem"] is True and sec["capabilities"] == {"drop": ["ALL"]} and sec["allowPrivilegeEscalation"] is False and all(m["readOnly"] for m in mounts) and automount is False'
sat=$(helm template t $CHART $REQ --set trino.serviceAccountToken.enabled=true --set trino.serviceAccountToken.audience=trino-api --set trino.serviceAccountToken.expirationSeconds=600)
podcheck "$(pod "$sat")" 'env["TRINO_ACCESS_TOKEN_FILE"] == "/var/run/secrets/trino/token" and [m["mountPath"] for m in mounts] == ["/var/run/secrets/trino"]
	and vols[0]["projected"]["sources"][0]["serviceAccountToken"] == {"audience": "trino-api", "expirationSeconds": 600, "path": "token"} and '"$restricted" \
	|| fail "serviceAccountToken.enabled does not render the projected token"
tlsr=$(helm template t $CHART $REQ --set trino.tls.caSecret=trino-ca --set trino.tls.clientCertSecret=trino-client)
podcheck "$(pod "$tlsr")" 'env["TRINO_CA_FILE"] == "/etc/keda-trino-scaler/ca/ca.crt" and env["TRINO_CLIENT_CERT_FILE"] == "/etc/keda-trino-scaler/client/tls.crt"
	and env["TRINO_CLIENT_KEY_FILE"] == "/etc/keda-trino-scaler/client/tls.key" and sorted(m["mountPath"] for m in mounts) == ["/etc/keda-trino-scaler/ca", "/etc/keda-trino-scaler/client"]
	and sorted(v["secret"]["secretName"] for v in vols) == ["trino-ca", "trino-client"] and '"$restricted" \
	|| fail "trino.tls does not render the CA and client certificate"
oa=$(helm template t $CHART $REQ --set trino.oauth2.clientId=keda --set trino.oauth2.tokenEndpoint=https://idp.example.com/token --set trino.oauth2.scope=trino)
podcheck "$(pod "$oa")" 'env["TRINO_OAUTH2_CLIENT_ID"] == "keda" and env["TRINO_OAUTH2_TOKEN_ENDPOINT"] == "https://idp.example.com/token" and env["TRINO_OAUTH2_SCOPE"] == "trino"' \
	|| fail "trino.oauth2 does not render its env"
out=$(helm template t $CHART $REQ --set trino.oauth2.clientId=keda 2>&1) && fail "oauth2.clientId without tokenEndpoint rendered"
echo "$out" | grep -q 'trino.oauth2.tokenEndpoint' || fail "error does not name trino.oauth2.tokenEndpoint: $out"
KRB="--set trino.kerberos.principal=keda@EXAMPLE.COM --set trino.kerberos.realm=EXAMPLE.COM --set trino.kerberos.keytabSecret=trino-keytab --set trino.kerberos.configMap=trino-krb5"
kr=$(helm template t $CHART $REQ $KRB --set trino.kerberos.serviceName=trino-svc)
podcheck "$(pod "$kr")" 'env["TRINO_KERBEROS_PRINCIPAL"] == "keda@EXAMPLE.COM" and env["TRINO_KERBEROS_REALM"] == "EXAMPLE.COM" and env["TRINO_KERBEROS_SERVICE_NAME"] == "trino-svc"
	and env["TRINO_KERBEROS_KEYTAB_FILE"] == "/etc/keda-trino-scaler/kerberos/keytab" and env["TRINO_KERBEROS_CONFIG_FILE"] == "/etc/keda-trino-scaler/krb5/krb5.conf"
	and sorted(m["mountPath"] for m in mounts) == ["/etc/keda-trino-scaler/kerberos", "/etc/keda-trino-scaler/krb5"]
	and sorted(("secret" in v, "configMap" in v) for v in vols) == [(False, True), (True, False)] and '"$restricted" \
	|| fail "trino.kerberos does not render its env, keytab and krb5.conf"
for missing in realm keytabSecret configMap; do
	args=$(echo "$KRB" | sed "s/--set trino.kerberos.$missing=[^ ]*//")
	# shellcheck disable=SC2086
	out=$(helm template t $CHART $REQ $args 2>&1) && fail "kerberos.principal without $missing rendered"
	echo "$out" | grep -q "trino.kerberos.$missing" || fail "error does not name trino.kerberos.$missing: $out"
done
# Any field of a block puts it in use, and then its required fields must all be set.
chartfails() { # NAME... then helm flags: the render must fail and name NAME
	name=$1; shift
	# shellcheck disable=SC2086
	out=$(helm template t $CHART $REQ "$@" 2>&1) && fail "render succeeded where $name should fail: $*"
	echo "$out" | grep -q -- "$name" || fail "error does not name $name: $out"
}
chartfails trino.oauth2.clientId --set trino.oauth2.scope=trino
chartfails trino.oauth2.clientId --set trino.oauth2.tokenEndpoint=https://idp.example.com/token
chartfails trino.kerberos.principal --set trino.kerberos.serviceName=trino
chartfails trino.kerberos.principal --set trino.kerberos.keytabSecret=trino-keytab
chartfails trino.kerberos.principal --set trino.kerberos.configMap=trino-krb5
chartfails trino.kerberos.keytabSecret --set trino.kerberos.realm=EXAMPLE.COM --set trino.kerberos.principal=keda
OA="--set trino.oauth2.clientId=keda --set trino.oauth2.tokenEndpoint=https://idp.example.com/token"
# shellcheck disable=SC2086
{
	chartfails trino.oauth2 --set trino.serviceAccountToken.enabled=true $OA
	chartfails trino.kerberos --set trino.serviceAccountToken.enabled=true $KRB
	chartfails trino.kerberos $OA $KRB
}
chartfails trino.serviceAccountToken.expirationSeconds --set trino.serviceAccountToken.enabled=true --set trino.serviceAccountToken.expirationSeconds=599
helm template t $CHART $REQ --set trino.serviceAccountToken.enabled=true --set trino.serviceAccountToken.expirationSeconds=600 >/dev/null \
	|| fail "expirationSeconds=600 was refused"
out=$(helm template t $CHART --set 'trino.allowedHosts={trino.example.com}' 2>&1) || true
for key in accessToken oauth2ClientSecret extraHeaders; do
	echo "$out" | grep -q "$key" || fail "the existingSecret error does not list $key"
done
echo "$tlsr" | grep -q 'secretName: "trino-ca"' || fail "Secret names are not quoted"
echo "$kr" | grep -q 'name: "trino-krb5"' || fail "the ConfigMap name is not quoted"
echo "chart-lint OK"
