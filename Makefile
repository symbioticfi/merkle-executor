SHELL := bash
.DEFAULT_GOAL := help
export GOTOOLCHAIN := go1.27.4
PKG := github.com/symbioticfi/merkle-executor
VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.Commit=$(COMMIT) -X $(PKG)/internal/version.Date=$(DATE)
GOLANGCI_LINT_VERSION := v2.15.0
.PHONY: help build test integration vet lint format generate tidy check tools
help:
	@echo 'build test integration vet lint format generate tidy check'
build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/merkle-executor ./cmd/merkle-executor
test:
	go test -race -cover ./...
integration:
	$(MAKE) -C sdk integration
	MERKLE_ANVIL_TEST=1 go test -tags=integration ./cmd/merkle-executor -run TestAnvil -count=1 -v
vet:
	go vet ./...
lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run
format:
	gofmt -s -w cmd internal sdk
tools:
	$(MAKE) -C sdk tools
generate:
	$(MAKE) -C sdk generate
tidy:
	go mod tidy
check: build test vet lint
	$(MAKE) -C sdk check
