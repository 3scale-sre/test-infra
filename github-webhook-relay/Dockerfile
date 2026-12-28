# Forwarder image (quay.io/3scale-sre/github-webhook-relay). Contains only the
# forwarder binary; the ingress Lambda ships as a ZIP, not in this image.
# Build context: this directory (github-webhook-relay/).
#
# golang:1.26 resolved to this digest on 2026-12-07 (multi-arch index). The tag is
# kept next to the digest so Dependabot's docker ecosystem can bump both.
FROM golang:1.27@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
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
