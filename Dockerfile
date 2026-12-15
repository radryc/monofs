FROM node:22-alpine AS router-ui-builder

WORKDIR /ui

COPY internal/router/ui/package.json internal/router/ui/package-lock.json ./
RUN npm ci --no-audit --no-fund

COPY internal/router/ui/ ./
RUN npm run build

# Build stage
FROM golang:1.26.12-alpine AS builder

WORKDIR /app

# The sse library is a separate local module replaced by ../sse.
COPY --from=sse . /sse

# Install build dependencies
RUN apk add --no-cache git ca-certificates

ARG KVS_REPO_URL=https://github.com/radryc/kvs.git
ARG KVS_REF=e0e1989021bc63a61a33c533b76e2e2102f6ca1d
ARG CFG_REPO_URL=https://github.com/radryc/cfg.git
ARG CFG_REF=ec6599daaf24885c1f8f3804ba477f2fe6c4022b
ARG SQLAGREGATOR_REPO_URL=https://github.com/radryc/sqlagregator.git
ARG SQLAGREGATOR_REF=5a682db7ac1c74b275c6823b70d8e106018989f7

# Copy Monofs manifests from the local build context and fetch only the pinned module revisions.
COPY go.mod go.sum ./
RUN git init /kvs && \
    git -C /kvs remote add origin "$KVS_REPO_URL" && \
    git -C /kvs fetch --depth 1 origin "$KVS_REF" && \
    git -C /kvs checkout --detach FETCH_HEAD && \
    git init /cfg && \
    git -C /cfg remote add origin "$CFG_REPO_URL" && \
    git -C /cfg fetch --depth 1 origin "$CFG_REF" && \
    git -C /cfg checkout --detach FETCH_HEAD && \
    git init /sqlagregator && \
    git -C /sqlagregator remote add origin "$SQLAGREGATOR_REPO_URL" && \
    git -C /sqlagregator fetch --depth 1 origin "$SQLAGREGATOR_REF" && \
    git -C /sqlagregator checkout --detach FETCH_HEAD

# Retry proxy fetches and fall back to direct VCS downloads when proxy.golang.org is flaky.
RUN set -eu; \
    tmp_output="$(mktemp)"; \
    trap 'rm -f "$tmp_output"' EXIT; \
    retryable_re='TLS handshake timeout|i/o timeout|connection reset by peer|connection refused|no such host|temporary failure in name resolution|context deadline exceeded|dial tcp|proxyconnect tcp|unexpected EOF|EOF|Client\.Timeout exceeded|stream error|INTERNAL_ERROR|http2'; \
    for attempt in 1 2 3; do \
        if GODEBUG=http2client=0 GOPROXY=https://proxy.golang.org,direct go mod download >"$tmp_output" 2>&1; then \
            cat "$tmp_output"; \
            exit 0; \
        fi; \
        cat "$tmp_output" >&2; \
        if ! grep -Eq "$retryable_re" "$tmp_output"; then \
            exit 1; \
        fi; \
        if [ "$attempt" -lt 3 ]; then \
            echo "go mod download via proxy failed with a retryable network error (attempt ${attempt}/3); retrying..." >&2; \
            sleep $((attempt * 5)); \
        fi; \
    done; \
    echo "go mod download via proxy failed after 3 attempts; falling back to direct VCS fetches" >&2; \
    if GODEBUG=http2client=0 GOPROXY=direct go mod download >"$tmp_output" 2>&1; then \
        cat "$tmp_output"; \
    else \
        cat "$tmp_output" >&2; \
        exit 1; \
    fi

# Copy source after dependency download for better layer caching.
COPY . .

# otelc v1.0.0 pins the pre-rename module path
# (github.com/open-telemetry/opentelemetry-go-compile-instrumentation),
# which fails go mod tidy because that tag declares go.opentelemetry.io/otelc.
# v1.0.1 fixes the pinned path and keeps the instrumentation deps compatible
# with this module's OpenTelemetry log API.
ARG OTELC_VERSION=v1.2.0
RUN GOBIN=/usr/local/bin go install go.opentelemetry.io/otelc/tool/cmd/otelc@${OTELC_VERSION}

# Build Bazelisk from the Go module proxy and copy it into the client image.
# GitHub release-asset downloads (github.com/.../releases/download/...) return
# 504s from this network, while proxy.golang.org is reachable and cached.
ARG BAZELISK_VERSION=v1.29.0
RUN set -eu; \
    for attempt in 1 2 3; do \
        if GOBIN=/usr/local/bin go install "github.com/bazelbuild/bazelisk@${BAZELISK_VERSION}"; then \
            break; \
        fi; \
        [ "$attempt" -lt 3 ] || exit 1; \
        echo "go install bazelisk failed (attempt ${attempt}/3); retrying..." >&2; \
        sleep $((attempt * 5)); \
    done; \
    ln -sf /usr/local/bin/bazelisk /usr/local/bin/bazel

COPY --from=router-ui-builder /ui/dist ./internal/router/ui/dist

FROM builder AS server-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-server ./cmd/monofs-server

FROM builder AS router-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-router ./cmd/monofs-router

FROM builder AS sse-backfill-builder

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w" \
    -o /bin/monofs-sse-backfill ./cmd/monofs-sse-backfill

FROM builder AS client-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-client ./cmd/monofs-client

FROM builder AS admin-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-admin ./cmd/monofs-admin

FROM builder AS backup-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-backup ./cmd/monofs-backup

FROM builder AS session-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-session ./cmd/monofs-session

FROM builder AS search-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-search ./cmd/monofs-search

FROM builder AS fetcher-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-fetcher ./cmd/monofs-fetcher

FROM builder AS loadtest-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-loadtest ./cmd/monofs-loadtest

FROM builder AS registry-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux otelc go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/monofs-registry ./cmd/monofs-registry

FROM builder AS fuse-plugin-builder

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_TIME=unknown

RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags "-s -w -X main.Version=${VERSION} -X main.Commit=${COMMIT} -X main.BuildTime=${BUILD_TIME}" \
    -o /bin/k8s-fuse-device-plugin ./cmd/k8s-fuse-device-plugin

# OCI Registry image
FROM alpine:3.19 AS registry

RUN apk add --no-cache ca-certificates

COPY --from=registry-builder /bin/monofs-registry /usr/local/bin/monofs-registry

EXPOSE 5000

ENTRYPOINT ["monofs-registry"]
CMD ["--addr=:5000"]

# Backup worker image (P0-10). Runs `monofs-backup worker|drill|...` from a
# CronJob. The backup root is a mounted volume; manifests/restore plans are
# written next to it.
FROM alpine:3.19 AS backup

RUN apk add --no-cache ca-certificates curl sqlite
RUN addgroup -S monofs && adduser -S monofs -G monofs
RUN mkdir -p /backup && chown -R monofs:monofs /backup

COPY --from=backup-builder /bin/monofs-backup /usr/local/bin/monofs-backup

USER monofs
WORKDIR /backup
ENTRYPOINT ["monofs-backup"]

# Server image
FROM alpine:3.19 AS server

RUN apk add --no-cache ca-certificates

COPY --from=server-builder /bin/monofs-server /usr/local/bin/monofs-server
COPY --from=sse-backfill-builder /bin/monofs-sse-backfill /usr/local/bin/monofs-sse-backfill

EXPOSE 9000

ENTRYPOINT ["monofs-server"]
CMD ["--addr=:9000"]

# Router image
FROM alpine:3.19 AS router

RUN apk add --no-cache ca-certificates

# The router instruments its HTTP server (otelhttp) and gRPC clients (internal/router)
# manually. otelc's gRPC client instrumentation leaks long-lived subscription
# spans into goroutine-local storage, so disable it just like guardiand does.
ENV OTEL_GO_DISABLED_INSTRUMENTATIONS=nethttp,grpc

COPY --from=router-builder /bin/monofs-router /usr/local/bin/monofs-router

EXPOSE 9090

ENTRYPOINT ["monofs-router"]
CMD ["--port=9090"]

# Search image
FROM alpine:3.19 AS search

# Install git for cloning repos and go for downloading Go modules
RUN apk add --no-cache ca-certificates git go

# Create non-root user
RUN addgroup -S monofs && adduser -S monofs -G monofs

# Create data directories
RUN mkdir -p /data/indexes /data/cache && chown -R monofs:monofs /data

COPY --from=search-builder /bin/monofs-search /usr/local/bin/monofs-search

USER monofs

EXPOSE 9100

ENTRYPOINT ["monofs-search"]
CMD ["--port=9100", "--index-dir=/data/indexes", "--cache-dir=/data/cache"]

# Fetcher image - External blob fetcher (runs in DMZ)
FROM alpine:3.19 AS fetcher

# Install git for cloning repos
RUN apk add --no-cache ca-certificates git

# Create non-root user
RUN addgroup -S monofs && adduser -S monofs -G monofs

# Create cache directories
RUN mkdir -p /data/cache/git /data/cache/blob /etc/monofs && chown -R monofs:monofs /data /etc/monofs

COPY --from=fetcher-builder /bin/monofs-fetcher /usr/local/bin/monofs-fetcher
COPY config/fetcher.json /etc/monofs/fetcher.json
COPY docker/fetcher-entrypoint.sh /usr/local/bin/fetcher-entrypoint.sh
RUN chmod +x /usr/local/bin/fetcher-entrypoint.sh

USER monofs

EXPOSE 9200

ENTRYPOINT ["/usr/local/bin/fetcher-entrypoint.sh"]
CMD ["--port=9200", "--cache-dir=/data/cache"]

# Client image (interactive with SSH)
FROM alpine:3.19 AS client

RUN apk add --no-cache \
    ca-certificates \
    fuse3 \
    openssh-server \
    bash \
    sudo \
    shadow \
    strace \
    jq \
    nodejs \
    npm \
    python3 \
    py3-pip \
    gcc \
    musl-dev \
    curl \
    gcompat \
    libstdc++ \
    libgcc

# Install Rust via apk to speed up builds and cache effectively
RUN apk add --no-cache rust cargo

# Install Bazel (Bazelisk built in the builder stage; see note there)
COPY --from=builder /usr/local/bin/bazelisk /usr/local/bin/bazelisk
RUN ln -sf /usr/local/bin/bazelisk /usr/local/bin/bazel

# Copy Go 1.26.11 toolchain from the builder stage
COPY --from=builder /usr/local/go /usr/local/go
ENV GOROOT=/usr/local/go
ENV PATH=$GOROOT/bin:$PATH

# Create monofs user
RUN adduser -D -s /bin/bash monofs && \
    echo "monofs:monofs" | chpasswd

# Configure SSH
RUN ssh-keygen -A && \
    sed -i 's/#PermitRootLogin.*/PermitRootLogin no/' /etc/ssh/sshd_config && \
    sed -i 's/#PasswordAuthentication.*/PasswordAuthentication no/' /etc/ssh/sshd_config

COPY --from=client-builder /bin/monofs-client /usr/local/bin/monofs-client
COPY --from=admin-builder /bin/monofs-admin /usr/local/bin/monofs-admin
COPY --from=session-builder /bin/monofs-session /usr/local/bin/monofs-session
COPY --from=loadtest-builder /bin/monofs-loadtest /usr/local/bin/monofs-loadtest

# Create mount point, overlay directory, and log files (monofs-owned)
RUN mkdir -p /mnt/monofs && \
    chmod 777 /mnt/monofs && \
    mkdir -p /var/cache/monofs && \
    chmod 777 /var/cache/monofs && \
    mkdir -p /home/monofs/.monofs/overlay && \
    chmod 777 /home/monofs/.monofs/overlay && \
    chown -R monofs:monofs /mnt/monofs && \
    chown -R monofs:monofs /var/cache/monofs && \
    chown -R monofs:monofs /home/monofs/.monofs && \
    touch /var/log/monofs-client.log /var/log/monofs-client.json && \
    chown monofs:monofs /var/log/monofs-client.log /var/log/monofs-client.json

# Enable FUSE with user_allow_other
RUN echo "user_allow_other" >> /etc/fuse.conf

# Set overlay directory for monofs-session (also in user profile for SSH sessions)
ENV GITFS_OVERLAY_DIR=/home/monofs/.monofs/overlay
RUN echo 'export GITFS_OVERLAY_DIR=/home/monofs/.monofs/overlay' >> /etc/profile.d/monofs.sh && \
    echo 'export GOROOT=/usr/local/go' >> /etc/profile.d/monofs.sh && \
    echo 'export PATH=$GOROOT/bin:/root/.cargo/bin:$PATH' >> /etc/profile.d/monofs.sh && \
    echo 'export GITFS_OVERLAY_DIR=/home/monofs/.monofs/overlay' >> /home/monofs/.bashrc && \
    echo 'export GOROOT=/usr/local/go' >> /home/monofs/.bashrc && \
    echo 'export PATH=$GOROOT/bin:/root/.cargo/bin:$PATH' >> /home/monofs/.bashrc && \
    echo '' >> /home/monofs/.bashrc && \
    echo '# monofs-setup: export build-cache env vars from the mounted filesystem.' >> /home/monofs/.bashrc && \
    echo '# Called automatically at login; run manually after the mount appears.' >> /home/monofs/.bashrc && \
    echo 'monofs-setup() {' >> /home/monofs/.bashrc && \
    echo '  local _out' >> /home/monofs/.bashrc && \
    echo '  _out=$(monofs-session setup --mount /mnt/monofs 2>&1) || {' >> /home/monofs/.bashrc && \
    echo '    echo "[monofs] setup skipped: $_out" >&2; return 1; }' >> /home/monofs/.bashrc && \
    echo '  eval "$_out"' >> /home/monofs/.bashrc && \
    echo '}' >> /home/monofs/.bashrc && \
    echo 'monofs-setup 2>/dev/null || echo "[monofs] Run monofs-setup once filesystem mounts to configure build caches."' >> /home/monofs/.bashrc && \
    chown monofs:monofs /home/monofs/.bashrc && \
    echo '# .bash_profile: source .bashrc for login shells (SSH, su -).' >> /home/monofs/.bash_profile && \
    echo '# Bash login shells read .bash_profile but NOT .bashrc, so we' >> /home/monofs/.bash_profile && \
    echo '# must explicitly source it here.' >> /home/monofs/.bash_profile && \
    echo 'if [ -f "$HOME/.bashrc" ]; then' >> /home/monofs/.bash_profile && \
    echo '  . "$HOME/.bashrc"' >> /home/monofs/.bash_profile && \
    echo 'fi' >> /home/monofs/.bash_profile && \
    chown monofs:monofs /home/monofs/.bash_profile

EXPOSE 22

# Create startup script that mounts filesystem automatically
COPY <<-"STARTSCRIPT" /start.sh
#!/bin/bash
set -e

# Start SSH server
/usr/sbin/sshd

# Wait a bit for router to be ready
sleep 2

echo "[$(date)] Starting GitFS client..."
echo "[$(date)] Connecting to router at: ${ROUTER_ADDR:-router:9090}"

# Mount filesystem as monofs user.
# Logging strategy:
#   --debug            → MonoFS layer DEBUG+ goes into --log-file (JSON)
#   --log-file         → /var/log/monofs-client.json (structured, DEBUG+)
#   stdout (INFO text) → /var/log/monofs-client.log
#   go-fuse C layer    → discarded (add --fuse-debug + --log-file to see it in .json.fuse)
su - monofs -c "/usr/local/bin/monofs-client \
  --router=${ROUTER_ADDR:-router:9090} \
  --mount=/mnt/monofs \
  --cache=/var/cache/monofs \
  --writable \
  --overlay=/home/monofs/.monofs/overlay \
  --debug \
  --log-file=/var/log/monofs-client.json" \
  > /var/log/monofs-client.log 2>&1 &

# Wait for mount to complete
for i in {1..10}; do
  if mountpoint -q /mnt/monofs 2>/dev/null; then
    echo "[$(date)] ✅ MonoFS mounted at /mnt/monofs"
    break
  fi
  echo "[$(date)] Waiting for mount... ($i/10)"
  sleep 1
done

if ! mountpoint -q /mnt/monofs 2>/dev/null; then
  echo "[$(date)] ⚠️  MonoFS not yet mounted (backends may be unavailable)"
  echo "[$(date)] FS_ERROR.txt will appear at mount root when backend is unreachable"
fi

# Make sure /mnt/monofs is accessible to all users
chmod 755 /mnt/monofs 2>/dev/null || true

echo "[$(date)] MonoFS Client Ready (Write Support Enabled)"
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
echo "  SSH Access: ssh monofs@localhost -p 2222"
echo "  Password:   monofs"
echo "  Mount:      /mnt/monofs (writable)"
echo "  Overlay:    /home/monofs/.monofs/overlay"
echo ""
echo "  Logs:"
echo "    INFO  text : tail -f /var/log/monofs-client.log"
echo "    DEBUG JSON : tail -f /var/log/monofs-client.json | jq ."
echo "    FUSE  C    : (add --fuse-debug to enable → /var/log/monofs-client.json.fuse)"
echo ""
echo "  Write Examples:"
echo "    mkdir /mnt/monofs/mydir            - Create user directory"
echo "    echo test > /mnt/monofs/mydir/f.txt - Create file"
echo "    ln -s /target /mnt/monofs/mydir/lnk - Create symlink"
echo ""
echo "  Session CLI: monofs-session start"
echo "               monofs-session status"
echo "               monofs-session commit"
echo ""
echo "  Admin CLI:  monofs-admin ingest --url=<repo-url>"
echo "              monofs-admin status"
echo "━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"

# Keep container running - follow the human-readable INFO log.
# For debug-level detail: docker exec <container> tail -f /var/log/monofs-client.json | jq .
tail -f /var/log/monofs-client.log
STARTSCRIPT

RUN chmod +x /start.sh

USER root
CMD ["/start.sh"]

# FUSE device plugin image
FROM alpine:3.19 AS fuse-plugin

RUN apk add --no-cache ca-certificates

COPY --from=fuse-plugin-builder /bin/k8s-fuse-device-plugin /usr/local/bin/k8s-fuse-device-plugin

ENTRYPOINT ["k8s-fuse-device-plugin"]
CMD ["--mounts-allowed=5000"]
