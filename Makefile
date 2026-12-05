PKG     := github.com/PalMeany/netkitty-lg
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOFLAGS := -trimpath
LDHUB   := -s -w -X main.Version=$(VERSION)
LDAGENT := -s -w -X main.Version=$(VERSION)

.PHONY: all build hub agent cross dist test vet fmt clean run

all: build

build: hub agent

hub:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDHUB)' -o bin/lg-hub ./cmd/lg-hub

agent:
	CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDAGENT)' -o bin/lg-agent ./cmd/lg-agent

# Static agents for tested VPSes + hub for the server, with checksums.
cross:
	mkdir -p dist/dl
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDAGENT)' -o dist/dl/lg-agent-linux-amd64 ./cmd/lg-agent
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDAGENT)' -o dist/dl/lg-agent-linux-arm64 ./cmd/lg-agent
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDHUB)' -o dist/lg-hub-linux-amd64 ./cmd/lg-hub
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build $(GOFLAGS) -ldflags '$(LDHUB)' -o dist/lg-hub-linux-arm64 ./cmd/lg-hub
	cd dist/dl && (sha256sum lg-agent-linux-* 2>/dev/null || shasum -a 256 lg-agent-linux-*) > SHA256SUMS

dist: cross

test:
	go test ./...

vet:
	go vet ./...
	GOOS=linux GOARCH=amd64 go vet ./...
	GOOS=linux GOARCH=arm64 go vet ./...

fmt:
	gofmt -w cmd internal web

# local dev: hub on :8088 with a throwaway DB
run: hub
	ADMIN_TOKEN=dev-admin-token-0123456789 ./bin/lg-hub -listen 127.0.0.1:8088 -db /tmp/lg-hub-dev.db -public-url http://127.0.0.1:8088 -dl-dir dist/dl

clean:
	rm -rf bin dist
