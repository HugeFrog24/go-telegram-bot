# Multi-stage build for Go Telegram Bot
#
# Both base images are pinned by digest (tag@sha256:...): a rebuild uses
# these exact images until the digests here are changed, on purpose, never
# whatever the tag points at that day. The tag stays beside the digest for
# the reader: Docker pulls by the digest alone (Sonar's S8431 asks for one
# or the other; both are kept on purpose). To bump one, read the tag's
# current index digest (the multi-platform one), put it after the tag, then
# rebuild and re-run the image checks:
#   docker buildx imagetools inspect golang:1.27-alpine3.24 --format '{{.Manifest.Digest}}'
#   docker buildx imagetools inspect alpine:3.24 --format '{{.Manifest.Digest}}'
# Keep the two on the same Alpine branch (3.24 here).

# Build stage: it runs on the build machine's own platform and
# cross-compiles for the target's (tonistiigi/xx), so no compiler runs under
# emulation: an arm64 build on amd64 had its cgo compile of SQLite crash
# under QEMU (Task 8a: a gcc internal compiler error, then an assembler
# segfault). It is the Alpine branch the runtime stage runs, so the CGO
# binary (SQLite) is built against the musl it runs on. A native build (the
# target is the build platform) runs the same gcc and go build as before; a
# cross build runs clang and lld for the target's triple, against the
# target's own musl-dev and gcc (its crt files and libgcc).
# xx is pinned by digest like the bases; bump it the same way:
#   docker buildx imagetools inspect tonistiigi/xx:1.10.0 --format '{{.Manifest.Digest}}'
FROM --platform=$BUILDPLATFORM tonistiigi/xx:1.10.0@sha256:40fe21f44bb8cddf1eb1226db190d0a984118f62ee02a91b77d99448d28264a6 AS xx

FROM --platform=$BUILDPLATFORM golang:1.27-alpine3.24@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

# xx's helpers: xx-info, xx-go (go with the target's GOOS, GOARCH and C
# compiler), xx-clang, xx-verify
COPY --from=xx / /

# Install build dependencies including C compiler for CGO, and file for
# xx-verify's check of the binary
RUN apk add --no-cache git ca-certificates tzdata gcc musl-dev file

# Set working directory
WORKDIR /build

# Copy go mod files first for better caching
COPY go.mod go.sum ./

# Download dependencies
RUN go mod download

ARG TARGETPLATFORM

# A cross build's compiler and target root. clang and lld (the build
# platform's) are installed for a cross build only: with them installed,
# a native build links differently. The target root, /<triple>
# (xx-clang's sysroot), holds the target's musl-dev and gcc, which apk
# verifies with Alpine's own keys for that architecture, copied from the
# build platform's alpine-keys (xx-apk's setup would fetch them with
# --allow-untrusted). Nothing in it runs.
RUN if xx-info is-cross; then \
      apk add --no-cache clang lld && \
      root="/$(xx-info triple)" && arch="$(xx-info alpine-arch)" && \
      mkdir -p "$root/etc/apk/keys" && \
      cp /etc/apk/repositories "$root/etc/apk/" && \
      cp "/usr/share/apk/keys/$arch/"*.pub "$root/etc/apk/keys/" && \
      echo "$arch" > "$root/etc/apk/arch" && \
      apk add --no-cache --initdb --root "$root" musl-dev gcc; \
    fi

# Copy source code
COPY . .

# Build the application for the target, then check that the binary is the
# target's (xx-verify)
RUN if xx-info is-cross; then \
      CGO_ENABLED=1 xx-go build -o telegram-bot .; \
    else \
      CGO_ENABLED=1 GOOS=linux go build -o telegram-bot .; \
    fi && \
    xx-verify telegram-bot

# Runtime stage: pinned to the Alpine 3.24 branch, never latest or edge, so
# a rollover never changes ffmpeg's major version unseen (Ruling 20); a build
# takes the branch's ffmpeg, 8.1.4 as of 2026-12-03. 3.25 is a deliberate move.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

# Merged into a single RUN to minimise image layers (docker:S7031).
# Order matters: packages must be installed before adduser/addgroup,
# and the user must exist before the directories it owns are made.
# apk upgrade comes first: the base is pinned, but each build still takes
# the 3.24 branch's security fixes (musl, zlib, ffmpeg's libraries). A
# cached layer keeps what it had, so build with --no-cache to take new ones.
# ffmpeg (with ffprobe) and font-dejavu are for video watching: the font is
# the one the sheets' timestamps are drawn in (resolveFontFile).
# sqlite is the sqlite3 CLI, which the bot does not use (it links SQLite
# in): it stays for the operator's read-only checks, such as
# docker exec go-telegram-bot sqlite3 -readonly data/bot.db 'PRAGMA integrity_check'
# (dropping it, blind Task 8a #5, was declined).
# /app and all in it stay root's: the bot's user may write only /app/data
# and /app/logs (mode 0700), never its own binary, so a compromised bot
# cannot replace what the next start runs.
# /app/config is an empty directory, root's at 0755: only the mount point
# for the configs (compose mounts ./config there). The image ships no
# config, not even the template: whatever lay in the build context's
# config/ would be baked into a layer, tokens included (blind Task 8b #3).
# Without a mount, the bot finds no config and exits.
RUN apk --no-cache upgrade && \
    apk --no-cache add ca-certificates tzdata sqlite ffmpeg font-dejavu && \
    addgroup -g 1001 -S appgroup && \
    adduser -u 1001 -S appuser -G appgroup && \
    mkdir -p /app/config && \
    install -d -m 0700 -o appuser -g appgroup /app/data /app/logs

# Set working directory
WORKDIR /app

# Copy binary from builder stage (root's, mode 0755)
COPY --from=builder /build/telegram-bot /app/telegram-bot

# Switch to non-root user
USER appuser

# Expose any ports if needed (not required for this bot)
# EXPOSE 8080

# Health check
HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD pgrep telegram-bot || exit 1

# Run the application
CMD ["/app/telegram-bot"]
