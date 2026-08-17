# Stage 1: build
#
# - SQLite with mattn/go-sqlite3 requires CGO. We've enabled it below.

FROM golang:1.24-alpine AS builder
WORKDIR /app
RUN apk add --no-cache gcc musl-dev

# Manifests first, so the dependency layer is cached independently of source
# changes. NOTE: go.sum must be committed — the build below needs it. After
# changing dependencies, run `go mod tidy` in the repo.
COPY go.mod go.sum* ./
RUN go mod download 2>/dev/null || true

COPY . .

# Build the one main package explicitly rather than `./...`. With more than one
# package in the module, `go build -o <file> ./...` fails outright: "cannot
# write multiple packages to non-directory".
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /app/hl7-server ./cmd/server

# Stage 2: runtime
FROM alpine:3.20
RUN apk add --no-cache ca-certificates sqlite-libs sqlite \
 && adduser -D -u 10001 app
WORKDIR /app
COPY --from=builder /app/hl7-server /app/hl7-server

# Conformance profiles ship in the image so it runs standalone, but compose
# mounts ./config over them. That is the point: adding a provider or a message
# type is a file drop and a restart, not a rebuild.
COPY --from=builder /app/config /app/config

RUN mkdir -p /app/data && chown -R app:app /app

# Don't run as root. The only path written at runtime is /app/data, a mount.
USER app

EXPOSE 8080
CMD ["/app/hl7-server"]
