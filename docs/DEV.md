# Development

Windows Application Control on the author's machine blocks unsigned toolchain binaries outside Program Files, so Go and Python tooling run in Docker. The same commands work on any machine with Docker.

```powershell
# Go: format, vet, test, lint (named volumes cache modules and builds)
docker run --rm -v "${PWD}/gateway:/src" -v tg-gomod:/go/pkg/mod -v tg-gobuild:/root/.cache/go-build -w /src golang:1.27.4 sh -c "gofmt -l . && go vet ./... && go test -race ./..."
docker run --rm -v "${PWD}/gateway:/src" -v tg-gomod:/go/pkg/mod -w /src golangci/golangci-lint:v2.15.0 golangci-lint run

# Python: lint, types, tests
docker run --rm -v "${PWD}/ai:/app" -e UV_PROJECT_ENVIRONMENT=/tmp/venv -w /app ghcr.io/astral-sh/uv:python3.14-bookworm sh -c "uv run ruff check . && uv run ruff format --check . && uv run mypy src tests && uv run pytest -q"

# Local stack (gateway, fake upstream, Kafka, ClickHouse, Redis, Prometheus, Tempo, Grafana)
docker compose -f deploy/docker-compose.yml up -d --build
```

Grafana: http://localhost:3000 (admin / tokengate-dev, dev only). Gateway: http://localhost:8080 (`/v1/messages`, `/healthz`, `/metrics`). Fake upstream: http://localhost:9090/v1/messages.

## Calling the gateway

Development keys (hashes in `deploy/keys.yaml`; never use these outside a laptop):

| Key | Id | Tenant | Used by |
|---|---|---|---|
| `tg-dev-demo` | demo | acme | examples, traffic generator |
| `tg-dev-judge` | judge | internal | shadow judge |
| `tg-dev-loadtest` | loadtest | loadtest | k6 |

```powershell
curl.exe -s http://localhost:8080/v1/messages -H "X-Tokengate-Key: tg-dev-demo" -H "X-Tokengate-Feature: ticket-classifier" `
  -H "anthropic-version: 2023-06-01" -H "content-type: application/json" `
  -d '{\"model\":\"claude-haiku-5-5\",\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}'
```

With the official SDK, set `base_url="http://localhost:8080"` and pass the two `X-Tokengate-*` headers as default headers. The gateway forwards everything else untouched; with `ANTHROPIC_API_KEY` set on the gateway it replaces the client's key, otherwise the client's own key is forwarded.
