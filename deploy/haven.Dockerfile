# One image with every Haven program, for Kubernetes (deploy/helm/haven).
# The agent builds apps inside it, so it carries Python and Node; the
# control plane, router and gateway run as an ordinary user.
FROM golang:1.24-bookworm AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath \
      -ldflags "-s -w -X github.com/Kanchi11/haven/internal/version.Version=${VERSION}" \
      -o /out/ ./cmd/havend ./cmd/router ./cmd/haven-agent ./cmd/haven ./cmd/haven-mcp-gateway

FROM node:22-bookworm-slim AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM debian:bookworm-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates python3 python3-venv python3-pip nodejs npm iproute2 nftables \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --uid 10001 --create-home haven
COPY --from=go /out/ /usr/local/bin/
COPY --from=web /web/dist /usr/share/haven/console
USER 10001
ENTRYPOINT ["/usr/local/bin/havend"]
