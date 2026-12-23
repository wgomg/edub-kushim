CURDIR        ?= $(abspath .)
BUILD_DIR     := $(CURDIR)/build
BINARY        := ./dev/bin/kushim
EDUB_BINARY   := ./dev/bin/edub
TESS_INCLUDE  := $(BUILD_DIR)/tesseract/local/include
TESS_LIB      := $(BUILD_DIR)/tesseract/local/lib64
LEP_LIB       := $(BUILD_DIR)/leptonica/local/lib64
MUPDF_DIR     := $(BUILD_DIR)/mupdf
MUPDF_LIB     := $(MUPDF_DIR)/local/lib
LIBNG_VER     := 1.6.59
LIBNG_SHA256  := 86a3e4b501f7f50e392c4e456ea158893e9a595b1c63eb88c7bb9f6cf8772dad
TESS_TAG      := 5.5.4
LEP_COMMIT    := 6edccb242f5b80ffd277fcfc6f966ddf97972ef6
MUPDF_VER     := 1.28.6
TOKENIZERS_DIR := $(BUILD_DIR)/tokenizers
TOKENIZERS_ARCH ?= amd64
TOKENIZERS_SHA256_amd64 := 72556cdca798dd4ea7cdaba308e5f0d68a8cb93b67c96edf485b7a0edd7b07f4
TOKENIZERS_SHA256_arm64 := e96545ad05930c26f51f63d932ee6d3bbd32bbed149e102c5290d587a2293067
KNOWN_NVM_DIRS := $(HOME)/.nvm $(HOME)/.config/nvm
NVM_DIR       := $(firstword $(wildcard $(KNOWN_NVM_DIRS)))

export CGO_ENABLED  := 1
export CGO_CPPFLAGS := -I$(TESS_INCLUDE) -I$(BUILD_DIR)/leptonica/local/include -I$(BUILD_DIR)/libpng/local/include
export CGO_LDFLAGS  := -L$(TOKENIZERS_DIR)

# Pin every go invocation to the toolchain version declared in go.mod, the exact version actions/setup-go
# installs in CI and release via go-version-file: GOTOOLCHAIN=auto only ever switches up, so a newer local
# toolchain would otherwise compile and test against a stdlib that CI never sees.
GO_MOD_VERSION := $(word 2,$(shell grep '^go ' go.mod))
export GOTOOLCHAIN := go$(GO_MOD_VERSION)

BUILD_COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE   := $(shell date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo "unknown")
LDFLAGS      := -s -w -X github.com/wgomg/edub-kushim/internal/version.Commit=$(BUILD_COMMIT) -X github.com/wgomg/edub-kushim/internal/version.Date=$(BUILD_DATE)

.PHONY: build build-deps web-build stage-web stage-web-artifact clean run consume build-musl-image build-musl build-mupdf-force compose-up compose-down compose-quickstart compose-quickstart-down

web-build:
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web && npm ci && npm audit fix || true && npm run build
	rm -rf internal/static/build
	cp -r web/build internal/static/build

wizard-build:
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web-wizard && npm ci && npm audit fix || true && npm run build
	rm -rf internal/api/wizard/static
	cp -r web-wizard/build internal/api/wizard/static

# The SPA builds live in gitignored dirs that Go embeds via //go:embed,
# so they must be staged before any go build/test. Used by CI after npm builds.
stage-web:
	rm -rf internal/static/build internal/api/wizard/static
	mkdir -p internal/static internal/api/wizard
	cp -r web/build internal/static/build
	cp -r web-wizard/build internal/api/wizard/static

# Same as stage-web, but from the uploaded web-assets artifact (layout:
# <dir>/static/build, <dir>/api/wizard/static), e.g. actions/download-artifact.
WEB_ASSETS_DIR ?= web-assets
stage-web-artifact:
	rm -rf internal/static/build internal/api/wizard/static
	mkdir -p internal/static internal/api/wizard
	cp -r $(WEB_ASSETS_DIR)/static/build internal/static/build
	cp -r $(WEB_ASSETS_DIR)/api/wizard/static internal/api/wizard/static

build:
	go build -tags "XLA,ORT" -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/kushim/main.go
	CGO_ENABLED=0 go build -tags "XLA,ORT" -ldflags="$(LDFLAGS)" -o $(EDUB_BINARY) ./cmd/edub

build-glibc:
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-glibc-builder \
		make build \
			BINARY=$(BINARY) \
			EDUB_BINARY=$(EDUB_BINARY)

build-musl: web-build
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-musl-builder \
		make build \
			BINARY=$(BINARY) \
			EDUB_BINARY=$(EDUB_BINARY)

build-deps: build-libpng build-leptonica build-tesseract build-mupdf download-tokenizers

build-deps-musl: build-libpng build-leptonica build-tesseract build-mupdf build-tokenizers

build-musl-image:
	podman build -t kushim-musl-builder -f Containerfile.musl .

build-glibc-image:
	podman build -t kushim-glibc-builder -f Containerfile.glibc .

build-tools-image:
	podman build -t localhost/edub-kushim:latest -f Containerfile.full .

build-musl-deps:
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-musl-builder \
		make build-deps-musl \
			BINARY=$(BINARY) \
			EDUB_BINARY=$(EDUB_BINARY)

build-glibc-deps:
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-glibc-builder \
		make build-deps \
			BINARY=$(BINARY) \
			EDUB_BINARY=$(EDUB_BINARY)

build-libpng:
	@if [ ! -d $(BUILD_DIR)/libpng ]; then \
		echo "Downloading libpng $(LIBNG_VER)..."; \
		mkdir -p $(BUILD_DIR); \
		curl -Ls -o $(BUILD_DIR)/libpng-$(LIBNG_VER).tar.gz \
			https://download.sourceforge.net/libpng/libpng-$(LIBNG_VER).tar.gz; \
		echo "$(LIBNG_SHA256)  $(BUILD_DIR)/libpng-$(LIBNG_VER).tar.gz" | sha256sum -c - || exit 1; \
		tar xzf $(BUILD_DIR)/libpng-$(LIBNG_VER).tar.gz -C $(BUILD_DIR); \
		rm $(BUILD_DIR)/libpng-$(LIBNG_VER).tar.gz; \
		mv $(BUILD_DIR)/libpng-$(LIBNG_VER) $(BUILD_DIR)/libpng; \
	fi
	cd $(BUILD_DIR)/libpng && rm -rf local/ .libs/ libpng16.la && \
		./configure --disable-shared --enable-static --prefix=$(BUILD_DIR)/libpng/local \
			--libdir=$(BUILD_DIR)/libpng/local/lib64 && \
		make -j$(shell nproc) && make install

build-leptonica:
	@if [ ! -d $(BUILD_DIR)/leptonica ]; then \
		echo "Cloning leptonica..."; \
		git clone https://github.com/DanBloomberg/leptonica.git $(BUILD_DIR)/leptonica; \
		cd $(BUILD_DIR)/leptonica && git checkout $(LEP_COMMIT); \
	fi
	cd $(BUILD_DIR)/leptonica && rm -rf local/ && ./autogen.sh && \
		CPPFLAGS="-I$(BUILD_DIR)/libpng/local/include" \
		LDFLAGS="-L$(BUILD_DIR)/libpng/local/lib64" \
		./configure --disable-shared --enable-static --prefix=$(BUILD_DIR)/leptonica/local \
			--libdir=$(BUILD_DIR)/leptonica/local/lib64 \
			--without-libtiff --without-libwebp --without-libopenjpeg \
			--without-giflib --without-jpeg --disable-programs && \
		make -j$(shell nproc) && make install

build-tesseract:
	@if [ ! -d $(BUILD_DIR)/tesseract ]; then \
		echo "Cloning tesseract $(TESS_TAG)..."; \
		git clone --depth 1 --branch $(TESS_TAG) https://github.com/tesseract-ocr/tesseract.git $(BUILD_DIR)/tesseract; \
	fi
	cd $(BUILD_DIR)/tesseract && rm -rf local/ && make clean 2>/dev/null; ./autogen.sh && \
		CPPFLAGS="-I$(BUILD_DIR)/libpng/local/include" \
		LDFLAGS="-L$(BUILD_DIR)/libpng/local/lib64" \
		PKG_CONFIG_PATH="$(BUILD_DIR)/leptonica/local/lib64/pkgconfig:$(BUILD_DIR)/libpng/local/lib64/pkgconfig" \
		./configure --disable-shared --enable-static --prefix=$(BUILD_DIR)/tesseract/local \
			--libdir=$(BUILD_DIR)/tesseract/local/lib64 \
			--with-extra-libraries=$(BUILD_DIR)/leptonica/local/lib64 \
			--with-extra-includes=$(BUILD_DIR)/leptonica/local/include \
			--with-curl=no --with-archive=no --disable-openmp --disable-legacy --disable-graphics && \
		make -j$(shell nproc) && make install

build-mupdf-force:
	rm -rf $(MUPDF_DIR)
	$(MAKE) build-mupdf

build-mupdf:
	@if [ ! -d $(MUPDF_DIR) ]; then \
		echo "Cloning MuPDF $(MUPDF_VER)..."; \
		git clone --depth 1 --branch $(MUPDF_VER) https://github.com/ArtifexSoftware/mupdf.git $(MUPDF_DIR); \
		cd $(MUPDF_DIR) && git submodule update --init --depth 1; \
	fi
	cd $(MUPDF_DIR) && rm -rf local/ && \
		make prefix=$(MUPDF_DIR)/local HAVE_X11=no HAVE_GLUT=no shared=no libs install

download-tokenizers:
	@if [ ! -f $(TOKENIZERS_DIR)/libtokenizers.a ]; then \
		echo "Downloading libtokenizers.a ($(TOKENIZERS_ARCH))..."; \
		mkdir -p $(TOKENIZERS_DIR); \
		curl -sL https://github.com/daulet/tokenizers/releases/latest/download/libtokenizers.linux-$(TOKENIZERS_ARCH).tar.gz \
			-o $(TOKENIZERS_DIR)/libtokenizers.tar.gz; \
		echo "$(TOKENIZERS_SHA256_$(TOKENIZERS_ARCH))  $(TOKENIZERS_DIR)/libtokenizers.tar.gz" | sha256sum -c - || exit 1; \
		tar xzf $(TOKENIZERS_DIR)/libtokenizers.tar.gz -C $(TOKENIZERS_DIR); \
		rm $(TOKENIZERS_DIR)/libtokenizers.tar.gz; \
		echo "Downloaded libtokenizers.a to $(TOKENIZERS_DIR)"; \
	fi

build-tokenizers:
	@if [ ! -f $(TOKENIZERS_DIR)/libtokenizers.a ]; then \
		echo "Cloning and building tokenizers from source for musl..."; \
		git clone --depth 1 https://github.com/daulet/tokenizers.git $(TOKENIZERS_DIR)/src; \
		cd $(TOKENIZERS_DIR)/src && \
			cargo build --release -p tokenizers-ffi; \
		cp $(TOKENIZERS_DIR)/src/target/release/libtokenizers_ffi.a $(TOKENIZERS_DIR)/libtokenizers.a; \
		echo "Built musl-compatible libtokenizers.a"; \
	fi

compose-up:
	docker compose up --build

compose-down:
	docker compose down

compose-quickstart:
	docker compose -f docker-compose.yml -f docker-compose.quickstart.yml up --build

compose-quickstart-down:
	docker compose -f docker-compose.yml -f docker-compose.quickstart.yml down

# check runs the static checks in order: go fix rewrites outdated patterns,
# go vet verifies every package, and revive enforces the doc-comment policy
# from revive.toml, which must reach zero findings (revive must be on PATH).
.PHONY: check
check:
	go fix -tags "XLA,ORT" ./...
	go vet -tags "XLA,ORT" ./...
	revive -config revive.toml -set_exit_status ./...

# check-web runs the static checks for both SPAs (prettier --write via
# npm run format, then prettier --check + eslint via npm run lint). This is
# the web equivalent of make check: no tests, no build. nvm use must run
# before the cd: nvm reads .nvmrc from the cwd it starts in, so running it
# later from inside web/ or web-wizard/ would miss the root .nvmrc and keep
# the shell's default node version instead.
.PHONY: check-web
check-web:
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web && npm run format && npm run lint
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web-wizard && npm run format && npm run lint

.PHONY: vuln
vuln:
	CGO_ENABLED=0 govulncheck -tags "XLA,ORT" \
		$(shell go list ./... | grep -v -E '/(cmd/kushim|internal/ops/cli|internal/ops/queue)$$|/node_modules/')

.PHONY: vuln-cgo
vuln-cgo:
	govulncheck -tags "XLA,ORT" ./...

# ── Testing ──────────────────────────────────────────────────────────
# test-short runs all tests that don't require CGo (Tesseract, MuPDF).
# These are safe for any environment and cover ~95% of the codebase.
.PHONY: test-short test test-verbose

# Packages whose tests run in the DB-less CGO_ENABLED=0 tier; database tests inside them skip only when
# TEST_DATABASE_URL is unset, because the database test helpers skip on the missing variable.
TEST_PKGS := \
	./internal/llm/ \
	./internal/config/ \
	./internal/tools/ \
	./internal/tools/textreducer/ \
	./internal/log/ \
	./internal/textnorm/ \
	./internal/matcher/ \
	./internal/documents/mime/ \
	./internal/documents/storage/ \
	./internal/documents/converter/ \
	./internal/documents/pdfoptimizer/ \
	./internal/documents/dupscan/ \
	./internal/documents/normalizer/ \
	./internal/auth/ \
	./internal/api/ \
	./internal/api/wizard/ \
	./cmd/apidocs/ \
	./internal/llm/analyzer/ \
	./internal/llm/autofill/ \
	./internal/errs/ \
	./internal/task/ \
	./internal/backup/ \
	./internal/types/ \
	./internal/tags/ \
	./internal/ops/flags/ \
	./internal/ops/container/ \
	./internal/ops/tagmaintenance/ \
	./internal/service/ \
	./internal/search/ \
	./internal/database/ \
	./internal/documents/consumption/ \
	./internal/ops/consume/ \
	./internal/ops/setup/ \
	./internal/ops/configtask/ \
	./internal/ops/dispatch/ \
	./internal/enrichment/ \
	./internal/tags/admission/ \
	./internal/tags/reconcile/ \
	./internal/api/handlers/ \
	./internal/tags/curation/

test-short:
	CGO_ENABLED=0 go test -tags "XLA,ORT" -count=1 -timeout 60s $(TEST_PKGS)

# Default test target (same as test-short for now).
test: test-short

# Verbose output, useful during development.
test-verbose:
	CGO_ENABLED=0 go test -tags "XLA,ORT" -count=1 -v -timeout 60s $(TEST_PKGS)

# Database-dependent tests (requires PostgreSQL 16+ via TEST_DATABASE_URL). Tests that need psql use
# database.runtime=podman in their config and exec into the edub-test-pg test container, so no local
# psql install is needed.
.PHONY: test-db

TEST_DB_PKGS := \
	./internal/database/ \
	./internal/kb/ \
	./internal/search/ \
	./internal/task/ \
	./internal/service/ \
	./internal/tags/ \
	./internal/tags/curation/ \
	./internal/tools/textreducer/ \
	./internal/api/handlers/ \
	./internal/ops/dispatch/ \
	./internal/documents/consumption/ \
	./internal/documents/dupscan/ \
	./internal/ops/configtask/

test-db:
	$(if $(TEST_DATABASE_URL),,$(error TEST_DATABASE_URL is not set; this target requires a reachable PostgreSQL))
	CGO_ENABLED=0 go test -tags "XLA,ORT" -count=1 -timeout 120s $(TEST_DB_PKGS)

# Backup tests also require PostgreSQL via TEST_DATABASE_URL.
.PHONY: test-backup

test-backup:
	$(if $(TEST_DATABASE_URL),,$(error TEST_DATABASE_URL is not set; this target requires a reachable PostgreSQL))
	CGO_ENABLED=0 go test -tags "XLA,ORT" -count=1 -timeout 120s ./internal/backup/

# Consumption + queue + tag passes with CGo + DB — requires make build-deps + TEST_DATABASE_URL.
.PHONY: test-cgo-db

TEST_CGO_DB_PKGS := \
	./internal/documents/consumption/ \
	./internal/ops/cli/ \
	./internal/ops/container/ \
	./internal/ops/dispatch/ \
	./internal/ops/queue/ \
	./internal/enrichment/ \
	./internal/matcher/ \
	./internal/service/ \
	./internal/tags/ \
	./internal/tags/admission/ \
	./internal/tags/curation/ \
	./internal/tags/reconcile/ \
	./internal/api/handlers/

test-cgo-db:
	$(if $(TEST_DATABASE_URL),,$(error TEST_DATABASE_URL is not set; this target requires a reachable PostgreSQL))
	CGO_ENABLED=1 go test -tags "XLA,ORT" -count=1 -timeout 120s $(TEST_CGO_DB_PKGS)

# Single-package run for development. Filter with RUN, e.g.:
#   make test-one PKG=./internal/errs/ RUN=TestSleepAfterRequest
# CGo-gated packages need make test-cgo instead (CGO_ENABLED=0 here).
.PHONY: test-one

test-one:
	CGO_ENABLED=0 go test -tags "XLA,ORT" -count=1 -timeout 60s -v -run "$(RUN)" $(PKG)

# Web UI tests (vitest, unit + components) — no database or CGo needed.
# nvm use must run before the cd: nvm reads .nvmrc from the cwd it starts in, so running it later from
# inside web/ would miss the root .nvmrc and keep the shell's default node version instead.
.PHONY: test-web
test-web:
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web && npm run test

# Web UI E2E smokes against the static build with a mocked API.
# Requires `npx playwright install chromium` once (see AGENTS.md).
.PHONY: test-web-e2e
test-web-e2e:
	. "$(NVM_DIR)/nvm.sh" && nvm use && cd web && npm run test:e2e

# CGo-dependent tests (requires C toolchain + built C libraries on host,
# or run via test-cgo-glibc / test-cgo-musl in the container images).
.PHONY: test-cgo test-cgo-glibc test-cgo-musl

TEST_CGO_PKGS := \
	./internal/cgo/ \
	./internal/documents/converter/ \
	./internal/documents/normalizer/ \
	./internal/documents/ocr/ \
	./internal/documents/textextractor/ \
	./internal/documents/thumbnail/ \
	./internal/matcher/ \
	./internal/tools/ \
	./internal/api/ \
	./internal/api/wizard/ \
	./internal/ops/container/ \
	./internal/ops/cli/ \
	./internal/ops/consume/ \
	./internal/ops/queue/ \
	./internal/ops/setup/ \
	./internal/ops/tagmaintenance/ \
	./internal/enrichment/ \
	./internal/tags/ \
	./internal/tags/admission/ \
	./internal/tags/reconcile/ \
	./internal/service/ \
	./internal/api/handlers/ \
	./internal/tags/curation/ \
	./internal/documents/consumption/ \
	./internal/ops/dispatch/ \
	./internal/search/

test-cgo:
	CGO_ENABLED=1 go test -tags "XLA,ORT" -count=1 -timeout 120s $(TEST_CGO_PKGS)

test-cgo-glibc:
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-glibc-builder \
		make test-cgo

test-cgo-musl:
	podman run --rm \
		-v $(CURDIR):/workspace:Z \
		-v $(HOME)/go/pkg/mod:/go/pkg/mod:Z \
		-w /workspace \
		--network host \
		-e GOMODCACHE=/go/pkg/mod \
		-e CGO_ENABLED=1 \
		kushim-musl-builder \
		make test-cgo

# ── Documentation ─────────────────────────────────────────────────────
# docs-tree regenerates docs/project-tree.md from the tracked directory set;
# the curated one-line descriptions live in the generator script itself.
.PHONY: docs-tree
docs-tree:
	./scripts/generate-project-tree.sh

# ── API documentation ─────────────────────────────────────────────────
# The OpenAPI spec is derived from the code by apispec (static analysis, no annotations) and embedded
# by edub; docs/api.md is rendered from that spec. Both artifacts are committed, and the check target
# fails when they drift from source. apispec must be on PATH: the version is pinned where CI installs it.
EDUB_VERSION := $(shell awk '/^var Version/ {gsub(/"/, "", $$4); print $$4}' internal/version/version.go)

.PHONY: api-spec api-docs api-spec-check
api-spec:
	CGO_ENABLED=0 apispec --dir . --config apispec.yaml --api-version $(EDUB_VERSION) \
		-o internal/api/spec/openapi.yaml

api-docs:
	go run -tags "XLA,ORT" ./cmd/apidocs --spec internal/api/spec/openapi.yaml --out docs/api.md

api-spec-check: api-spec api-docs
	git diff --exit-code -- internal/api/spec/openapi.yaml docs/api.md
