FROM golang:1.27.5-bookworm AS builder

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o lifeops ./cmd/lifeops

# GYST-293: the VX-1 lab voice files are not in git (47 MB in history for a
# temporary lab). This stage fetches them and fails the build on any sha256
# mismatch (scripts/vosk/vendor.sh, pins in web/lab_static/vosk). Same image as
# the builder, so the repack tooling is the one the pins were made with. Drop
# this stage and its COPY below when VX-1 is done.
FROM golang:1.27.5-bookworm AS vosk
WORKDIR /v
COPY scripts/vosk/vendor.sh scripts/vosk/vendor.sh
COPY web/lab_static/vosk/SHA256SUMS web/lab_static/vosk/PROVENANCE web/lab_static/vosk/
RUN scripts/vosk/vendor.sh --out /out

FROM debian:bookworm-slim

WORKDIR /app
COPY --from=builder /app/lifeops /app/lifeops
# The binary carries its own pinned time zone database (internal/tzdb, Issue
# #193) and never reads this image's zone files. Stop the build if its
# America/Winnipeg offsets are wrong (read-only; no database, no network).
RUN ["/app/lifeops", "tzinfo", "-check"]
# Outbound provider HTTPS must validate the public certificate chain.
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY web /app/web
COPY --from=vosk /out/vosk.js /out/vosk-model-small-en-us-0.15.tar.gz /app/web/lab_static/vosk/
COPY migrations /app/migrations
COPY migrations_sync /app/migrations_sync
COPY seeds /app/seeds

# GYST-111: the app runs as fixed UID/GID 10001 (no host account). Only /app/data
# is writable by it; the binary, web, migrations and seeds stay root-owned. Jay
# chowns the live data/ to 10001 after a backup (docs/runbooks/non-root.md).
RUN groupadd --system --gid 10001 gyst \
 && useradd --system --uid 10001 --gid 10001 --no-create-home \
    --home-dir /nonexistent --shell /usr/sbin/nologin gyst \
 && mkdir -p /app/data \
 && chown 10001:10001 /app/data \
 && chmod 700 /app/data

EXPOSE 8080

# GYST-111: numeric USER so a missing passwd entry can never fall back to root.
USER 10001:10001

CMD ["/app/lifeops"]

ARG GIT_COMMIT=unknown
LABEL org.opencontainers.image.revision=$GIT_COMMIT
