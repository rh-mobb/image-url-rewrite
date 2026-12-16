# image-url-rewrite

A mutating admission webhook for OpenShift. It rewrites Pod container image references using ordered regex rules from a ConfigMap. For example, it can send Docker Hub or quay.io pulls to a mirror or to the OpenShift internal registry.

It rewrites `containers`, `initContainers`, and `ephemeralContainers`, but only in namespaces that opt in with a label. The webhook's own namespace and system namespaces (`default`, `openshift`, `openshift-*`, `kube-*`) are never touched.

## Prerequisites

- An OpenShift 4 cluster, and `oc` logged in as a user who can create `MutatingWebhookConfiguration`s (cluster-admin).
- To build or test locally: Go 1.27+ and `make`. `podman` only if you build the image locally.

## Configure rewrite rules

Edit `deploy/configmap.yaml` before deploying. Rules are checked in order and the first match wins. `match` is checked against the full image reference, so `nginx` is matched as `docker.io/library/nginx`.

```yaml
rules:
  - name: dockerhub-mirror
    match: '^docker\.io/(.+)$'
    replace: 'mirror.gcr.io/$1'
  - name: quay-mirror
    match: '^quay\.io/(?:.+/)?([^/:@]+)([:@].*)?$'
    replace: 'image-registry.openshift-image-registry.svc:5000/${namespace}/$1$2'
```

- `$1`, `${1}`, and `${name}` refer to capture groups. `${namespace}` is the namespace of the Pod.
- The webhook refuses to load rules that reference capture groups that don't exist.
- A rule must not match its own output.
- The OpenShift internal registry only accepts `<namespace>/<imagestream>` paths. The image must already exist as an ImageStream tag in the Pod's namespace.

Changes to the ConfigMap on a running cluster take effect in about a minute, with no restart.

## Build

You can build the image on the cluster or locally.

**On the cluster (recommended).** This needs no external registry and builds for the cluster's architecture:

```sh
make cluster-build
```

This creates the `image-url-rewrite` namespace and a binary BuildConfig, uploads the source, and pushes the image to the ImageStream `image-url-rewrite/image-url-rewrite:latest` in the internal registry.

**Locally with podman, pushed to your own registry:**

```sh
make image push IMG=quay.io/<org>/image-url-rewrite:<tag>
```

On Apple Silicon, add `--platform linux/amd64` to the `podman build` in the Makefile for x86 clusters. If the registry is private, give the `image-url-rewrite` ServiceAccount a pull secret.

## Deploy

```sh
make deploy                                         # uses the image from `make cluster-build`
make deploy IMG=quay.io/<org>/image-url-rewrite:<tag>   # or a locally built image
```

This applies `deploy/` to namespace `image-url-rewrite`: the Deployment (2 replicas), Service, rules ConfigMap, PodDisruptionBudget, and `MutatingWebhookConfiguration`. Then it restarts the Deployment so a new build is picked up. The service-ca operator issues the TLS certificate and injects the CA bundle. No manual certificate steps are needed.

### Opt a namespace in

```sh
oc label namespace <name> image-url-rewrite/enabled=true
```

Only Pods created after the label is added are rewritten. Restart existing workloads to pick up the change.

> **Argo CD / GitOps:** if the app's Git repo contains its own `Namespace` manifest, put the label in that manifest. A label added with `oc apply` is removed on the next sync. See `test/e2e/bgd/README.md`.

### Verify

Check what an image would be rewritten to, without creating anything:

```sh
oc -n <name> run check --image=nginx --restart=Never --dry-run=server \
  -o jsonpath='{.spec.containers[0].image}{"\n"}' --command -- true
```

Each rewrite is logged:

```sh
oc -n image-url-rewrite logs deploy/image-url-rewrite | grep 'rewriting image'
```

## Undeploy

```sh
make undeploy
```

This deletes the `MutatingWebhookConfiguration` first, so Pod creation is never blocked by a webhook that has gone away. Then it deletes the `image-url-rewrite` namespace, including the BuildConfig and ImageStream from `make cluster-build`. Pods that were already rewritten keep their rewritten images. You can remove the opt-in labels with `oc label namespace <name> image-url-rewrite/enabled-`.

> The webhook uses `failurePolicy: Fail`. If the webhook pods are down while the configuration still exists, Pod creation fails in opted-in namespaces. Always remove the webhook with `make undeploy`, not by deleting only the Deployment.

## Development

```sh
make build   # bin/webhook
make test    # unit tests with the race detector
make lint    # go vet + golangci-lint (v2, built with Go 1.27+)
```

`test/e2e/bgd/` is a functional test using an Argo CD-deployed app.
