# Runs on the machine doing the build and cross-compiles, so an arm64 image
# does not compile Go under emulation.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /shim \
    ./shim/cmd/shim/

FROM alpine:3.24
RUN apk add --no-cache ca-certificates
COPY --from=builder /shim /shim
# Run as an unprivileged user; the shim mounts config read-only and writes no
# state to disk.
RUN adduser -D -u 10001 llmesh
USER llmesh
ENTRYPOINT ["/shim"]
CMD ["-config", "/config.yaml"]
