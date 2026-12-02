# 构建与本地开发。go 可执行文件默认不在 PATH 时用 GO 变量覆盖：
#   make build GO=~/development/go/bin/go
GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
BIN     := bin/gateway

.PHONY: build test vet fmt run docker clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/gateway

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w .

run:
	$(GO) run ./cmd/gateway

docker:
	docker build --build-arg VERSION=$(VERSION) -t musicdl-gateway:$(VERSION) .

clean:
	rm -rf bin
