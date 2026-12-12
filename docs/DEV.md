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

Grafana: http://localhost:3000 (admin / tokengate-dev, dev only). Gateway: http://localhost:8080 (`/v1/messages`, `/healthz`); Prometheus metrics are on their own port, http://localhost:9102/metrics (`TOKENGATE_METRICS_ADDR`), so clients cannot read feature names or spend. Fake upstream: http://localhost:9090/v1/messages.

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

## Admin API (port 8081)

Bearer token from `ADMIN_TOKEN` (`dev-admin-token` in Compose). Spec: `api/admin.openapi.yaml`.

```sh
curl -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/routes
curl -X PUT -H 'Authorization: Bearer dev-admin-token' -d '{"status":"rolled_back"}' localhost:8081/admin/v1/routes/summarizer
```

## Shadow judge, promotion, router training

- `judge` (Compose service) consumes `tokengate.shadow_samples.v1`, replays through the gateway with the judge key, writes verdicts to `tokengate.shadow_scores.v1`. Limits in `deploy/judge.yaml` are demo values for the free fake upstream: lower them before pointing it at the real API.
- `promote` applies each feature's gate (`policies.yaml`) to `quality_hourly` and sets route overrides via the admin API.
- `docker compose --profile train run --rm router-train` writes `deploy/router/model.json`; the gateway hot-loads it.

## End to end and load

- `bash deploy/e2e/run.sh`: baseline, optimised traffic, promotion/rollback, router training, every dashboard query, and a chaos phase with Redis and Kafka stopped. CI runs it on every push.
- `k6 run load/k6/gateway.js` then `python load/overhead.py http://localhost:9102/metrics --p99-max-ms 2` checks S1.
## Local models (Ollama)

```sh
cd deploy
docker compose --profile local up -d ollama ollama-pull   # pulls qwen2.5:0.5b once (~400 MB)
cp examples/policies.local.yaml policies.yaml             # ticket-classifier -> qwen2.5:0.5b, escalates to Haiku
bash e2e/ollama.sh                                         # the smoke test CI runs
```

`TOKENGATE_LOCAL_MODELS="qwen2.5:0.5b llama3.2:1b"` pulls both models in `config.yaml`. To use an Ollama already running on the host, set `TOKENGATE_OLLAMA_URL=http://host.docker.internal:11434`. Local prices in `prices.yaml` are estimates (0 by default).