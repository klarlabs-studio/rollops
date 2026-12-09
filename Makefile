# Rollops — developer tasks.
GO      ?= go
BINDIR  ?= bin
DISTDIR ?= dist
MODULE   = go.klarlabs.de/rollops
UI_DIR   = internal/ui/web
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS ?= -X '$(MODULE)/internal/version.Version=$(VERSION)' -X '$(MODULE)/internal/version.Commit=$(COMMIT)' -X '$(MODULE)/internal/version.Date=$(DATE)'
PLATFORMS ?= linux/amd64 linux/arm64 darwin/arm64

.PHONY: all build dist dist-check test race vet fmt fmt-check tidy proto ui-build ui-typecheck examples-check package-check release-check install-systemd run-daemon integration clean

all: fmt-check vet test build

build:
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINDIR)/rollops  ./cmd/rollops
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BINDIR)/rollopsd ./cmd/rollopsd

dist: ui-build
	rm -rf $(DISTDIR)
	mkdir -p $(DISTDIR)
	@set -e; \
	for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		name=rollops_$(VERSION)_$${os}_$${arch}; \
		stage=$$(mktemp -d); \
		mkdir -p "$$stage/$$name/bin" "$$stage/$$name/docs" "$$stage/$$name/deploy/systemd" "$$stage/$$name/scripts" "$$stage/$$name/examples/v1"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o "$$stage/$$name/bin/rollops" ./cmd/rollops; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o "$$stage/$$name/bin/rollopsd" ./cmd/rollopsd; \
		cp README.md CHANGELOG.md LICENSE "$$stage/$$name/"; \
		cp docs/*.md "$$stage/$$name/docs/"; \
		cp -R docs/adr docs/architecture docs/brand "$$stage/$$name/docs/"; \
		cp -R proto "$$stage/$$name/"; \
		cp deploy/systemd/rollopsd.service deploy/systemd/rollopsd.env.example "$$stage/$$name/deploy/systemd/"; \
		cp scripts/install-systemd.sh "$$stage/$$name/scripts/"; \
		cp examples/v1/*.json "$$stage/$$name/examples/v1/"; \
		tar -C "$$stage" -czf "$(DISTDIR)/$$name.tar.gz" "$$name"; \
		rm -rf "$$stage"; \
	done
	cd $(DISTDIR) && shasum -a 256 *.tar.gz > checksums.txt

dist-check: dist
	test -s $(DISTDIR)/checksums.txt
	@count=$$(find $(DISTDIR) -name 'rollops_*.tar.gz' | wc -l | tr -d ' '); \
	want=$$(printf '%s\n' $(PLATFORMS) | wc -l | tr -d ' '); \
	if [ "$$count" != "$$want" ]; then echo "dist archive count $$count != $$want"; exit 1; fi
	cd $(DISTDIR) && shasum -a 256 -c checksums.txt
	@set -e; \
	for archive in $(DISTDIR)/rollops_*.tar.gz; do \
		name=$$(basename "$$archive" .tar.gz); \
		tar -tzf "$$archive" "$$name/docs/api-v1.md" "$$name/docs/adr/0008-first-v1-cutover.md" \
			"$$name/docs/architecture/rollops-next.md" \
			"$$name/docs/brand/rollops-lockup-dark.svg" "$$name/docs/brand/rollops-lockup-light.svg" "$$name/proto/rollops/v1/catalog.proto" \
			"$$name/examples/v1/desired-release.example.json" >/dev/null; \
	done

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	@git ls-files '*.go' | while IFS= read -r f; do [ ! -f "$$f" ] || printf '%s\0' "$$f"; done | xargs -0 gofmt -w

fmt-check:
	@unformatted=$$(git ls-files '*.go' | while IFS= read -r f; do [ ! -f "$$f" ] || printf '%s\0' "$$f"; done | xargs -0 gofmt -l); \
	if [ -n "$$unformatted" ]; then echo "not gofmt-clean:"; echo "$$unformatted"; exit 1; fi

tidy:
	$(GO) mod tidy

ui-build:
	cd $(UI_DIR) && npm run build

ui-typecheck:
	cd $(UI_DIR) && npm run typecheck

examples-check:
	$(GO) test ./internal/config ./internal/reconcile -run 'TestLoad_AllExamples|TestParse_Example|TestLoadDesiredReleaseExample'

package-check:
	bash -n scripts/install-systemd.sh
	shellcheck scripts/install-systemd.sh
	test -f deploy/systemd/rollopsd.service
	test -f deploy/systemd/rollopsd.env.example

release-check: ui-typecheck ui-build examples-check package-check dist-check all

install-systemd: build
	sudo scripts/install-systemd.sh --no-build

# Regenerate gRPC stubs (requires protoc, protoc-gen-go, protoc-gen-go-grpc).
proto:
	protoc --proto_path=proto \
		--go_out=. --go_opt=module=$(MODULE) \
		--go-grpc_out=. --go-grpc_opt=module=$(MODULE) \
		proto/rollops/v1/catalog.proto \
		proto/rollops/plugin/v1/plugin.proto \
		proto/rollops/target/v1/target.proto

# Run the daemon on loopback (HTTP 8080, gRPC 8090, UI behind basic auth).
run-daemon: build
	ROLLOPS_ADDR="$${ROLLOPS_ADDR:-127.0.0.1:8080}" \
	ROLLOPS_GRPC_ADDR="$${ROLLOPS_GRPC_ADDR:-127.0.0.1:8090}" \
	ROLLOPS_ADMIN_TOKEN=devtoken ROLLOPS_UI_USER=admin ROLLOPS_UI_PASSWORD=dev \
	./$(BINDIR)/rollopsd

# Live integration tests: dumb targets against real SSH + FTP servers in Docker.
# Requires Docker. Brings the env up, runs the tagged tests, tears it down.
# The Kubernetes and dogfood tests run only against ROLLOPS_IT_KUBE_CONTEXT,
# a disposable cluster's context; unset, they skip. The current context is
# never used.
integration:
	./test/integration/run.sh

# Live Kubernetes target test against a disposable cluster, named explicitly:
#   minikube start -p rollops-it && make integration-k8s ROLLOPS_IT_KUBE_CONTEXT=rollops-it
integration-k8s:
	@test -n "$(ROLLOPS_IT_KUBE_CONTEXT)" || { echo "set ROLLOPS_IT_KUBE_CONTEXT to a disposable cluster's context"; exit 1; }
	ROLLOPS_IT_KUBE_CONTEXT="$(ROLLOPS_IT_KUBE_CONTEXT)" $(GO) test -tags integration -count=1 -run TestKubernetesTarget_Live -v ./test/integration/...

clean:
	rm -rf $(BINDIR) $(DISTDIR)
