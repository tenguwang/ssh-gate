APP := ssh-gate
VERSION ?= v1.1.0
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
BUILD_TIME := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
PKG_VER := ssh-gate/internal/version
LDFLAGS := -s -w -X $(PKG_VER).Version=$(VERSION) -X $(PKG_VER).Commit=$(COMMIT) -X $(PKG_VER).BuildTime=$(BUILD_TIME)

.PHONY: all build build-mac build-linux build-linux-arm64 test vet clean

all: vet test build build-linux

vet:
	go vet ./...

test:
	go test -v -race ./...

build:
	mkdir -p bin
	go build -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/ssh-gate

build-mac:
	mkdir -p bin
	GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/$(APP)-darwin-arm64 ./cmd/ssh-gate

build-linux:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/$(APP)-linux-amd64 ./cmd/ssh-gate

build-linux-arm64:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/$(APP)-linux-arm64 ./cmd/ssh-gate

clean:
	rm -rf bin
