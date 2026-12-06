BINARY := ratbox
VERSION ?= 0.6.22-dev

build:
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/$(BINARY) ./cmd/ratbox

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

.PHONY: build test vet fmt
