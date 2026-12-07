# Forwarder image (quay.io/3scale-sre/github-webhook-relay). Contains only the
# forwarder binary; the ingress Lambda ships as a ZIP, not in this image.
# Build context: this directory (github-webhook-relay/).
#
# golang:1.26 resolved to this digest on 2026-12-07 (multi-arch index). The tag is
# kept next to the digest so Dependabot's docker ecosystem can bump both.
FROM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags='-s -w' -o /out/forwarder ./cmd/forwarder

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/forwarder /forwarder
USER 65532:65532
ENTRYPOINT ["/forwarder"]
