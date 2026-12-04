export GOTOOLCHAIN := auto
GOBIN_DIR := $(shell GOTOOLCHAIN=local go env GOBIN)

VERSION ?= dev
BERTH_RELEASE_VERSION ?= $(VERSION)
DOCS_RELEASE_VERSION := $(if $(filter-out dev,$(VERSION)),$(VERSION),$(BERTH_RELEASE_VERSION))

.PHONY: proto build build-cli test test-cli test-docker test-postgres web lint dev-up dev-down docs-data

proto:
	PATH="$(GOBIN_DIR):$$PATH" protoc -I proto \
	  --go_out=. --go_opt=module=github.com/evumi/berth \
	  --go-grpc_out=. --go-grpc_opt=module=github.com/evumi/berth \
	  proto/agent/v1/agent.proto

web: docs-data
	cd sdk/js-berth && pnpm install --frozen-lockfile
	cd web && pnpm install --frozen-lockfile && BERTH_RELEASE_VERSION="$(DOCS_RELEASE_VERSION)" pnpm build
	rm -rf internal/panel/webui/dist && mkdir -p internal/panel/webui/dist && cp -r web/dist/client/. internal/panel/webui/dist/ && touch internal/panel/webui/dist/.keep

build: build-cli
	go build -o bin/berth-panel ./cmd/berth-panel
	go build -o bin/berth-agent ./cmd/berth-agent
	go build -o bin/berth-builder ./cmd/berth-builder

build-cli:
	cd cli && go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o ../bin/berth ./cmd/berth

test: test-cli
	go test ./...

test-cli:
	cd cli && CGO_ENABLED=1 go test -race -vet=all -count=1 ./...

test-docker:
	go test -tags docker ./...

# The store suite (every cross-tenant test included) and the PostgreSQL commands on a real
# PostgreSQL 16+ server: BERTH_TEST_PG_DSN=postgres://user@host:port/postgres?sslmode=disable make test-postgres
# The user needs CREATEDB; every test works in a throwaway database. docs/POSTGRES.md.
test-postgres:
	@test -n "$$BERTH_TEST_PG_DSN" || { echo "set BERTH_TEST_PG_DSN (docs/POSTGRES.md)"; exit 2; }
	go test -count=1 ./internal/panel/store/... ./cmd/berth-panel

# Data for the /docs pages (command table, guides, Markdown twins, llms.txt) into web/public.
# `make web` runs it; run it yourself before `pnpm dev` so the docs routes have data.
docs-data:
	cd docsgen && BERTH_RELEASE_VERSION="$(DOCS_RELEASE_VERSION)" go run ./cmd/docsgen -out ../web/public -version "$(DOCS_RELEASE_VERSION)"

lint:
	go vet ./...
	cd cli && go vet ./...

dev-up:
	./deploy/dev/traefik.sh

dev-down:
	docker rm -f berth-dev-traefik
