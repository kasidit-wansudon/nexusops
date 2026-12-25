.PHONY: all build build-api build-runner build-proxy build-cli test test-coverage lint fmt vet vuln clean \
	run-api run-runner run-proxy frontend-install frontend-dev frontend-build frontend-lint frontend-test \
	docker-build docker-up docker-down docker-logs help

BINARY_DIR := bin
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
GOBUILD := go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)"
DOCKER_REGISTRY := ghcr.io/kasidit-wansudon/nexusops

all: build ## Build all binaries

build: build-api build-runner build-proxy build-cli ## Build all binaries

build-api: ## Build the API server
	$(GOBUILD) -o $(BINARY_DIR)/nexusops-api ./cmd/api

build-runner: ## Build the pipeline runner
	$(GOBUILD) -o $(BINARY_DIR)/nexusops-runner ./cmd/runner

build-proxy: ## Build the reverse proxy
	$(GOBUILD) -o $(BINARY_DIR)/nexusops-proxy ./cmd/proxy

build-cli: ## Build nexusctl
	$(GOBUILD) -o $(BINARY_DIR)/nexusctl ./cmd/cli

test: ## Run the Go tests (no Docker needed)
	go test -race ./...

test-coverage: ## Write coverage.html
	go test -race -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

lint: ## Run golangci-lint 2.x
	golangci-lint run ./...

fmt: ## Format the Go code
	gofmt -w cmd cli internal

vet: ## Run go vet
	go vet ./...

vuln: ## Look for known vulnerabilities
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

clean: ## Remove what was built
	rm -rf $(BINARY_DIR) coverage.out coverage.html

run-api: build-api ## Run the API server on :8080, data in ./data
	./$(BINARY_DIR)/nexusops-api

run-runner: build-runner ## Run the pipeline runner on :8081 (needs RUNNER_TOKEN)
	./$(BINARY_DIR)/nexusops-runner

run-proxy: build-proxy ## Run the proxy (needs PROXY_TOKEN)
	./$(BINARY_DIR)/nexusops-proxy

frontend-install: ## Install the packages of the dashboard
	cd frontend && npm ci

frontend-dev: ## Run the dashboard on :3000
	cd frontend && npm run dev

frontend-build: ## Build the dashboard
	cd frontend && npm run build

frontend-lint: ## Check the dashboard
	cd frontend && npm run lint && npm run type-check

frontend-test: ## Test the dashboard
	cd frontend && npm test

docker-build: ## Build all images
	for c in api runner proxy frontend; do \
		docker build -f deploy/docker/Dockerfile.$$c --build-arg VERSION=$(VERSION) -t $(DOCKER_REGISTRY)/$$c:$(VERSION) . || exit 1; \
	done

docker-up: ## Start NexusOps with Docker Compose
	docker compose up -d --build

docker-down: ## Stop NexusOps; deployed services go on running
	docker compose down

docker-logs: ## Show the output of NexusOps
	docker compose logs -f

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-18s %s\n", $$1, $$2}'
