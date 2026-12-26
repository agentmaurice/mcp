# Build stage
ARG GO_VERSION=1.26.0
FROM golang:${GO_VERSION}-bookworm@sha256:2a0ba12e116687098780d3ce700f9ce3cb340783779646aafbabed748fa6677c AS builder

# Install build dependencies
RUN apt-get update && apt-get install -y --no-install-recommends \
    git \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

# Set working directory
WORKDIR /src/mcp

# Copy go mod files
COPY shared ./shared
COPY browser/go.mod browser/go.sum ./browser/
WORKDIR /src/mcp/browser

# Download dependencies (allow automatic toolchain download for newer Go versions)
ENV GOTOOLCHAIN=auto
RUN go mod download

# Copy source code
WORKDIR /src/mcp
COPY browser ./browser
WORKDIR /src/mcp/browser

# Build binary
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o browser ./cmd/browser

# Final stage
FROM debian:bookworm-slim@sha256:7b140f374b289a7c2befc338f42ebe6441b7ea838a042bbd5acbfca6ec875818
ARG BROWSER_ENGINE=lightpanda
ENV BROWSER_ENGINE=${BROWSER_ENGINE}
COPY browser/docker/install-engine.sh /tmp/install-engine.sh
RUN bash /tmp/install-engine.sh "$BROWSER_ENGINE" && rm /tmp/install-engine.sh

RUN groupadd -g 1000 app && useradd -u 1000 -g app -m app
WORKDIR /app
COPY --chmod=755 --from=builder /src/mcp/browser/browser /usr/local/bin/browser-mcp
COPY browser/configs/config.json ./configs/config.json
COPY --chmod=755 browser/docker/start.sh /app/start.sh
USER app

# CDP is local only. The MCP HTTP address can be overridden at runtime.
EXPOSE 8085
HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 \
    CMD address="${BROWSER_SERVER_ADDRESS:-:8085}" && curl -fsS "http://127.0.0.1:${address##*:}/health" || exit 1

ENTRYPOINT ["/app/start.sh"]
