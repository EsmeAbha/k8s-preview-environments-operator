# Linux/macOS shortcuts. On Windows, run the commands in each target directly.
ENVTEST_K8S_VERSION ?= 1.35.0

.PHONY: generate envtest test vet fmt-check run

## generate: deepcopy, CRD and RBAC from the Go types and kubebuilder markers
generate:
	go tool controller-gen object paths=./api/v1alpha1
	go tool controller-gen crd paths=./api/v1alpha1 output:crd:artifacts:config=config/crd/bases
	go tool controller-gen rbac:roleName=preview-env-operator paths=./internal/controller output:rbac:artifacts:config=config/rbac

## envtest: download kube-apiserver and etcd into ./bin
envtest:
	go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir ./bin -p path

## test: unit tests, manifest checks and envtest integration tests
test: envtest
	KUBEBUILDER_ASSETS="$(CURDIR)/$$(go tool setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir ./bin -i -p path)" go test -count=1 ./...

vet:
	go vet ./...

fmt-check:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)

## run: run the operator against the cluster in your kubeconfig, without leader election
run:
	go run ./cmd --leader-elect=false
