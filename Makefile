VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/Kanchi11/haven/internal/version.Version=$(VERSION)

.PHONY: all fmt check test build web web-test e2e run-router dev up down clean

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
	go build -ldflags "$(LDFLAGS)" -o bin/haven-agent ./cmd/haven-agent

run-router: build
	./bin/router --route notes.localhost=http://127.0.0.1:9001

# The web console (React + TypeScript), built into web/dist.
web:
	cd web && npm ci && npm run build

web-test:
	cd web && npm run typecheck && npm run lint && npm test

# End-to-end tests in a real browser against a real Haven. Uses an installed
# Google Chrome; in CI, Playwright's own Chromium.
e2e: build
	cd web && npm run build && PW_CHANNEL=$${PW_CHANNEL-chrome} npx playwright test

# Run the whole platform locally with password-less dev sign-in: the control
# plane, one node agent and the router. Ctrl-C stops everything (and every
# app). In another terminal:
#   ./bin/haven login --dev you@example.com
#   ./bin/haven deploy examples/notes
# and open http://console.localhost:8080 (run `make web` once first).
# A second "machine" in a third terminal:
#   ./bin/haven-agent --name node-2 --data /tmp/haven-node-2
dev: build
	@trap 'kill 0' INT TERM; \
	./bin/havend --dev-login & \
	./bin/haven-agent --name node-1 & \
	./bin/router --control-plane http://127.0.0.1:8090 --dev-login --console-dir web/dist & \
	wait

up:
	docker compose up --build

down:
	docker compose down

clean:
	rm -rf bin
