#!/usr/bin/env bash
# End-to-end check of the MSK pilot on a throwaway cluster (kind in CI, any test cluster locally).
# Needs: kubectl pointed at the cluster, image ghcr.io/therodev-corp/secret-reflector:v0.1.0 loaded into it.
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
for n in cert-manager $THERO_TARGETS $XYZ_TARGETS homarr; do kubectl create ns "$n" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; done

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
wait_for "in_sync $src1 wildcard-therodev-tls $THERO_TARGETS" || fail "therodev copies"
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

metric() { kubectl get --raw "/api/v1/namespaces/kube-system/pods/$1:8080/proxy/metrics" | awk -v m="$2" '$1 ~ "^"m {s+=$2} END{print s+0}'; }
leader=$(kubectl -n kube-system get lease secret-reflector -o jsonpath='{.spec.holderIdentity}')
pods=$(kubectl -n kube-system get pods -l app.kubernetes.io/name=secret-reflector -o jsonpath='{.items[*].metadata.name}')
[ "$(echo "$pods" | wc -w)" -eq 2 ] || fail "expected 2 replicas"
for p in $pods; do
  w=$(metric "$p" secret_reflector_writes_total)
  if [ "$p" = "$leader" ]; then [ "$w" -gt 0 ] || fail "leader $p wrote nothing"; else [ "$w" -eq 0 ] || fail "standby $p wrote $w times"; fi
done
ok "one Lease holder ($leader); only it writes"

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
echo "E2E PASSED"
