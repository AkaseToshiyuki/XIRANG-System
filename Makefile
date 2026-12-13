SHELL := /bin/sh

GO ?= go
NPM ?= npm
PROTOC ?= protoc
PYTHON ?= python3
VERSION ?= 1.7.0
# Distributable binaries must also run on the baseline CPU for each architecture.
NATIVE_BUILD_ENV := CGO_ENABLED=0 GOOS=linux GOAMD64=v1 GOARM64=v8.0
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
	-X github.com/xirang-grid/xirang/pkg/version.Version=$(VERSION) \
	-X github.com/xirang-grid/xirang/pkg/version.Commit=$(COMMIT) \
	-X github.com/xirang-grid/xirang/pkg/version.BuildTime=$(BUILD_TIME)

.PHONY: build multiarch package-native generate contract-check web-install web-build
all: build


generate:
	$(PROTOC) -I api/proto \
		--go_out=. --go_opt=module=github.com/xirang-grid/xirang \
		--go-grpc_out=. --go-grpc_opt=module=github.com/xirang-grid/xirang \
		xirang/v1/agent.proto

build:
	mkdir -p bin
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirangd ./cmd/xirangd
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirang-agent ./cmd/xirang-agent
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirang-interactive ./cmd/xirang-interactive
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirangctl ./cmd/xirangctl
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirang-maint ./cmd/xirang-maint
	$(GO) build -buildvcs=false -trimpath -ldflags "$(LDFLAGS)" -o bin/xirang-mpi-adapter ./cmd/xirang-mpi-adapter
	ln -sf xirang-mpi-adapter bin/xirang-mpi-adapter-openmpi
	ln -sf xirang-mpi-adapter bin/xirang-mpi-adapter-mpich

multiarch:
	@set -eu; \
	for arch in amd64 arm64; do \
		mkdir -p "dist/linux-$$arch"; \
		for command in xirangd xirang-agent xirangctl xirang-maint xirang-interactive; do \
			$(NATIVE_BUILD_ENV) GOARCH=$$arch $(GO) build -buildvcs=false -trimpath \
				-ldflags "$(LDFLAGS)" -o "dist/linux-$$arch/$$command" "./cmd/$$command"; \
		done; \
		$(NATIVE_BUILD_ENV) GOARCH=$$arch $(GO) build -buildvcs=false -trimpath \
			-ldflags "$(LDFLAGS)" -o "dist/linux-$$arch/xirang-mpi-adapter" ./cmd/xirang-mpi-adapter; \
		ln -sf xirang-mpi-adapter "dist/linux-$$arch/xirang-mpi-adapter-openmpi"; \
		ln -sf xirang-mpi-adapter "dist/linux-$$arch/xirang-mpi-adapter-mpich"; \
	done

package-native: multiarch web-build
	@set -eu; \
	rm -f dist/SHA256SUMS; \
	for arch in amd64 arm64; do \
		archive="xirang-$(VERSION)-linux-$$arch"; \
		stage="dist/$$archive"; \
		rm -rf "$$stage"; \
		mkdir -p "$$stage/bin" "$$stage/share/xirang/web" "$$stage/deploy"; \
		cp -a dist/linux-$$arch/xirangd dist/linux-$$arch/xirang-agent dist/linux-$$arch/xirangctl dist/linux-$$arch/xirang-maint dist/linux-$$arch/xirang-interactive dist/linux-$$arch/xirang-mpi-adapter "$$stage/bin/"; \
		cp -R web/dist/. "$$stage/share/xirang/web/"; \
		cp -R deploy/systemd deploy/openrc deploy/install deploy/config deploy/ssh "$$stage/deploy/"; \
		cp -R deploy/job-artifacts "$$stage/deploy/"; \
		mkdir -p "$$stage/docs"; \
		cp README.md README.zh-CN.md LICENSE THIRD_PARTY_NOTICES.md THIRD_PARTY_NOTICES.zh-CN.md "$$stage/"; \
		$(PYTHON) scripts/collect_third_party_licenses.py "$$stage/share/licenses"; \
		cp -R docs/user "$$stage/docs/"; \
		mkdir -p "$$stage/web/public"; cp -R web/public/brand "$$stage/web/public/"; \
		cp -R examples "$$stage/"; \
		tar --owner=0 --group=0 --numeric-owner -C dist -czf "dist/$$archive.tar.gz" "$$archive"; \
		(cd dist && sha256sum "$$archive.tar.gz") >> dist/SHA256SUMS; \
		rm -rf "$$stage"; \
	done; \
	chmod 0644 dist/SHA256SUMS dist/xirang-$(VERSION)-linux-*.tar.gz; \
	(cd dist && sha256sum -c SHA256SUMS)

contract-check:
	mkdir -p .data/contracts
	$(PROTOC) -I api/proto --include_imports \
		--descriptor_set_out=.data/contracts/xirang-v1.pb \
		api/proto/xirang/v1/agent.proto

web-install:
	$(NPM) --prefix web ci

web-build:
	$(NPM) --prefix web run build
	find web/dist -type d -exec chmod 0755 {} +
	find web/dist -type f -exec chmod 0644 {} +
