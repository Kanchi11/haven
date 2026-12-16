# Two stages: build with the full Go toolchain, then copy only the static
# binary into a minimal image with no shell, running as a non-root user.
FROM golang:1.24 AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/Kanchi11/haven/internal/version.Version=${VERSION}" \
    -o /out/router ./cmd/router

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/router /router
EXPOSE 8080 8081
USER nonroot:nonroot
ENTRYPOINT ["/router"]
