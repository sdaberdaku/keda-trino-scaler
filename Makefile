# renovate: datasource=docker depName=golang
GO_IMAGE ?= golang:1.27
IMAGE ?= keda-trino-scaler:dev
# renovate: datasource=go depName=google.golang.org/protobuf
PROTOC_GEN_GO_VERSION ?= v1.36.12
# renovate: datasource=go depName=google.golang.org/grpc/cmd/protoc-gen-go-grpc
PROTOC_GEN_GO_GRPC_VERSION ?= v1.6.2
CACHE_DIR ?= $(HOME)/.cache/keda-trino-scaler

# Use a local Go toolchain if there is one, otherwise run Go in a container.
ifeq ($(shell command -v go 2>/dev/null),)
DOCKER_RUN = docker run --rm -v $(CURDIR):/src -w /src \
	-v $(CACHE_DIR)/go:/go -v $(CACHE_DIR)/build:/.cache/go-build \
	-e GOCACHE=/.cache/go-build
GO = $(DOCKER_RUN) -u $(shell id -u):$(shell id -g) -e HOME=/tmp $(GO_IMAGE) go
GO_STATIC = $(DOCKER_RUN) -u $(shell id -u):$(shell id -g) -e HOME=/tmp -e CGO_ENABLED=0 $(GO_IMAGE) go
GOFMT = $(DOCKER_RUN) -u $(shell id -u):$(shell id -g) -e HOME=/tmp $(GO_IMAGE) gofmt
else
GO = go
GO_STATIC = CGO_ENABLED=0 go
GOFMT = gofmt
endif

.PHONY: proto test build tidy image chart-lint e2e

$(CACHE_DIR)/go $(CACHE_DIR)/build:
	mkdir -p $@

# Regenerate the gRPC stubs. Needs protoc, so it runs in the container as root
# (to apt-get) and hands the generated files back to the caller.
proto: | $(CACHE_DIR)/go $(CACHE_DIR)/build
	docker run --rm -v $(CURDIR):/src -w /src \
		-v $(CACHE_DIR)/go:/go -v $(CACHE_DIR)/build:/.cache/go-build \
		-e GOCACHE=/.cache/go-build $(GO_IMAGE) sh -ec ' \
		apt-get update -qq && apt-get install -y -qq protobuf-compiler >/dev/null; \
		go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION); \
		go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION); \
		protoc --go_out=. --go_opt=paths=source_relative \
			--go-grpc_out=. --go-grpc_opt=paths=source_relative \
			externalscaler/externalscaler.proto; \
		chown -R $(shell id -u):$(shell id -g) externalscaler /go /.cache/go-build'

tidy: | $(CACHE_DIR)/go $(CACHE_DIR)/build
	$(GO) mod tidy

test: | $(CACHE_DIR)/go $(CACHE_DIR)/build
	$(GO) vet ./...
	@out=$$($(GOFMT) -l $$(git ls-files '*.go' | grep -v '^externalscaler/')); \
		if [ -n "$$out" ]; then echo "gofmt: these files are not formatted:"; echo "$$out"; exit 1; fi
	$(GO) test -race ./...

build: | $(CACHE_DIR)/go $(CACHE_DIR)/build
	$(GO_STATIC) build -trimpath -o bin/keda-trino-scaler .

image:
	docker build -t $(IMAGE) .

chart-lint:
	scripts/chart-lint.sh

e2e: image
	e2e/run.sh
