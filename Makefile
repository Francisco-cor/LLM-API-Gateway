.PHONY: build run test test-race test-integration cover lint lint-fix bench fuzz verify fmt vulncheck sbom docker-build docker docker-run clean dev openapi-lint openapi-breaking conformance deploy-validate

GO ?= go
LINT_VERSION ?= v2.15.0
REDOCLY_IMAGE ?= redocly/cli:2.78.0
OASDIFF_IMAGE ?= tufin/oasdiff:v1.37.0
OPENAPI_BASE ?= origin/main

build:
	$(GO) build -trimpath -o bin/gateway ./cmd/gateway

run: build
	./bin/gateway -config config.yaml

test:
	$(GO) test ./... -count=1 -shuffle=on

test-race:
	$(GO) test ./... -count=1 -race -shuffle=on

# Integration tests opt in with a `//go:build integration` tag and need real
# datastores. Redis defaults to the compose instance and REQUIRE_REDIS=1 makes
# an unreachable server a failure, not a skip. Postgres has no default: export
# LEDGER_POSTGRES_URL (or POSTGRES_URL) and REQUIRE_POSTGRES=1 to run the ledger
# and control-plane tests; without it those tests skip. Example:
#   LEDGER_POSTGRES_URL=postgres://gateway:gateway@127.0.0.1:5432/gateway?sslmode=disable \
#     REQUIRE_POSTGRES=1 make test-integration
test-integration:
	REDIS_URL=$${REDIS_URL:-redis://127.0.0.1:6379/0} REQUIRE_REDIS=1 $(GO) test -tags=integration ./... -count=1 -race

cover:
	$(GO) test ./... -count=1 -race -coverpkg=$(shell $(GO) list -m)/... -coverprofile=coverage.out
	$(GO) tool cover -func=coverage.out | tail -1

lint:
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint not found: install $(LINT_VERSION) (https://golangci-lint.run/welcome/install/)"; \
		exit 1; \
	}
	golangci-lint run --timeout 5m ./...

lint-fix:
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint not found: install $(LINT_VERSION) (https://golangci-lint.run/welcome/install/)"; \
		exit 1; \
	}
	golangci-lint run --fix --timeout 5m ./...

bench:
	$(GO) test ./tests -run '^$$' -bench=. -benchmem

fuzz:
	$(GO) test ./internal/types ./internal/provider -run '^$$' -fuzz=. -fuzztime=30s

fmt:
	$(GO) fmt ./...

checkfmt:
	@out="$$(gofmt -l cmd internal tests)"; 	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# Local pre-PR gate. Mirrors the fast CI jobs; openapi-lint needs Docker.
verify: checkfmt lint test-race

# Contract gates for api/openapi.yaml. Both run in Docker so the host needs no
# Node/Go toolchain.
openapi-lint:
	docker run --rm -v "$(CURDIR):/work" -w /work $(REDOCLY_IMAGE) \
		lint api/openapi.yaml --max-problems 0

# Compare the working tree against OPENAPI_BASE (default origin/main). Fails on
# breaking changes. Intentional breaks must carry [openapi-breaking-approved]
# in the PR title/body or commit message, which CI checks.
openapi-breaking:
	@mkdir -p tmp
	@git show "$(OPENAPI_BASE):api/openapi.yaml" > tmp/openapi-base.yaml
	docker run --rm -v "$(CURDIR)/tmp:/base:ro" -v "$(CURDIR)/api:/head:ro" \
		$(OASDIFF_IMAGE) breaking --fail-on ERR /base/openapi-base.yaml /head/openapi.yaml

# Deployment gate: chart lint/render, Kubernetes schemas, Prometheus rule
# syntax, compose interpolation and workflow/shell lint. Resolves helm,
# kubeconform, actionlint and shellcheck from .tools/bin first, then PATH;
# promtool (prom/prometheus) and compose run through Docker.
deploy-validate:
	@set -eu; \
	export PATH="$(CURDIR)/.tools/bin:$$PATH"; \
	for tool in helm kubeconform actionlint shellcheck; do \
		command -v $$tool >/dev/null 2>&1 || { \
			echo "$$tool not found: install it or place it in .tools/bin"; exit 1; }; \
	done; \
	command -v docker >/dev/null 2>&1 || { \
		echo "docker not found: required for promtool (prom/prometheus:v3.5.0) and compose config"; exit 1; }; \
	docker compose version >/dev/null 2>&1 || { \
		echo "docker compose plugin not found: required for compose config"; exit 1; }; \
	helm lint --strict deploy/helm/llm-api-gateway; \
	mkdir -p tmp; \
	helm template gw deploy/helm/llm-api-gateway \
		--set serviceMonitor.enabled=true --set prometheusRule.enabled=true > tmp/deploy-render.yaml; \
	kubeconform -strict -ignore-missing-schemas -summary tmp/deploy-render.yaml; \
	kubeconform -strict -ignore-missing-schemas -summary deploy/k8s/*.yaml; \
	docker run --rm -v "$(CURDIR)/deploy/prometheus:/p:ro" \
		--entrypoint promtool prom/prometheus:v3.5.0 check rules /p/rules/gateway.yaml; \
	cmp deploy/prometheus/rules/gateway.yaml deploy/helm/llm-api-gateway/files/rules/gateway.yaml; \
	docker compose config -q; \
	docker compose --profile prod config -q; \
	actionlint .github/workflows/*.yaml; \
	shellcheck --severity=warning tests/conformance/run.sh

# Official OpenAI SDK conformance (Python + Node) against the real gateway and
# a stdlib fake upstream. Requires python3 and node on the host.
conformance: build
	./tests/conformance/run.sh

vulncheck:
	@command -v govulncheck >/dev/null 2>&1 || { \
		echo "govulncheck not found: go install golang.org/x/vuln/cmd/govulncheck@v1.1.4"; \
		exit 1; \
	}
	govulncheck ./...

sbom:
	@command -v syft >/dev/null 2>&1 || { \
		echo "syft not found: https://github.com/anchore/syft#installation"; \
		exit 1; \
	}
	syft dir:. -o spdx-json=sbom.spdx.json

docker-build:
	docker build -t llm-api-gateway:local .

docker: docker-build

docker-run:
	docker compose up -d --build

dev:
	@if command -v air >/dev/null 2>&1; then \
		air; \
	else \
		echo "air not found, falling back to go run (install: go install github.com/air-verse/air@latest)"; \
		go run ./cmd/gateway -config config.yaml; \
	fi

clean:
	rm -rf bin/ dist/ coverage.out coverage.html sbom.spdx.json tmp/
