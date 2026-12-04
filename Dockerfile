# syntax=docker/dockerfile:1
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
COPY web ./web
RUN CGO_ENABLED=0 go vet ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -buildid=" -o /out/ape-print ./cmd/ape-print

# Runtime: Alpine + MuPDF (mutool renders PDF pages for printers that only
# accept PWG Raster, such as the Epson ET-3956).
FROM alpine:3.24
RUN apk add --no-cache mupdf-tools \
 && mutool -v \
 && addgroup -S -g 65532 ape && adduser -S -D -H -u 65532 -G ape -s /sbin/nologin ape \
 && mkdir -p /data /spool && chown ape:ape /data /spool
COPY --from=build /out/ape-print /usr/local/bin/ape-print
USER 65532:65532
ENV APE_DATA_DIR=/data APE_SPOOL_DIR=/spool TMPDIR=/spool APE_MUTOOL=/usr/bin/mutool
EXPOSE 8080
VOLUME ["/data", "/spool"]
HEALTHCHECK --interval=30s --timeout=5s --retries=3 CMD ["/usr/local/bin/ape-print", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/ape-print"]
