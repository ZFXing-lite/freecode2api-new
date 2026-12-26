BINARY := bin/fc2api
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 1.0.0)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test test-race vet fmt run clean cross

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/fc2api
	@echo "built $(BINARY) ($(VERSION))"

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

run:
	go run ./cmd/fc2api

clean:
	rm -rf bin

cross:
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/fc2api-linux        ./cmd/fc2api
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/fc2api-linux-arm64  ./cmd/fc2api
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/fc2api.exe          ./cmd/fc2api
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/fc2api-darwin-arm64 ./cmd/fc2api
	@ls -lh bin
