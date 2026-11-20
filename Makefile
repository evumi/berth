export GOTOOLCHAIN := auto
GOBIN_DIR := $(shell GOTOOLCHAIN=local go env GOBIN)

VERSION ?= dev

.PHONY: proto build build-cli test test-cli test-docker web lint dev-up dev-down docs-data

proto:
	PATH="$(GOBIN_DIR):$$PATH" protoc -I proto \
	  --go_out=. --go_opt=module=github.com/evumi/berth \
	  --go-grpc_out=. --go-grpc_opt=module=github.com/evumi/berth \
	  proto/agent/v1/agent.proto

web: docs-data
	cd sdk/js-berth && pnpm install --frozen-lockfile
	cd web && pnpm install --frozen-lockfile && pnpm build
	rm -rf internal/panel/webui/dist && mkdir -p internal/panel/webui/dist && cp -r web/dist/client/. internal/panel/webui/dist/ && touch internal/panel/webui/dist/.keep

build: build-cli
	go build -o bin/berth-panel ./cmd/berth-panel
	go build -o bin/berth-agent ./cmd/berth-agent

build-cli:
	cd cli && go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o ../bin/berth ./cmd/berth

test: test-cli
	go test ./...

test-cli:
	cd cli && CGO_ENABLED=1 go test -race -vet=all -count=1 ./...

test-docker:
	go test -tags docker ./...

# Data for the /docs pages (command table, guides, Markdown twins, llms.txt) into web/public.
# `make web` runs it; run it yourself before `pnpm dev` so the docs routes have data.
docs-data:
	cd docsgen && go run ./cmd/docsgen -out ../web/public

lint:
	go vet ./...
	cd cli && go vet ./...

dev-up:
	./deploy/dev/traefik.sh

dev-down:
	docker rm -f berth-dev-traefik
