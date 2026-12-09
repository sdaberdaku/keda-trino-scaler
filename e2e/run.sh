#!/usr/bin/env bash
# Integration test: real KEDA, a real Trino cluster (coordinator + workers) and this scaler on kind.
# Needs docker, kubectl, helm and curl on PATH. Downloads kind into .bin/. KEEP_CLUSTER=1 keeps the cluster.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
E2E=$ROOT/e2e
BIN=$ROOT/.bin

# renovate: datasource=github-releases depName=kubernetes-sigs/kind
KIND_VERSION=v0.33.0
# renovate: datasource=docker depName=kindest/node
NODE_IMAGE=kindest/node:v1.37.0
# renovate: datasource=helm depName=keda registryUrl=https://kedacore.github.io/charts
KEDA_CHART_VERSION=2.21.1
# renovate: datasource=helm depName=trino registryUrl=https://trinodb.github.io/charts
TRINO_CHART_VERSION=1.45.0
# renovate: datasource=docker depName=trinodb/trino
TRINO_VERSION=484

CLUSTER=keda-trino-scaler-e2e
SCALER_IMAGE=${IMAGE:-keda-trino-scaler:dev}
TRINO_IMAGE=trinodb/trino:$TRINO_VERSION

# Safety: every kubectl and helm call below talks to this file and to nothing else.
export KUBECONFIG=$BIN/e2e-kubeconfig
# Nothing in the caller's environment may point helm at another cluster.
unset HELM_KUBECONTEXT HELM_KUBEAPISERVER HELM_KUBETOKEN HELM_KUBEASUSER HELM_KUBEASGROUPS \
  HELM_KUBECAFILE HELM_KUBEINSECURE_SKIP_TLS_VERIFY HELM_KUBETLS_SERVER_NAME HELM_NAMESPACE
KIND=$BIN/kind

T0=$SECONDS
log() { printf '%s [%4ss] %s\n' "$(date +%T)" $((SECONDS - T0)) "$*"; }
pass() { log "PASS $*"; PASSED+=("$*"); }
PASSED=()

diagnostics() {
  [ -f "$KUBECONFIG" ] || return 0
  set +e
  echo "=== diagnostics ==="
  kubectl get pods -A -o wide
  kubectl get scaledobjects -A -o wide
  kubectl describe scaledobjects -A
  kubectl get hpa -A
  echo "--- scaler log"; kubectl -n trino logs deploy/keda-trino-scaler --tail=100
  echo "--- keda operator log"; kubectl -n keda logs deploy/keda-operator --tail=100
  echo "--- trino coordinator log"; kubectl -n trino logs deploy/trino-coordinator --tail=40
  echo "--- trino worker log"; kubectl -n trino logs deploy/trino-worker --tail=40
}

cleanup() {
  rc=$?
  trap - EXIT
  if [ $rc -ne 0 ]; then diagnostics; fi
  if [ "${KEEP_CLUSTER:-}" = 1 ]; then
    log "KEEP_CLUSTER=1: cluster $CLUSTER kept, use KUBECONFIG=$KUBECONFIG"
  elif [ -x "$KIND" ]; then
    "$KIND" delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" || true
  fi
  if [ $rc -eq 0 ]; then
    echo
    echo "e2e summary: ${#PASSED[@]} checks passed in $((SECONDS - T0))s"
    printf '  %s\n' "${PASSED[@]}"
  else
    echo "e2e FAILED after $((SECONDS - T0))s"
  fi
  exit $rc
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# wait_for DESCRIPTION TIMEOUT_SECONDS 'SHELL CONDITION': poll until the condition succeeds.
wait_for() {
  local what=$1 timeout=$2 cond=$3 deadline
  deadline=$((SECONDS + timeout))
  until eval "$cond" >/dev/null 2>&1; do
    [ $SECONDS -lt $deadline ] || fail "timed out after ${timeout}s waiting for: $what"
    sleep 2
  done
  log "ok: $what"
}

# trino_sql USER SQL [trino CLI flags]: run SQL on the coordinator, print the output, return the CLI status.
trino_sql() {
  local user=$1 sql=$2
  shift 2
  kubectl -n trino exec deploy/trino-coordinator -- \
    trino --server http://localhost:8080 --user "$user" --output-format CSV_UNQUOTED "$@" --execute "$sql" 2>&1
}

# expect_denied SQL: as keda the statement must fail with Access Denied.
expect_denied() {
  local out rc=0
  out=$(trino_sql keda "$1") || rc=$?
  [ $rc -ne 0 ] || fail "keda was allowed: $1 -> $out"
  grep -q 'Access Denied' <<<"$out" || fail "keda was refused for another reason: $1 -> $out"
  log "denied as keda: $1 -> $(grep -m1 'Access Denied' <<<"$out")"
}

replicas() { kubectl -n "$1" get deploy "$2" -o jsonpath='{.spec.replicas}'; }
ready_replicas() { kubectl -n "$1" get deploy "$2" -o jsonpath='{.status.readyReplicas}' | grep . || echo 0; }
active_workers() {
  trino_sql admin "SELECT count(*) FROM system.runtime.nodes WHERE coordinator = false AND state = 'active'"
}
condition() { kubectl -n "$1" get scaledobject "$2" -o jsonpath="{.status.conditions[?(@.type=='$3')].status}"; }

# wait_trino_workers N TIMEOUT: wait for N workers in the deployment and N active workers in Trino.
# The deployment must never be at 0 replicas while waiting.
wait_trino_workers() {
  local want=$1 timeout=$2 deadline got nodes
  deadline=$((SECONDS + timeout))
  while :; do
    got=$(replicas trino trino-worker)
    [ "$got" != 0 ] || fail "trino-worker is at 0 replicas"
    if [ "$got" = "$want" ]; then
      nodes=$(active_workers || true)
      [ "$nodes" != "$want" ] || break
    fi
    [ $SECONDS -lt $deadline ] || fail "timed out after ${timeout}s waiting for $want trino workers (deployment: $got, active: ${nodes:-?})"
    sleep 2
  done
  log "ok: trino-worker at $want replicas and $want active workers in Trino"
}

# ---------------------------------------------------------------- setup

log "tools"
for t in docker kubectl helm curl; do command -v "$t" >/dev/null || fail "$t not found on PATH"; done
mkdir -p "$BIN"
if [ "$("$KIND" version 2>/dev/null | awk '{print $2}')" != "$KIND_VERSION" ]; then
  arch=$(uname -m); case $arch in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; esac
  url=https://github.com/kubernetes-sigs/kind/releases/download/$KIND_VERSION/kind-linux-$arch
  curl -fsSL -o "$KIND" "$url"
  [ "$(sha256sum "$KIND" | awk '{print $1}')" = "$(curl -fsSL "$url.sha256sum" | awk '{print $1}')" ] || fail "kind checksum mismatch"
  chmod +x "$KIND"
fi

log "images"
docker image inspect "$SCALER_IMAGE" >/dev/null 2>&1 || fail "$SCALER_IMAGE not found: run make image"
docker image inspect "$TRINO_IMAGE" >/dev/null 2>&1 || docker pull "$TRINO_IMAGE"

log "kind cluster $CLUSTER"
"$KIND" delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" >/dev/null 2>&1 || true
rm -f "$KUBECONFIG"
"$KIND" create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 120s
[ -f "$KUBECONFIG" ] || fail "no kubeconfig at $KUBECONFIG"
# Save one platform only: kind cannot import a multi-platform image whose other blobs are not local.
case $(uname -m) in x86_64) platform=linux/amd64 ;; *) platform=linux/arm64 ;; esac
for img in "$SCALER_IMAGE" "$TRINO_IMAGE"; do
  docker save --platform "$platform" "$img" -o "$BIN/image.tar" 2>/dev/null || docker save "$img" -o "$BIN/image.tar"
  "$KIND" load image-archive "$BIN/image.tar" --name "$CLUSTER"
done
rm -f "$BIN/image.tar"

log "KEDA $KEDA_CHART_VERSION"
helm upgrade --install keda keda --repo https://kedacore.github.io/charts --version "$KEDA_CHART_VERSION" \
  --namespace keda --create-namespace --wait --timeout 5m

log "scaler"
kubectl create namespace trino
kubectl -n trino create secret generic keda-trino-scaler-trino --from-literal=username=keda
helm upgrade --install keda-trino-scaler "$ROOT/charts/keda-trino-scaler" --namespace trino \
  -f "$E2E/scaler-values.yaml" --set image.repository="${SCALER_IMAGE%:*}" --set image.tag="${SCALER_IMAGE##*:}" \
  --wait --timeout 3m

log "Trino $TRINO_CHART_VERSION"
helm upgrade --install trino trino --repo https://trinodb.github.io/charts --version "$TRINO_CHART_VERSION" \
  --namespace trino -f "$E2E/trino-values.yaml" --set image.tag="$TRINO_VERSION" --wait --timeout 8m
# The coordinator runs no splits: until a worker has registered, every query waits and fails.
wait_for "one active Trino worker" 240 'test "$(active_workers || true)" = 1'
trino_sql admin "CREATE TABLE memory.default.jobs (id bigint)" >/dev/null

# ---------------------------------------------------------------- case 1: access rules

log "case 1: access rules"
out=$(trino_sql keda 'SELECT ceil(max(runningqueries) / 2e0) FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"') \
  || fail "keda cannot run the trigger query: $out"
grep -Eq '^[0-9]+(\.[0-9]+)?(E[0-9]+)?$' <<<"$out" || fail "trigger query did not return one number: $out"
log "keda ran the Trino trigger query: $out"
out=$(trino_sql keda 'SELECT count(*) FROM memory.default.jobs') || fail "keda cannot run the row count query: $out"
[ "$out" = 0 ] || fail "row count query returned '$out', want 0"
expect_denied 'SELECT * FROM jmx.current."java.lang:type=runtime"'
expect_denied 'SELECT * FROM jmx.current."trino.execution.resourcegroups:*"'
expect_denied 'SELECT * FROM jmx.current."trino.execution:name=querymanager"'
expect_denied 'SELECT 1 FROM tpch.tiny.nation'
pass "case 1: access rules"

# ---------------------------------------------------------------- case 1b: worker signals

log "case 1b: worker signals"
# expect_number NAME SQL: as keda the query returns exactly one numeric value.
expect_number() {
  local out
  out=$(trino_sql keda "$2") || fail "keda cannot run the $1 query: $out"
  grep -Eq '^-?[0-9]+(\.[0-9]+)?(E-?[0-9]+)?$' <<<"$out" || fail "the $1 query did not return one number: $out"
  log "signal $1 = $out"
}
expect_number "memory pressure" 'SELECT coalesce(max(CAST(reserveddistributedbytes AS double) / nullif(totaldistributedbytes, 0)), 0)
FROM jmx.current."trino.memory:name=general,type=clustermemorypool"'
expect_number "required workers" 'SELECT max(requiredworkers)
FROM jmx.current."trino.execution:name=clustersizemonitor"'
expect_number "blocked nodes" 'SELECT if(m.blocked > 0, n.workers + m.blocked, 0)
FROM (SELECT max(blockednodes) AS blocked FROM jmx.current."trino.memory:name=general,type=clustermemorypool") m,
     (SELECT max(activeworkercount) AS workers FROM jmx.current."trino.node:name=coordinatornodemanager") n'
expect_number "running queries" 'SELECT ceil(max(runningqueries) / 10e0)
FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"'
expect_number "queued queries" 'SELECT ceil(max(queuedqueries) / 10e0)
FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup"'
expect_number "all five folded into one query" 'SELECT greatest(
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
      FROM jmx.current."trino.execution.resourcegroups:name=global,type=internalresourcegroup") g'
pass "case 1b: the five worker-scaling signals and their folded form each return one number as keda"

# ---------------------------------------------------------------- case 1c: network policy

log "case 1c: network policy"
# The workload namespace is created here; case 2 applies workload.yaml over it.
kubectl create namespace workload --dry-run=client -o yaml | kubectl apply -f -
# probe HOST PORT: from a short-lived pod in the workload namespace, open a TCP connection within 5s.
probe() {
  kubectl -n workload run "probe-$RANDOM" --rm -i --quiet --restart=Never --image="$TRINO_IMAGE" \
    --command -- bash -c "timeout 5 bash -c 'exec 3<>/dev/tcp/$1/$2'"
}
# The same probe must reach a port with no policy, or a failure below would prove nothing.
probe trino.trino.svc.cluster.local 8080 || fail "the probe cannot reach the Trino coordinator, so it proves nothing"
log "ok: the probe reaches trino.trino.svc.cluster.local:8080"
rc=0
probe keda-trino-scaler.trino.svc.cluster.local 9090 || rc=$?
[ $rc -ne 0 ] || fail "a pod in the workload namespace reached the scaler: the network policy is not enforced"
log "ok: the probe to keda-trino-scaler.trino.svc.cluster.local:9090 failed (exit $rc)"
pass "case 1c: only KEDA's namespace reaches the scaler (a pod in the workload namespace is refused)"

# ---------------------------------------------------------------- case 2: row count, activation path

log "case 2: row count 0 -> 2 -> 0"
kubectl apply -f "$E2E/workload.yaml"
wait_for "ScaledObject workload/worker Ready" 90 'test "$(condition workload worker Ready)" = True'
wait_for "ScaledObject workload/worker inactive (the scaler returned 0)" 60 'test "$(condition workload worker Active)" = False'
for _ in $(seq 15); do
  [ "$(replicas workload worker)" = 0 ] || fail "workload scaled up on an empty table"
  sleep 2
done
log "ok: workload stayed at 0 replicas for 30s on an empty table"
trino_sql admin "INSERT INTO memory.default.jobs VALUES (1), (2), (3)" >/dev/null
wait_for "workload at 2 ready replicas (3 rows, max 2)" 120 'test "$(ready_replicas workload worker)" = 2'
trino_sql admin "TRUNCATE TABLE memory.default.jobs" >/dev/null
wait_for "workload back to 0 replicas" 120 'test "$(replicas workload worker)" = 0'
kubectl -n workload delete scaledobject worker --wait=true
pass "case 2: row count activates the workload 0 -> 2 -> 0"

# ---------------------------------------------------------------- case 3: Trino scales itself

log "case 3: Trino workers 1 -> 3 -> 1"
[ "$(replicas trino trino-worker)" = 1 ] || fail "expected 1 worker before the load"
kubectl -n trino delete job load --ignore-not-found
# Six queries that run until query_max_execution_time stops them. They end with an error by design,
# so each pod swallows the exit status and the Job completes once all six have ended.
kubectl apply -f - <<YAML
apiVersion: batch/v1
kind: Job
metadata:
  name: load
  namespace: trino
spec:
  parallelism: 6
  completions: 6
  backoffLimit: 0
  template:
    metadata:
      labels: {app: load}
    spec:
      restartPolicy: Never
      containers:
        - name: trino
          image: $TRINO_IMAGE
          command:
            - sh
            - -c
            - >-
              trino --server http://trino:8080 --user admin
              --session query_max_execution_time=4m --session task_concurrency=1
              --execute 'SELECT count(*) FROM tpch.sf10000.lineitem' || true
          resources:
            requests: {cpu: 20m, memory: 128Mi}
YAML
wait_trino_workers 3 240
load_done() { # the Job has completed: all six load pods have exited
  [ "$(kubectl -n trino get job load -o jsonpath="{.status.conditions[?(@.type=='Complete')].status}")" = True ]
}
deadline=$((SECONDS + 360))
until load_done; do
  [ "$(replicas trino trino-worker)" != 0 ] || fail "trino-worker is at 0 replicas"
  [ $SECONDS -lt $deadline ] || fail "timed out after 360s waiting for the load Job to complete"
  sleep 2
done
log "ok: the load queries ended"
wait_trino_workers 1 180
pass "case 3: trino-worker 1 -> 3 -> 1 under load, never 0"

# ---------------------------------------------------------------- case 4: disallowed host

log "case 4: disallowed host"
kubectl apply -f "$E2E/rejected.yaml"
wait_for "ScaledObject workload/rejected not Ready" 90 'test "$(condition workload rejected Ready)" = False'
wait_for "scaler log names not-allowed.example.com" 60 \
  'kubectl -n trino logs deploy/keda-trino-scaler | grep -q "trigger rejected.*not-allowed.example.com"'
log "scaler: $(kubectl -n trino logs deploy/keda-trino-scaler | grep -m1 'trigger rejected')"
pass "case 4: a host outside the allowlist is rejected"
