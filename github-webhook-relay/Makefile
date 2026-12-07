# Component-local build helpers for the GitHub webhook relay.
# CI (.github/workflows/webhook-relay-*.yaml) calls these targets.

STATICCHECK_VERSION ?= 2026.2.2
IMAGE ?= github-webhook-relay:dev

.PHONY: test vet fmt-check staticcheck integration lambda-zip image

test:
	go test -race ./...

vet:
	go vet ./...

fmt-check:
	@out="$$(gofmt -l .)"; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

staticcheck:
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

# Requires SQS_ENDPOINT: an ElasticMQ (SQS-compatible) endpoint, e.g.
#   docker run -d -p 9324:9324 -v $PWD/test/elasticmq.conf:/opt/elasticmq.conf:ro,Z \
#     softwaremill/elasticmq-native:1.6.11
#   SQS_ENDPOINT=http://localhost:9324 make integration
# (the config lifts the emulator's 256 KiB limit; the cap-boundary test needs it)
integration:
	@test -n "$$SQS_ENDPOINT" || { echo "SQS_ENDPOINT is required (ElasticMQ endpoint)"; exit 1; }
	go test -count=1 -tags integration ./test/...

# Deterministic Lambda artifact: dist/bootstrap.zip (single file `bootstrap`, mtime 0,
# mode 0755), dist/bootstrap.zip.sha256 and dist/build.json. Optional env:
# COMMIT, IMAGE_DIGEST, RUN_URL.
lambda-zip:
	rm -rf dist
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
		go build -tags lambda.norpc -trimpath -ldflags='-s -w' -buildvcs=false -o dist/bootstrap ./cmd/ingress
	chmod 0755 dist/bootstrap
	touch -d @0 dist/bootstrap
	cd dist && zip -X -q bootstrap.zip bootstrap
	cd dist && sha256sum bootstrap.zip > bootstrap.zip.sha256
	hex="$$(sha256sum dist/bootstrap.zip | cut -d' ' -f1)"; \
	b64="$$(printf '%s' "$$hex" | xxd -r -p | base64 -w0)"; \
	printf '{\n  "commit": "%s",\n  "sha256_hex": "%s",\n  "sha256_base64": "%s",\n  "image_digest": "%s",\n  "run_url": "%s"\n}\n' \
		"$$COMMIT" "$$hex" "$$b64" "$$IMAGE_DIGEST" "$$RUN_URL" > dist/build.json
	rm dist/bootstrap
	@cat dist/build.json

image:
	docker build -t $(IMAGE) .
