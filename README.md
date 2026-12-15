# Switchyard

Switchyard is a lightweight, self-hosted LLM gateway for coding agents,
written in Go. It gives tools such as Roo Code, pi, and Claude Code one
stable endpoint while routing each request across many model providers,
with failover, cost tracking, and an admin panel.

It runs in production as the routing layer for its maintainer's
multi-project workflow.

## What it does

- **OpenAI-compatible API** — `POST /v1/chat/completions`, `GET /v1/models`,
  streaming (SSE) with two-phase commit: failover to the next candidate is
  still possible until the first real content chunk is emitted.
- **Anthropic-compatible API** — `POST /v1/messages`, including streaming
  translation, thinking blocks, and `cache_control` passthrough, so
  Anthropic-format clients can use any configured upstream.
- **Native Gemini provider adapter** — opt-in per route, with request and
  streaming-response translation.
- **Model aliases (pools)** — a client asks for an alias such as `high` or
  `race`; the gateway picks a healthy member. Alias modes include
  single-route, **race** (hedged parallel requests, first valid answer
  wins), and **swarm** (parallel proposers plus an aggregator model).
- **Resilience** — circuit breakers, cooldowns, per-key pacing (rate-limit
  spacing with adaptive backoff after 429s), session stickiness, and
  hard filters for context length, vision, tools, and privacy tier.
- **Adaptive routing** — a multi-armed-bandit scheduler that learns from
  observed latency and success, with real streaming time-to-first-token
  measurement.
- **Reasoning controls** — per-alias default `reasoning_effort`, Anthropic
  `thinking` budget mapping, Gemini `thinkingBudget` mapping, and a cap on
  pre-commit thinking time so runaway reasoning fails over cleanly.
- **MCP gateway** — a Streamable HTTP MCP endpoint (`/mcp`) that proxies
  upstream MCP servers behind client-token auth.
- **Admin panel** — React + Vite UI for routes, keys, aliases, tokens,
  live request audit, and cost summaries. Provider keys are stored
  AES-256-GCM encrypted; client tokens are shown once at creation.

## Architecture

```
coding agents ──► Switchyard gateway (Go, :3001) ──► model providers
                       │  aliases / bandit / pacing / failover
                       ├── SQLite (routes, keys, aliases, audit)
                       └── admin panel (React, /api/gateway/*)
```

- `go/` — the gateway (`go/cmd/switchyard`, `go/internal/...`).
- `src/` — the admin panel frontend (React 19 + Vite + Tailwind),
  adapted from the Magpie UI (see Attribution).

## Build and run

```sh
cd go
go build -tags nogui -trimpath -o switchyard ./cmd/switchyard
./switchyard
```

```sh
npm install
npm run build  # static panel build
```

Tests:

```sh
cd go && go vet ./... && go test ./...
```

## Status

Actively developed since October 2026 and deployed in production.
Early-stage and single-maintainer: expect rough edges, and read the code
before exposing it to untrusted traffic.

## License

MIT. See `LICENSE`.

## Attribution

The admin panel UI is adapted from
[wxm0394/magpie](https://github.com/wxm0394/magpie) (a fork of
yetone/magpie, MIT), whose layout and interaction the maintainer liked.
