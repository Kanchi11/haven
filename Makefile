VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/Kanchi11/haven/internal/version.Version=$(VERSION)

.PHONY: all fmt check test build run-router up down clean

all: check test build

fmt:
	gofmt -w .

check:
	@test -z "$$(gofmt -l .)" || (echo "Run 'make fmt'"; gofmt -l .; exit 1)
	go vet ./...

test:
	go test -race -count=1 ./...

build:
	go build -ldflags "$(LDFLAGS)" -o bin/haven ./cmd/haven
	go build -ldflags "$(LDFLAGS)" -o bin/router ./cmd/router

run-router: build
	./bin/router --route notes.localhost=http://127.0.0.1:9001

up:
	docker compose up --build

down:
	docker compose down

clean:
	rm -rf bin
