# MySync Makefile — POSIX shell (Linux/macOS; on Windows use Git Bash or
# WSL for make targets, or run-server.ps1 to start the server).
#
# Versions are managed separately (semver x.y.z each):
#   extension: extension/package.json (npm run version:sync writes it
#              into the manifests + lockfile), released by ext-vX.Y.Z tags
#   server:    released by server-vX.Y.Z tags; the tag prefix is routing
#              only and never appears in the displayed version.
# See docs/RELEASING.md.

BINARY_NAME := mysync-server
SERVER_DIR := server
EXTENSION_DIR := extension
DIST_DIR := dist

ifeq ($(OS),Windows_NT)
    BINARY_EXT := .exe
else
    BINARY_EXT :=
endif

EXT_VERSION := $(shell node -p "require('./extension/package.json').version" 2>/dev/null || echo 0.0.0)
VERSION := $(shell v=$$(git describe --tags --match 'server-v*' --abbrev=0 2>/dev/null); if [ -n "$$v" ]; then echo "$${v#server-}"; else echo "v0.0.0-dev"; fi)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X mysync-server/internal/api.Version=$(VERSION) -X mysync-server/internal/api.Commit=$(COMMIT)
GO ?= go

.PHONY: help
help:
	@echo "MySync Build System (extension $(EXT_VERSION), server $(VERSION) $(COMMIT))"
	@echo ""
	@echo "  make build             server + extension (chrome+firefox)"
	@echo "  make server            Go server binary (CGO_ENABLED=0)"
	@echo "  make server-all        cross-compile server for release platforms"
	@echo "  make extension-package versioned Chrome+Firefox zips in dist/"
	@echo "  make extension-source  AMO source zip in dist/"
	@echo "  make test              Go tests + extension jest"
	@echo "  make lint              go vet + gofmt check + version check + addons-linter"
	@echo "  make docker            build Docker image"
	@echo "  make docker-run        docker compose up (127.0.0.1:8787)"
	@echo "  make clean             build artifacts only (never data/volumes)"
	@echo "  make release           test + packages + binaries + SHA256SUMS in dist/"

# --- Build -------------------------------------------------------------
.PHONY: build
build: server extension-chrome extension-firefox

.PHONY: server
server:
	cd $(SERVER_DIR) && CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY_NAME)$(BINARY_EXT) ./cmd

# Release platforms. modernc.org/sqlite is pure Go, so CGO_ENABLED=0
# cross-compiles everywhere with no C toolchain.
PLATFORMS := linux/amd64 linux/arm64 windows/amd64 darwin/amd64 darwin/arm64
.PHONY: server-all
server-all:
	@mkdir -p $(DIST_DIR)
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=""; [ "$$os" = windows ] && ext=.exe; \
		out=$(DIST_DIR)/$(BINARY_NAME)-$(VERSION)-$$os-$$arch$$ext; \
		echo "building $$out"; \
		(cd $(SERVER_DIR) && CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$$out ./cmd) || exit 1; \
	done

.PHONY: extension extension-chrome extension-firefox
extension: extension-chrome extension-firefox
extension-chrome:
	cd $(EXTENSION_DIR) && npm ci && npm run build:chrome
extension-firefox:
	cd $(EXTENSION_DIR) && npm ci && npm run build:firefox

# Versioned store zips. Chrome and Firefox build into separate
# dist-chrome/dist-firefox directories; each zip is verified to contain
# the right browser's manifest at the package.json version.
.PHONY: extension-package
extension-package: extension-chrome extension-firefox
	@mkdir -p $(DIST_DIR)
	rm -f $(DIST_DIR)/mysync-chrome-$(EXT_VERSION).zip $(DIST_DIR)/mysync-firefox-$(EXT_VERSION).zip
	cd $(EXTENSION_DIR)/dist-chrome && zip -qr ../../$(DIST_DIR)/mysync-chrome-$(EXT_VERSION).zip .
	cd $(EXTENSION_DIR)/dist-firefox && zip -qr ../../$(DIST_DIR)/mysync-firefox-$(EXT_VERSION).zip .
	@unzip -p $(DIST_DIR)/mysync-chrome-$(EXT_VERSION).zip manifest.json | grep -q '"service_worker"' || { echo "ERROR: chrome zip manifest is not the Chrome manifest"; exit 1; }
	@unzip -p $(DIST_DIR)/mysync-firefox-$(EXT_VERSION).zip manifest.json | grep -q '"gecko"' || { echo "ERROR: firefox zip manifest is not the Firefox manifest"; exit 1; }
	@unzip -p $(DIST_DIR)/mysync-chrome-$(EXT_VERSION).zip manifest.json | grep -q '"version": "$(EXT_VERSION)"' || { echo "ERROR: chrome zip version mismatch"; exit 1; }
	@unzip -p $(DIST_DIR)/mysync-firefox-$(EXT_VERSION).zip manifest.json | grep -q '"version": "$(EXT_VERSION)"' || { echo "ERROR: firefox zip version mismatch"; exit 1; }
	@echo "Packaged dist/mysync-chrome-$(EXT_VERSION).zip and dist/mysync-firefox-$(EXT_VERSION).zip (manifests verified)"

# AMO requires source for minified submissions.
.PHONY: extension-source
extension-source:
	@mkdir -p $(DIST_DIR)
	@rm -f $(DIST_DIR)/mysync-source-$(EXT_VERSION).zip
	zip -qr $(DIST_DIR)/mysync-source-$(EXT_VERSION).zip \
		docs/BUILDING.md LICENSE THIRD-PARTY-LICENSES.txt \
		extension/src extension/shared extension/icons extension/scripts \
		extension/manifest.json extension/manifest.chrome.json extension/manifest.firefox.json \
		extension/package.json extension/package-lock.json extension/webpack.config.js \
		-x 'extension/node_modules/*' 'extension/dist-chrome/*' 'extension/dist-firefox/*'
	@echo "Packaged dist/mysync-source-$(EXT_VERSION).zip"

# --- Test / lint ---------------------------------------------------------
.PHONY: test test-server test-extension
test: test-server test-extension
test-server:
	cd $(SERVER_DIR) && $(GO) test ./...
test-extension:
	cd $(EXTENSION_DIR) && npm ci && npm test

.PHONY: lint lint-server lint-extension format
lint: lint-server lint-extension
lint-server:
	cd $(SERVER_DIR) && $(GO) vet ./...
	@test -z "$$(cd $(SERVER_DIR) && gofmt -l .)" || { echo "gofmt drift:"; cd $(SERVER_DIR) && gofmt -l .; exit 1; }
lint-extension:
	cd $(EXTENSION_DIR) && npm ci && npm run version:check && npm run build:firefox && npx addons-linter dist-firefox
format:
	cd $(SERVER_DIR) && gofmt -w .

# --- Dev / Docker --------------------------------------------------------
.PHONY: dev dev-server
dev: dev-server
dev-server:
	cd $(SERVER_DIR) && $(GO) run ./cmd

.PHONY: docker docker-run docker-stop docker-logs
docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t mysync-server:$(VERSION) ./$(SERVER_DIR)
	docker tag mysync-server:$(VERSION) mysync-server:latest
docker-run:
	VERSION=$(VERSION) COMMIT=$(COMMIT) docker compose up -d --build
docker-stop:
	docker compose down
docker-logs:
	docker compose logs -f

# --- Database ------------------------------------------------------------
.PHONY: db-migrate db-backup db-reset
db-migrate:
	cd $(SERVER_DIR) && $(GO) run ./cmd migrate up
db-backup:
	cd $(SERVER_DIR) && $(GO) run ./cmd backup
db-reset:
	@echo "This DELETES the local database at $(SERVER_DIR)/data/mysync.db"
	@printf "Type 'yes' to continue: "; read ans; [ "$$ans" = yes ] || { echo Aborted; exit 1; }
	rm -f $(SERVER_DIR)/data/mysync.db $(SERVER_DIR)/data/mysync.db-wal $(SERVER_DIR)/data/mysync.db-shm
	$(MAKE) db-migrate

# --- Clean (never data by default) ---------------------------------------
.PHONY: clean clean-server clean-extension clean-data clean-docker clean-docker-volumes
clean: clean-server clean-extension
	rm -rf $(DIST_DIR)
clean-server:
	rm -f $(SERVER_DIR)/$(BINARY_NAME) $(SERVER_DIR)/$(BINARY_NAME).exe
clean-extension:
	rm -rf $(EXTENSION_DIR)/dist-chrome $(EXTENSION_DIR)/dist-firefox $(EXTENSION_DIR)/dist
# Explicit danger targets: data and volumes only on request + confirmation.
clean-data:
	@echo "This DELETES $(SERVER_DIR)/data (the local database)."
	@printf "Type 'yes' to continue: "; read ans; [ "$$ans" = yes ] || { echo Aborted; exit 1; }
	rm -rf $(SERVER_DIR)/data
clean-docker:
	docker compose down --remove-orphans || true
clean-docker-volumes:
	@echo "This DELETES the mysync-data Docker volume (the production database)."
	@printf "Type 'yes' to continue: "; read ans; [ "$$ans" = yes ] || { echo Aborted; exit 1; }
	docker compose down -v --remove-orphans

# --- Deps / secrets / release --------------------------------------------
.PHONY: deps deps-server deps-extension generate-secrets release version ci
deps: deps-server deps-extension
deps-server:
	cd $(SERVER_DIR) && $(GO) mod download
deps-extension:
	cd $(EXTENSION_DIR) && npm ci
generate-secrets:
	@test ! -e .env.secrets || { echo ".env.secrets already exists; refusing to overwrite"; exit 1; }
	@printf 'JWT_SECRET=%s\n' "$$(openssl rand -hex 32)" > .env.secrets
	@chmod 600 .env.secrets
	@echo "Wrote .env.secrets (gitignored). Copy JWT_SECRET into your .env."
release: test extension-package extension-source server-all
	cd $(DIST_DIR) && sha256sum mysync-* > SHA256SUMS && cat SHA256SUMS
	@echo "Release $(VERSION) artifacts in $(DIST_DIR)/"
version:
	@echo $(VERSION)
ci: lint test extension-package

.PHONY: health-check metrics
health-check:
	curl -f http://localhost:8787/healthz
metrics:
	curl -f http://localhost:8787/metrics
