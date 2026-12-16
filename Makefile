VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/Kanchi11/haven/internal/version.Version=$(VERSION)

.PHONY: all fmt check test build run-router dev up down clean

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
	go build -ldflags "$(LDFLAGS)" -o bin/havend ./cmd/havend

run-router: build
	./bin/router --route notes.localhost=http://127.0.0.1:9001

# Run the whole platform locally: control plane and router. Ctrl-C stops both
# (and every app). Then, in another terminal: ./bin/haven deploy path/to/app
dev: build
	@trap 'kill 0' INT TERM; \
	./bin/havend & \
	./bin/router --control-plane http://127.0.0.1:8090 & \
	wait

up:
	docker compose up --build

down:
	docker compose down

clean:
	rm -rf bin
