# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Purpose

`image-url-rewrite` is a mutating admission webhook for OpenShift, written in Go. It rewrites Pod container image references using ordered regex rules stored in a ConfigMap. Typical use: sending public registry pulls to a mirror.

## Commands

`go.mod` pins `go 1.27.0`. With the default `GOTOOLCHAIN=auto`, an older local `go` downloads 1.27 automatically.

```sh
make build                     # bin/webhook
make test                      # go test -race ./...
go test ./internal/webhook -run TestEphemeralSubresourceOnlyNewContainers -v   # single test
make vet
make lint                      # golangci-lint; the local install needs a Go 1.27-capable build and a v2 config
make cluster-build              # builds the Containerfile in-cluster (binary BuildConfig) into ImageStream image-url-rewrite/image-url-rewrite
make deploy                     # oc apply -k via a temp overlay that sets the image to $(IMG), then rollout restart (the tag is usually :latest)
make undeploy                   # deletes the MutatingWebhookConfiguration and namespace
make image push IMG=...         # local podman build/push instead (cluster nodes are amd64; on Apple Silicon add --platform linux/amd64)
oc kustomize deploy            # render manifests without applying
```

## Architecture

- `cmd/webhook`: flags, wiring, and the HTTPS server. `/mutate` is the admission endpoint and `/healthz` is the health check, both on `:8443`.
- `internal/rules`: parses the rules YAML (`UnmarshalStrict`, so unknown keys are errors) and compiles it into an immutable `RuleSet`. `Store` holds it in an `atomic.Pointer` and reloads it by polling the mounted ConfigMap file. A failed reload keeps the last good rules. A failed load at startup is fatal.
- `internal/webhook`: decodes the `AdmissionReview` and returns a JSONPatch of `replace` ops on `.../image`.
- `internal/certs`: `GetCertificate` reloads the TLS key pair when the file mtimes change. The service-ca operator rotates the certificate in place.
- `deploy/`: Kustomize manifests. `internal/rules/deploy_test.go` checks that the rules in `deploy/configmap.yaml` load and are idempotent. There's no RBAC, because the webhook reads nothing from the API. The rules come from a ConfigMap volume and the certificate from a service-ca Secret volume.

### Rewrite semantics (`internal/rules/rules.go`)

- Rules are evaluated **in order against the normalized reference**, and the **first match wins**. Normalization uses `distribution/reference.ParseNormalizedNamed`, so `nginx` is matched as `docker.io/library/nginx`, and tags and digests are kept.
- `replace` uses `regexp.ReplaceAllString` expansion: `$1`, `${name}`, and `$0` for the whole match.
- `${namespace}` / `$namespace` expand to the admitted Pod's namespace (`AdmissionRequest.Namespace`). This happens before regex expansion, by rewriting the template in `Rule.template`. A `match` may not define a capture group named `namespace`.
- `checkTemplate` rejects references Go would silently expand to `""`: out-of-range `$N`, unknown `${name}`, and `$1abc` (Go reads that as a group named `1abc`; write `${1}abc`). `parseTemplate` mirrors the reference syntax of `regexp.Expand`. Keep the two in sync.
- The OpenShift internal registry only accepts `<namespace>/<imagestream>`, so rules that target it must flatten the repository path. See the `quay-mirror` rule in `deploy/configmap.yaml`.
- A matching rule whose output is unchanged (for example `replace: '$0'`) is an allowlist entry. It stops evaluation and keeps the image as originally written.
- If the output isn't a valid reference, the original image is kept and an admission warning is returned.
- Images that can't be parsed are left alone.
- The webhook **never denies**. Every problem becomes a log line plus an admission warning, so a bad rule can't block workloads by itself. (`failurePolicy: Fail` still blocks Pod creation in opted-in namespaces if the webhook is unreachable.)
- `reinvocationPolicy: Never`. Rules must not match their own output. `TestRewriteIdempotent` covers this for the test rules.

### Which containers are rewritten (`internal/webhook/handler.go`)

- Pod `CREATE`: `initContainers`, `containers`, and `ephemeralContainers`.
- `UPDATE` on the `pods/ephemeralcontainers` subresource: only ephemeral containers that aren't in `oldObject`. Existing ones are immutable, and the subresource rejects changes to any other field.
- Any other operation: allowed with no patch.

### Namespace scoping (two layers, keep them in sync)

1. In `deploy/mutatingwebhookconfiguration.yaml`, the `namespaceSelector` makes the webhook opt-in through `matchLabels: image-url-rewrite/enabled: "true"`. It also has a `NotIn` on `kubernetes.io/metadata.name` for the webhook's own namespace, `default`, `openshift`, and `kube-system`/`kube-public`/`kube-node-lease`.
2. The selector can't express name prefixes, so the server also skips namespaces in `-exclude-namespaces` (default `default,openshift`), anything with a prefix in `-exclude-namespace-prefixes` (default `openshift-,kube-`), and its own namespace. It learns its namespace from `POD_NAMESPACE`, which the Downward API sets.

## Behavior verified on a cluster

On OpenShift 4.22 (ROSA): pods, init containers, and `kubectl debug` ephemeral containers are rewritten in a labelled namespace and left alone in an unlabelled one. `${namespace}` rules that point at the internal registry pull successfully from an ImageStream in the Pod's own namespace. An Argo CD app (`test/e2e/bgd/`) is rewritten, and Argo CD stays Synced because only Pods are mutated, not the Deployment. If the app's Git repo contains its own Namespace manifest, an opt-in label added with `oc apply` is removed on sync, because of last-applied-configuration. Add the label with `oc create`/`oc label`, or put it in Git. ConfigMap edits take effect in about 1 minute, because of the kubelet volume sync delay. To check a rewrite without creating anything, use `oc run ... --dry-run=server -o jsonpath='{.spec.containers[0].image}'`.
