VERSION ?= $(shell git describe --tags --match 'v*' --always --dirty)
# CI adds -race, which needs a C compiler.
TEST_FLAGS ?=

.PHONY: build test test-integration lint fmt

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/lgta .

test:
	go test -timeout 2m $(TEST_FLAGS) ./...

# Tests that need Docker or the network.
test-integration:
	go test $(TEST_FLAGS) -tags integration ./...

lint:
	golangci-lint run

fmt:
	golangci-lint fmt
