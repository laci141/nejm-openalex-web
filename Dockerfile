FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS web-builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go mcp.go version.go csp.go csp_report.go index.html ./
# The CalVer version from the release workflow; "dev" for any other build.
# -X names the variable main.appVersion: for package main the linker uses
# "main", not the module path. The target is the package (.), not ./main.go:
# a single-file build would leave out version.go.
ARG APP_VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.appVersion=${APP_VERSION}" -o /out/server .

FROM alpine:3.24@sha256:be2656061b536c1883c4034790e21d0a09c5aaaf51968b89368a3c0371ea2c9a
# zlib is upgraded by name for CVE-2026-4738 (1.3.2-r1 -> 1.4-r0, Grype
# --only-fixed); a bare apk upgrade would pull in every package.
# OpenSSL CVEs fixed in 3.5.9-r1: libcrypto3 and libssl3 are upgraded by
# name as well, never a bare apk upgrade.
# busybox CVE-2026-140044 (fixed in 1.37.0-r32), measured with grype 0.122.1
# on 2026-12-02 for pubvera-bibliovera: busybox, busybox-binsh and ssl_client
# are upgraded by name; a bare apk upgrade is still avoided.
RUN apk add --no-cache ca-certificates && apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client
RUN addgroup -S -g 10001 app && adduser -S -u 10001 -G app app
WORKDIR /app
COPY --from=web-builder /out/server ./server
COPY index.html ./index.html
RUN chmod +x ./server
# The CalVer version the server reports on /version.
ARG APP_VERSION=dev
LABEL org.opencontainers.image.version=${APP_VERSION}
USER app
EXPOSE 8096
HEALTHCHECK --interval=30s --timeout=10s --start-period=15s --retries=3 CMD wget -q -O- http://localhost:8096/healthz || exit 1
CMD ["./server"]
