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

# Starts a throwaway ElasticMQ (SQS wire-protocol server), runs the real-binary
# integration tests against it and always removes it. CONTAINER=podman works too.
# The config lifts the emulator's 256 KiB limit (the cap-boundary test needs 1 MiB).
# To use an already running endpoint instead: SQS_ENDPOINT=http://host:9324 make integration
CONTAINER ?= docker
ELASTICMQ_IMAGE ?= softwaremill/elasticmq-native:1.6.11@sha256:fe3af4a8dd59f310b20e07ec3499cfdeb16a14f518c95ad7e70f200845dce3f5
integration:
	@set -e; \
	if [ -n "$$SQS_ENDPOINT" ]; then \
		go test -count=1 -tags integration ./test/...; exit $$?; \
	fi; \
	name=relay-elasticmq-$$$$; \
	trap '$(CONTAINER) rm -f $$name >/dev/null 2>&1' EXIT; \
	$(CONTAINER) run -d --name $$name -p 127.0.0.1::9324 \
		-v "$(CURDIR)/test/elasticmq.conf:/opt/elasticmq.conf:ro,Z" $(ELASTICMQ_IMAGE) >/dev/null; \
	port=$$($(CONTAINER) port $$name 9324/tcp | head -n1 | sed 's/.*://'); \
	ready=; for _ in $$(seq 1 60); do \
		if curl -s -o /dev/null "http://127.0.0.1:$$port/"; then ready=1; break; fi; sleep 1; \
	done; \
	[ -n "$$ready" ] || { $(CONTAINER) logs $$name; echo "ElasticMQ did not start"; exit 1; }; \
	SQS_ENDPOINT="http://127.0.0.1:$$port" go test -count=1 -tags integration ./test/...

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
