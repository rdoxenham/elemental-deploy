GO_MODULE    := github.com/suse/elemental-deploy
VERSION      ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# Rendering checks the release manifest against the Elemental version, which Elemental
# stamps at build time: the binary must carry the version of the Elemental it imports. That is
# the commit go.mod's replace points to (render and rootless unpack, on top of v3.1.0) until
# both land in a tagged Elemental release.
ELEMENTAL_VERSION ?= v3.1.0

LDFLAGS := -X main.version=$(VERSION) -X github.com/suse/elemental/v3/version.version=$(ELEMENTAL_VERSION)
TF_BIN  ?= $(shell command -v terraform 2>/dev/null || command -v tofu 2>/dev/null)
TF_ROOTS := $(wildcard internal/providers/*/modules/*)

.PHONY: build build-linux clean test integration-test fmt vet tf-fmt tf-validate check

build:
	go build -ldflags '$(LDFLAGS)' -o build/elemental3-deploy ./cmd/elemental3-deploy

# A static Linux binary, e.g. to run "image build" on a Linux host: build/elemental3-deploy-linux-<arch>.
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(or $(ARCH),amd64) go build -ldflags '$(LDFLAGS)' -o build/elemental3-deploy-linux-$(or $(ARCH),amd64) ./cmd/elemental3-deploy

# Removes the built binaries, as in Elemental's Makefile.
clean:
	@rm -rfv build

test:
	go test -ldflags '$(LDFLAGS)' ./...

# Renders CONFIG (an Elemental configuration directory with a deploy.yaml) for real.
integration-test:
	@test -n "$(CONFIG)" || { echo "usage: make integration-test CONFIG=<dir>"; exit 1; }
	ELEMENTAL_DEPLOY_TEST_CONFIG=$(abspath $(CONFIG)) go test -ldflags '$(LDFLAGS)' -run TestRenderIntegration -v ./internal/deploy/

fmt:
	gofmt -l -w .

vet:
	go vet ./...

tf-fmt:
	@test -n "$(TF_BIN)" || { echo "terraform or tofu is required"; exit 1; }
	$(TF_BIN) fmt -check -recursive internal/providers

# Downloads the providers of each root module into a temporary copy.
tf-validate:
	@test -n "$(TF_BIN)" || { echo "terraform or tofu is required"; exit 1; }
	@set -e; for root in $(TF_ROOTS); do \
		tmp=$$(mktemp -d); cp $$root/*.tf $$tmp/; cp $$root/*.tftpl $$tmp/ 2>/dev/null || true; \
		echo "== $$root"; \
		(cd $$tmp && $(TF_BIN) init -backend=false -input=false >/dev/null && $(TF_BIN) validate); \
		rm -rf $$tmp; \
	done

check: vet test tf-fmt tf-validate
