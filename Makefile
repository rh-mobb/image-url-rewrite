NAMESPACE ?= image-url-rewrite
# Default: image built in-cluster by `make cluster-build` (internal registry).
IMG ?= image-registry.openshift-image-registry.svc:5000/$(NAMESPACE)/image-url-rewrite:latest

.PHONY: build test vet lint fmt image push cluster-build deploy undeploy

build:
	go build -o bin/webhook ./cmd/webhook

test:
	go test -race ./...

vet:
	go vet ./...

lint: vet
	golangci-lint run ./...

fmt:
	gofmt -w .

# Local image build. Note: on Apple Silicon add --platform linux/amd64 for x86 clusters.
image:
	podman build -f Containerfile -t $(IMG) .

push:
	podman push $(IMG)

# Builds the Containerfile inside the cluster (binary Docker-strategy build)
# into the ImageStream $(NAMESPACE)/image-url-rewrite. No external registry needed.
cluster-build:
	oc apply -f deploy/namespace.yaml
	oc -n $(NAMESPACE) get bc/image-url-rewrite >/dev/null 2>&1 || \
		oc -n $(NAMESPACE) new-build --name image-url-rewrite --binary --strategy docker --to image-url-rewrite:latest
	oc -n $(NAMESPACE) patch bc/image-url-rewrite --type merge \
		-p '{"spec":{"strategy":{"dockerStrategy":{"dockerfilePath":"Containerfile"}}}}'
	oc -n $(NAMESPACE) start-build image-url-rewrite --from-dir . --follow --wait

# Applies deploy/ with the image overridden to $(IMG), via a throwaway overlay
# so tracked files are not modified and no standalone kustomize is required.
deploy:
	@tmp=$$(mktemp -d "$(CURDIR)/.overlay.XXXXXX") && trap 'rm -rf "$$tmp"' EXIT && \
	printf '%s\n' \
		'apiVersion: kustomize.config.k8s.io/v1beta1' \
		'kind: Kustomization' \
		'resources: [../deploy]' \
		'patches:' \
		'  - target: {kind: Deployment, name: image-url-rewrite}' \
		'    patch: |-' \
		'      - op: replace' \
		'        path: /spec/template/spec/containers/0/image' \
		'        value: $(IMG)' > "$$tmp/kustomization.yaml" && \
	oc apply -k "$$tmp"
	# Image tag is usually unchanged (:latest), so force pods to pick up a new build.
	oc -n $(NAMESPACE) rollout restart deploy/image-url-rewrite
	oc -n $(NAMESPACE) rollout status deploy/image-url-rewrite --timeout=180s

undeploy:
	oc delete mutatingwebhookconfiguration image-url-rewrite --ignore-not-found
	oc delete namespace $(NAMESPACE) --ignore-not-found
