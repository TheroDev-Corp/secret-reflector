# secret-reflector

A small drop-in replacement for [emberstack/kubernetes-reflector](https://github.com/emberstack/kubernetes-reflector), **Secrets only**, written in Go.

It reads the same annotations on source Secrets and writes the same annotations on copies. Copies made by Emberstack are adopted as they are (same UID, no rewrite), and Emberstack adopts this controller's copies if you switch back.

Status: **prototype**, tested on a local K3s v1.36 stand only. Not used in production.

## Annotations

On the source Secret (prefix `reflector.v1.k8s.emberstack.com/`):

| Annotation | Meaning |
|---|---|
| `reflection-allowed: "true"` | the Secret may be copied |
| `reflection-allowed-namespaces: "a,b,re.*"` | where copies are allowed (comma-separated names or regular expressions; empty = anywhere) |
| `reflection-auto-enabled: "true"` | create copies automatically |
| `reflection-auto-namespaces: "a,b,re.*"` | where copies are created |

On each copy the controller sets `reflects: "<ns>/<name>"`, `auto-reflects: "True"` and `reflected-version: "<source resourceVersion>"`, like Emberstack does.

ConfigMaps and manual (non-auto) reflection are not implemented.

## Behaviour

- **Metadata-only watch.** Secrets are watched as `PartialObjectMetadata`, so the controller never keeps the payload of unrelated Secrets (Helm releases, keys) in memory or on the wire. A full `GET` is made only for a changed source and for a copy that must be written.
- **No rewrite when up to date.** If a copy already carries the source's `reflected-version`, no API call is made.
- **Foreign Secrets are never overwritten.** A Secret with the same name but without `reflects: <this source>` is left alone and counted in `secret_reflector_foreign_skips_total`.
- **Type changes.** Secret `type` is immutable. If the source type differs from the type of one of its own copies, the copy is deleted (with a UID precondition) and created again.
- **One failing target does not block the others.** The source is retried with backoff until every target is written.
- **New namespaces** that match `reflection-auto-namespaces` get a copy right away; copies are removed when the source is deleted or stops matching a namespace.

## Metrics and health

`:8080/metrics` (plain text): `secret_reflector_writes_total`, `secret_reflector_foreign_skips_total`, `secret_reflector_errors_total`, `secret_reflector_queue_depth`. `:8080/healthz` for probes.

## Stand results

K3s v1.36.5+k3s1 (SQLite), cert-manager v1.21.3, Emberstack Reflector 10.0.81, 141 Secrets including 35 Helm-like Secrets of ~150 KiB, two wildcard certificates and one CA Secret reflected into 17 namespaces. Scenario: restart the controller, then rotate both certificates and the CA.

| | Emberstack 10.0.81 | Carvel secretgen-controller 0.21.4 | secret-reflector |
|---|---|---|---|
| Pod memory (`memory.current`) | 96 MiB | 39 MiB | 8 MiB |
| Watch traffic on Secrets in the scenario | ~10 MB | ~7.6 MB | ~0.7 MB |

Checked on the stand:

- switching Emberstack → secret-reflector: 22/22 Secrets kept their UID, nothing was rewritten;
- rotation of both certificates and the CA: 17/17 copies in sync, no errors;
- writes blocked in one namespace (admission policy): the other copies were updated, the blocked one was retried and caught up after unblocking;
- switching back to Emberstack: 22/22 UIDs kept, and a rotation under Emberstack updated every copy.

## Build and run

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/secret-reflector .
docker build -t secret-reflector:dev .
kubectl apply -f deploy.yaml   # ServiceAccount, RBAC, Deployment in kube-system
```

Scale Emberstack to zero before starting this controller, so only one controller writes the copies.

## License

Apache-2.0
