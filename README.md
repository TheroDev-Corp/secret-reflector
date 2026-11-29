# secret-reflector

A small drop-in replacement for [emberstack/kubernetes-reflector](https://github.com/emberstack/kubernetes-reflector) for **automatic reflection of Secrets**, written in Go.

It reads the same annotations on source Secrets and writes the same annotations on copies. Copies made by Emberstack are adopted as they are (same UID, no rewrite), and Emberstack adopts this controller's copies if you switch back.

Status: **release candidate**, tested on a local K3s v1.36 stand; not deployed yet.

## Scope

Supported, because this is what the TheroDev fleet uses:

| Annotation on the source (`reflector.v1.k8s.emberstack.com/…`) | Meaning |
|---|---|
| `reflection-allowed: "true"` | the Secret may be copied |
| `reflection-allowed-namespaces: "a,b,re.*"` | where copies are allowed: comma-separated names or regular expressions matched against the whole name; empty = anywhere |
| `reflection-auto-enabled: "true"` | create copies automatically |
| `reflection-auto-namespaces: "a,b,re.*"` | where copies are created |

On each copy the controller sets `reflects: "<ns>/<name>"`, `auto-reflects: "True"` and `reflected-version: "<source resourceVersion>"`, exactly like Emberstack.

Not supported (not used in the fleet): ConfigMaps, manual reflection (a target that asks for a copy with `reflects` itself), Emberstack's cert-manager integration annotations.

## Allowlist mode (pilots)

`-allowlist=<file>` limits the controller to known sources and their approved target namespaces:

```yaml
sources:
  - source: cert-manager/wildcard-therodev-tls
    targets: [3xui, argocd, netbird]
```

With an allowlist the controller handles **only** the listed sources — every other Secret, annotated for Emberstack or not, is ignored; copies are created exactly in the listed namespaces (source annotations are not used for targeting); and nothing is written or deleted in a namespace that is not listed for that source. A malformed file (regex targets, duplicates, the source namespace as a target, unknown fields) stops the controller at start.

`deploy/msk-pilot.yaml` is the MSK pilot: the two wildcard TLS sources and their 13 + 5 targets; the Teleport CNPG CA is deliberately not listed (a unit test checks the shipped file).

## Behaviour

- **Metadata-only watch.** Secrets are watched as `PartialObjectMetadata`; the controller never keeps the payload of unrelated Secrets (Helm releases, keys) in memory or on the wire. A full `GET` is made only for a changed source and for a copy that must be written.
- **No rewrite when up to date.** A copy that carries the source's `reflected-version` costs no API call.
- **Foreign Secrets are never touched.** A Secret with the same name but without `reflects: <this source>` is left alone, counted in `secret_reflector_foreign_skips_total` and reported as a `ForeignTarget` Warning event on the source. Emberstack, in contrast, deletes Secrets with the source's name in every previously matched namespace when a source loses its annotations — including Secrets it never created.
- **Type changes.** Secret `type` is immutable; if it differs on one of the controller's own copies, the copy is deleted (UID precondition) and created again.
- **One failing target does not block the others.** Every target is attempted; the source is retried with backoff until all succeed. Failures are logged and reported as `CopyFailed` events.
- **Deletions are safe.** Copies are deleted with a UID precondition, so an object that replaced a copy in the meantime is kept. Copies are removed when the source is deleted, loses its annotations, or stops matching a namespace.
- **New namespaces** that match get a copy right away; a full re-check runs every `-resync` (30 min).
- **A second writer is reported.** Every write is recorded with field manager `secret-reflector`; if another manager changes one of its copies afterwards (Emberstack, Carvel, a person), the controller logs it, emits a `ConflictingWriter` event and counts `secret_reflector_conflicting_writer_total`. Copies last written by Emberstack before the switch are adopted silently.
- **High availability.** With `-leader-elect` (default) replicas share a Lease; only the leader writes. A leader that loses the Lease exits and restarts clean.

## Operations

| Endpoint | |
|---|---|
| `:8080/metrics` | Prometheus metrics, below, plus Go/process metrics |
| `:8080/healthz` | liveness |
| `:8080/readyz` | ready after the caches synced (always ready on a standby replica) |

| Metric | |
|---|---|
| `secret_reflector_writes_total{op}` | writes to the API: create, update, recreate, delete |
| `secret_reflector_errors_total{op}` | failed API operations |
| `secret_reflector_foreign_skips_total` | targets left alone because a foreign Secret has the name |
| `secret_reflector_conflicting_writer_total` | own copies changed by another field manager afterwards |
| `secret_reflector_sources`, `secret_reflector_copies` | sources and automatic copies known to the controller |
| `secret_reflector_queue_depth` | sources waiting to be reconciled |
| `secret_reflector_last_success_timestamp_seconds` | last source reconciled without errors |

Suggested alerts: `increase(secret_reflector_errors_total[15m]) > 0`, `increase(secret_reflector_conflicting_writer_total[15m]) > 0`, and `time() - secret_reflector_last_success_timestamp_seconds > 3600` while `secret_reflector_sources > 0`.

Flags: `-allowlist`, `-listen`, `-resync`, `-workers`, `-kube-api-qps`, `-kube-api-burst`, `-leader-elect`, `-leader-election-namespace` (default `$POD_NAMESPACE`), `-leader-election-id`, `-log-json`, `-kubeconfig`.

## Deploy

`deploy/rbac.yaml` (ServiceAccount, cluster-wide Secrets and Namespaces, Events, a Lease in its own namespace) and `deploy/deployment.yaml` (2 replicas, runs as nobody 65534:65534, read-only root filesystem, 64 MiB limit).

The image is `FROM scratch` with the static binary only (no shell, libc or CA bundle) and runs as nobody (65534:65534).

Switching from Emberstack: scale Emberstack to zero, then start this controller. Switching back: scale this controller to zero, then start Emberstack. Never run both at once.

### Helm chart

`charts/secret-reflector`: image (tag or digest), replicas with leader election (two replicas without it are rejected at render time), resources, allowlist (`allowlist.sources`), RBAC, ServiceAccount, security contexts (nobody 65534:65534), node selector/tolerations/affinity. The MSK pilot values are in `charts/secret-reflector/ci/msk-pilot-values.yaml`.

```bash
helm upgrade --install secret-reflector charts/secret-reflector -n kube-system -f charts/secret-reflector/ci/msk-pilot-values.yaml
helm rollback secret-reflector <revision> -n kube-system
```

Changing the allowlist rolls the pods (checksum annotation). A namespace removed from the list keeps its copy — the controller never touches anything outside the list — so delete that copy by hand if it should go. `helm uninstall` removes the controller and its RBAC; copies stay.

Images: `ghcr.io/therodev-corp/secret-reflector:vX.Y.Z` (linux/amd64, linux/arm64), built by CI on `v*` tags.

## Tests

`go test -race ./...` — unit tests on fake clients: list matching, targets, adoption without rewrite, rotation in place, foreign Secrets, type change, deleted source, source without annotations, namespace leaving the list, replaced copy, one failing target, gauges; allowlist parsing, unlisted annotated source ignored (no API calls), targets taken from the list, nothing deleted outside it, conflicting writer detected and adoption not reported, the shipped MSK pilot allowlist.

`test/e2e.sh` — runs in CI on kind twice, with the plain manifests and with the Helm chart (`E2E_DEPLOY=helm`), (and on any throwaway cluster): deploys the MSK pilot with 2 replicas and checks that copies appear exactly in the allowlisted namespaces, an annotated but unlisted source (the CA) and an unannotated Secret are ignored, a foreign Opaque Secret is untouched, only the Lease holder writes, and after the leader is deleted the standby takes over and propagates a rotation with no conflicting writer.

End-to-end on a K3s v1.36.5+k3s1 stand (cert-manager v1.21.3, Emberstack 10.0.81, 141 Secrets including 35 Helm-like Secrets of ~150 KiB, two wildcard certificates and a CA reflected into 17 namespaces, two foreign Opaque Secrets with a source's name):

| Check | Result |
|---|---|
| Emberstack → secret-reflector (2 replicas) | 22/22 UIDs kept, no writes, one leader |
| Leader deleted during a rotation of both certificates and the CA | standby took the Lease, 17/17 copies in sync 11 s after the deletion |
| Source loses its annotations | its 3 copies removed; 2 foreign Secrets kept |
| New namespace in the list | copy within seconds |
| secret-reflector → Emberstack, then rotation | UIDs kept, copies updated |
| Memory (`memory.current` of the pod) | 9 MiB leader, 5 MiB standby (Emberstack 96 MiB, Carvel 39 MiB on the same stand) |
| Watch traffic on Secrets during restart + rotation | ~0.7 MB (Emberstack ~10 MB, Carvel ~7.6 MB) |

## Build

```bash
go test -race ./...
docker buildx build --platform linux/amd64,linux/arm64 -t secret-reflector:dev .
```

## License

Apache-2.0
