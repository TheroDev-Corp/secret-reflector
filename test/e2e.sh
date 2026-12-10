#!/usr/bin/env bash
# End-to-end check of the MSK pilot on a throwaway cluster (kind in CI, any test cluster locally).
# Needs: kubectl pointed at the cluster, image ghcr.io/therodev-corp/secret-reflector:v0.1.1 loaded into it.
# Checks:
#   - copies appear exactly in the allowlisted namespaces;
#   - an annotated but unlisted source (the Teleport CNPG CA) and an unannotated Secret are not processed;
#   - a foreign Opaque Secret with a source's name is left untouched;
#   - two replicas, one Lease holder, only the leader writes;
#   - after the leader is deleted the standby takes over and propagates a rotation.
set -euo pipefail
cd "$(dirname "$0")/.."
NODE_SELECTOR_FIX=${NODE_SELECTOR_FIX:-1} # test clusters have no worker label

fail() { echo "FAIL: $*" >&2; kubectl -n kube-system logs -l app.kubernetes.io/name=secret-reflector --tail=50 >&2 || true; exit 1; }
ok() { echo "ok: $*"; }
hash_of() { kubectl -n "$1" get secret "$2" -o jsonpath='{.data.tls\.crt}' | sha256sum | cut -c1-16; }
wait_for() { local i; for i in $(seq 1 "${2:-60}"); do eval "$1" && return 0; sleep 2; done; return 1; }

THERO_TARGETS="3xui argocd cattle-system cdn excalidraw identity monitoring netbird networking remnashop storage teleport therodev-website"
XYZ_TARGETS="proxy remnanode-relay-03 remnanode-relay-04 remnashop remnaware-subscription"
for n in cert-manager ${THERO_TARGETS/ therodev-website/} $XYZ_TARGETS homarr; do kubectl create ns "$n" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; done

tls() { # ns name payload [annotations...]
  local ns=$1 name=$2 data=$3; shift 3
  kubectl -n "$ns" create secret generic "$name" --type=kubernetes.io/tls --from-literal=tls.crt="cert-$data" --from-literal=tls.key="key-$data" --dry-run=client -o yaml |
    kubectl apply -f - >/dev/null
  [ $# -gt 0 ] && kubectl -n "$ns" annotate secret "$name" --overwrite "$@" >/dev/null || true
}
EMB=reflector.v1.k8s.emberstack.com
# listed sources: one with Emberstack annotations (as today), one without
tls cert-manager wildcard-therodev-tls v1 $EMB/reflection-allowed=true $EMB/reflection-auto-enabled=true \
  $EMB/reflection-allowed-namespaces='.*' $EMB/reflection-auto-namespaces='3xui,homarr'
tls cert-manager wildcard-403404502-xyz-tls v1
# annotated but unlisted: must be ignored
kubectl -n teleport create secret generic teleport-cnpg-client-ca --from-literal=ca.crt=ca --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n teleport annotate secret teleport-cnpg-client-ca --overwrite $EMB/reflection-allowed=true $EMB/reflection-auto-enabled=true \
  $EMB/reflection-allowed-namespaces=identity,netbird $EMB/reflection-auto-namespaces=identity,netbird >/dev/null
# unannotated, unlisted
kubectl -n cert-manager create secret generic unrelated --from-literal=x=y --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# foreign Opaque with a source's name, like proxy on MSK today
kubectl -n proxy delete secret wildcard-403404502-xyz-tls --ignore-not-found >/dev/null
kubectl -n proxy create secret generic wildcard-403404502-xyz-tls --from-literal=tls.crt=old >/dev/null
FOREIGN_UID=$(kubectl -n proxy get secret wildcard-403404502-xyz-tls -o jsonpath='{.metadata.uid}')

if [ "${E2E_DEPLOY:-manifests}" = helm ]; then
  # the chart with the MSK pilot values; test clusters have no worker label
  helm upgrade --install secret-reflector charts/secret-reflector -n kube-system \
    -f charts/secret-reflector/ci/msk-pilot-values.yaml --set-json 'nodeSelector={}' --wait --timeout 3m >/dev/null || fail "helm install"
else
  kubectl apply -f deploy/rbac.yaml >/dev/null
  if [ "$NODE_SELECTOR_FIX" = 1 ]; then
    sed '/nodeSelector:/,+1d' deploy/msk-pilot.yaml | kubectl apply -f - >/dev/null
  else
    kubectl apply -f deploy/msk-pilot.yaml >/dev/null
  fi
fi
kubectl -n kube-system rollout status deploy/secret-reflector --timeout=180s >/dev/null || fail "rollout"
for p in $(kubectl -n kube-system get pods -l app.kubernetes.io/name=secret-reflector -o jsonpath='{.items[*].metadata.name}'); do
  [ "$(kubectl get --raw "/api/v1/namespaces/kube-system/pods/$p:8080/proxy/readyz")" = "ok" ] || fail "$p not ready"
  [ "$(kubectl -n kube-system get pod "$p" -o jsonpath='{.spec.securityContext.runAsUser}:{.spec.securityContext.runAsGroup}')" = "65534:65534" ] || fail "$p not running as nobody"
done
ok "both replicas ready, running as 65534:65534"

src1=$(hash_of cert-manager wildcard-therodev-tls); src2=$(hash_of cert-manager wildcard-403404502-xyz-tls)
in_sync() { local h=$1 s=$2 n; shift 2; for n in "$@"; do [ "$(hash_of "$n" "$s" 2>/dev/null)" = "$h" ] || return 1; done; }
wait_for "in_sync $src1 wildcard-therodev-tls ${THERO_TARGETS/ therodev-website/}" || fail "therodev copies"
wait_for "in_sync $src2 wildcard-403404502-xyz-tls ${XYZ_TARGETS/proxy /}" || fail "xyz copies"
ok "copies in all allowlisted namespaces"

kubectl -n homarr get secret wildcard-therodev-tls >/dev/null 2>&1 && fail "copy outside the allowlist (homarr, requested only by annotation)"
ok "no copy outside the allowlist"
for n in identity netbird; do kubectl -n "$n" get secret teleport-cnpg-client-ca >/dev/null 2>&1 && fail "unlisted CA copied to $n"; done
ok "annotated but unlisted source ignored"
[ "$(kubectl get secret -A --field-selector metadata.name=unrelated --no-headers | wc -l)" -eq 1 ] || fail "unannotated Secret copied"
ok "unannotated Secret ignored"
[ "$(kubectl -n proxy get secret wildcard-403404502-xyz-tls -o jsonpath='{.metadata.uid}/{.type}')" = "$FOREIGN_UID/Opaque" ] || fail "foreign Opaque changed"
ok "foreign Opaque untouched"

pod_metrics() { kubectl get --raw "/api/v1/namespaces/kube-system/pods/$1:8080/proxy/metrics"; }
lease_holder() { kubectl -n kube-system get lease secret-reflector -o jsonpath='{.spec.holderIdentity}'; }
copy_status() {
  local data=$1 secret=$2 target=$3
  awk -v secret="$secret" -v target="$target" '
    index($1, "source_namespace=\"cert-manager\"") &&
    index($1, "secret=\"" secret "\"") && index($1, "target_namespace=\"" target "\"") {
      if ($1 ~ /^secret_reflector_copy_status\{/) { status=$2 }
      if ($1 ~ /^secret_reflector_copy_last_check_timestamp_seconds\{/) { checked=$2 }
    }
    END { if (status != "" && checked > 0) print status }
  ' <<<"$data"
}
copy_is() {
  local leader data
  leader=$(lease_holder) && [ -n "$leader" ] && data=$(pod_metrics "$leader") || return 1
  [ "$(copy_status "$data" "$1" "$2")" = "$3" ]
}
metric() { pod_metrics "$1" | awk -v m="$2" '$1 ~ "^"m {s+=$2} END{print s+0}'; }
leader=$(lease_holder)
pods=$(kubectl -n kube-system get pods -l app.kubernetes.io/name=secret-reflector -o jsonpath='{.items[*].metadata.name}')
[ "$(echo "$pods" | wc -w)" -eq 2 ] || fail "expected 2 replicas"
for p in $pods; do
  w=$(metric "$p" secret_reflector_writes_total)
  if [ "$p" = "$leader" ]; then
    [ "$w" -gt 0 ] || fail "leader $p wrote nothing"
  else
    [ "$w" -eq 0 ] || fail "standby $p wrote $w times"
    data=$(pod_metrics "$p")
    if grep -E '^secret_reflector_copy_(status|last_check_timestamp_seconds)\{' <<<"$data" >/dev/null; then
      fail "standby $p exposes copy metrics"
    fi
  fi
done
ok "one Lease holder ($leader); only it writes"

thero_secret=wildcard-therodev-tls
xyz_secret=wildcard-403404502-xyz-tls
wait_for 'copy_is "$thero_secret" therodev-website 4' || fail "absent namespace metric"
wait_for 'copy_is "$xyz_secret" proxy 5' || fail "foreign copy metric"
wait_for 'copy_is "$thero_secret" 3xui 1' || fail "current copy metric"
kubectl create ns therodev-website >/dev/null
wait_for 'copy_is "$thero_secret" therodev-website 1' || fail "new namespace copy metric"
wait_for "in_sync $src1 wildcard-therodev-tls $THERO_TARGETS" || fail "therodev copies including new namespace"
ok "leader reports current, foreign and absent namespace states"


kubectl -n kube-system delete pod "$leader" --wait=false >/dev/null
tls cert-manager wildcard-403404502-xyz-tls v2
src2=$(hash_of cert-manager wildcard-403404502-xyz-tls)
wait_for "in_sync $src2 wildcard-403404502-xyz-tls ${XYZ_TARGETS/proxy /}" 60 || fail "rotation after leader loss"
new=$(kubectl -n kube-system get lease secret-reflector -o jsonpath='{.spec.holderIdentity}')
[ -n "$new" ] && [ "$new" != "$leader" ] || fail "no new leader"
ok "standby took over ($new) and propagated the rotation"

c=0; for p in $(kubectl -n kube-system get pods -l app.kubernetes.io/name=secret-reflector -o jsonpath='{.items[*].metadata.name}'); do
  c=$((c + $(metric "$p" secret_reflector_conflicting_writer_total))); done
[ "$c" -eq 0 ] || fail "conflicting writer reported"
ok "no conflicting writer"
wait_for 'copy_is "$xyz_secret" remnanode-relay-03 1' || fail "current copy metric after leadership change"
# Keep reflected-version unchanged. An external write to the payload must be
# visible even when the version marker still matches the source.
kubectl -n remnanode-relay-03 patch secret "$xyz_secret" --type merge \
  -p '{"data":{"tls.crt":"c3ludGhldGljLWRyaWZ0"}}' >/dev/null
wait_for 'copy_is "$xyz_secret" remnanode-relay-03 2' || fail "same reflected-version drift metric"
tls cert-manager "$xyz_secret" v3
src2=$(hash_of cert-manager "$xyz_secret")
wait_for "in_sync $src2 wildcard-403404502-xyz-tls ${XYZ_TARGETS/proxy /}" || fail "repair of drift by source rotation"
wait_for 'copy_is "$xyz_secret" remnanode-relay-03 1' || fail "current copy metric after drift repair"
kubectl -n cert-manager delete secret "$xyz_secret" >/dev/null
wait_for 'copy_is "$xyz_secret" remnanode-relay-03 6' || fail "missing source metric"
ok "payload drift, rotation and source absence reported"

# With Helm the allowlist checksum triggers the pod rollout. A plain manifest
# uses a fresh process after changing the startup ConfigMap.
if [ "${E2E_DEPLOY:-manifests}" = helm ]; then
  values=$(mktemp)
  trap 'rm -f -- "$values"' EXIT
  sed 's/, therodev-website//' charts/secret-reflector/ci/msk-pilot-values.yaml >"$values"
  helm upgrade secret-reflector charts/secret-reflector -n kube-system \
    -f "$values" --set-json 'nodeSelector={}' --wait --timeout 3m >/dev/null || fail "helm allowlist update"
else
  sed 's/, therodev-website//' deploy/msk-pilot.yaml |
    sed '/^---/,$d' | kubectl apply -f - >/dev/null
  kubectl -n kube-system rollout restart deploy/secret-reflector >/dev/null
fi
kubectl -n kube-system rollout status deploy/secret-reflector --timeout=180s >/dev/null || fail "allowlist rollout"
wait_for 'copy_is "$thero_secret" 3xui 1' || fail "retained pair after allowlist rollout"
data=$(pod_metrics "$(lease_holder)")
if grep -E '^secret_reflector_copy_(status|last_check_timestamp_seconds)\{' <<<"$data" |
  grep -F 'target_namespace="therodev-website"' >/dev/null; then
  fail "removed target still emits metrics"
fi
[ "$(hash_of therodev-website "$thero_secret")" = "$src1" ] || fail "removed target copy changed"
ok "allowlist rollout pruned the metric pair and preserved the target copy"
echo "E2E PASSED"
