VERSION ?= dev
BUILD_FLAGS = -trimpath -ldflags "-s -w -X main.version=$(VERSION)"

.PHONY: help fmt fmt-check vet lint test check build-local build-linux-amd64 build-linux-arm64 build
.PHONY: build-windows-amd64 build-windows-arm64

help:
	@printf '%s\n' \
	  'make fmt        Format Go sources' \
	  'make fmt-check  Check gofmt and goimports' \
	  'make vet        Run go vet locally and for Linux and Windows (amd64 and arm64)' \
	  'make lint       Run golangci-lint locally and for Linux and Windows (amd64 and arm64)' \
	  'make test       Run Go tests with the race detector (ARGS to pass extra flags)' \
	  'make check      Run all checks' \
	  'make build      Build local, Linux amd64, and Linux arm64 binaries (VERSION to set the build version)' \
	  'make build-local / build-linux-amd64 / build-linux-arm64      Build a single target' \
	  'make build-windows-amd64 / build-windows-arm64              Build a Windows .exe'

fmt:
	gofmt -w cmd internal
	golangci-lint fmt ./cmd/... ./internal/...

fmt-check:
	@files=$$(gofmt -l cmd internal) && if [ -n "$$files" ]; then printf '%s\n' "$$files"; exit 1; fi
	@diff=$$(golangci-lint fmt --diff ./cmd/... ./internal/...) && if [ -n "$$diff" ]; then printf '%s\n' "$$diff"; exit 1; fi

vet:
	go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...
	GOOS=windows GOARCH=amd64 go vet ./...
	GOOS=windows GOARCH=arm64 go vet ./...

lint:
	golangci-lint run ./... --config .golangci.yml
	GOOS=linux GOARCH=amd64 golangci-lint run ./... --config .golangci.yml
	GOOS=linux GOARCH=arm64 golangci-lint run ./... --config .golangci.yml
	GOOS=windows GOARCH=amd64 golangci-lint run ./... --config .golangci.yml
	GOOS=windows GOARCH=arm64 golangci-lint run ./... --config .golangci.yml

test:
	go test -race $(ARGS) ./...

check: fmt-check vet lint test

build-local:
	CGO_ENABLED=0 go build $(BUILD_FLAGS) -o bin/runpiper ./cmd/runpiper

build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(BUILD_FLAGS) -o bin/runpiper-linux-amd64 ./cmd/runpiper

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(BUILD_FLAGS) -o bin/runpiper-linux-arm64 ./cmd/runpiper

build-windows-amd64:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build $(BUILD_FLAGS) -o bin/runpiper-windows-amd64.exe ./cmd/runpiper

build-windows-arm64:
	CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build $(BUILD_FLAGS) -o bin/runpiper-windows-arm64.exe ./cmd/runpiper

build: build-local build-linux-amd64 build-linux-arm64
