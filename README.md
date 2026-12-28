# StreamWarden

The backend of a content-moderation system for live streaming, in Go. It judges chat
comments, viewer reports and model scores as they happen, sends unclear cases to human
moderators, penalises repeat offenders, handles appeals, and tells other services what each
account is currently allowed to do.

```
 chat, reports,        ┌─────┐   Redis Stream   ┌──────────────────────────────┐
 model scores ───────► │ API │ ───────────────► │ Worker (any number)          │
                       └─────┘   at-least-once  │ detect → live policy → apply │
                          ▲                     │        └ shadow policy (log) │
 "may this user go live?" │                     └──────────────┬───────────────┘
 other services ──────────┤                                    ▼ one transaction
                          │     ┌─────────────┐      ┌───────────────────────┐
                          └─────┤ Permission  │◄─────┤ Postgres              │
                                │ cache       │      │ review queue, strikes,│
 moderators ── claim, decide ───┤ (Redis)     │      │ appeals, outbox, audit│
                                └─────────────┘      └───────────────────────┘
```

| Part | What it does |
| --- | --- |
| **Machine moderation** | Blocklist matching that sees through `FR33 c.0.i.n.s`, comment floods, the same message from many accounts, reports from distinct viewers, model scores |
| **Policy as data** | All thresholds are in [`policies/live.yaml`](policies/live.yaml). A candidate policy runs in shadow on the same traffic, so its effect is known before it is switched on |
| **Human review** | Moderators claim the case with the nearest deadline. Claims are leases, so an abandoned case returns to the queue |
| **Penalty center** | Strikes add up along a ladder: warning → comment mute → LIVE suspension → ban. They expire after 90 days |
| **Appeals** | Overturning a strike also lightens later penalties that were harsher because of it. Nobody judges an appeal against a strike they issued |
| **Permissions** | `GET /v1/users/{id}/permissions`, cached, updated as soon as a penalty changes, and still correct when Redis is down |

## Try it

You only need Go 1.27+. `make dev` starts an embedded Postgres and an in-memory Redis.

```bash
make dev      # terminal 1
make demo     # terminal 2: scam, threat, review, mute, appeal, reversal
make test     # unit and integration tests with the race detector
make crash    # kill -9 a worker under load, then check every event
```

`docker compose up --build` runs one API and two workers on real Postgres and Redis.

## Does it hold up?

`make crash` sends 60,000 events, about 5% of them twice, to two worker processes and kills one with
`SIGKILL` partway through. It then checks in Postgres that every strike and review hit is
there exactly once. In one run the surviving worker took over 83 messages the dead one had
left unfinished, and the totals matched.

Measured on an 8-core M-series laptop with 8 GB RAM, with the load generator, API, worker,
Postgres and an **in-memory Redis stand-in** (miniredis) all sharing the machine:

| Scenario | Decision latency (ingest → commit) | Result |
| --- | --- | --- |
| Steady 2,000 events/s | p50 2 ms, p99 15 ms | all effects correct |
| Steady 5,000 events/s | p50 5 ms, p99 89 ms | all effects correct |
| Flat out, backlog capped at 3,000 | p50 191 ms, p99 434 ms | ~7,000/s; excess refused with `503` and retried |
| Flat out, two workers, one killed | p50 ~2.1 s, p99 ~4 s | ~10,000/s; nothing lost or doubled |

These show how the system behaves, not what it could do in production: a real Redis across
a network would give different numbers. Latencies cover flagged events, the ones that are
written to Postgres.

Matching a comment takes 2.7 µs whether the blocklist has 10 terms or 10,000 (`make bench`).

## API

Every call needs `Authorization: Bearer <token>`.

| Call | Role |
| --- | --- |
| `POST /v1/events` (1–500 events, safe to retry with the same ids) | service |
| `GET /v1/users/{id}/permissions`, `GET /v1/users/{id}/strikes` | service, moderator |
| `POST /v1/strikes/{id}/appeals` | service |
| `POST /v1/cases/claim`, `POST /v1/cases/{id}/resolve` | moderator |
| `GET /v1/appeals`, `POST /v1/appeals/{id}/decide` | moderator |
| `GET /v1/stats/rules`, `GET /v1/stats/shadow` (`?hours=24`) | moderator, admin |
| `GET /v1/dead-letters`, `POST /v1/dead-letters/retry` | admin |
| `GET /healthz`, `/readyz`, `/metrics` (Prometheus) | none; keep these internal |

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `DATABASE_URL`, `REDIS_URL` | required | |
| `API_TOKENS` | required for the API | `name:role:token,...` |
| `ROLES` | `api,worker` | run either or both |
| `ADDR` | `127.0.0.1:8080` | |
| `WORKER_CONCURRENCY` | `64` | events in progress per worker process |
| `MAX_BACKLOG` | `100000` | above this, ingestion answers `503` |
| `RETRY_AFTER_SECONDS` | `15` | when unfinished work is handed to another worker |
| `LIVE_POLICY`, `SHADOW_POLICY` | `policies/*.yaml` | |

Redis must run with `maxmemory-policy noeviction`, because it holds the queue.

## Deploy

On a server with Docker, 2 GB of RAM, and a domain pointing at it:

```bash
umask 077
t() { openssl rand -hex 24; }
cat > .env <<EOF
DOMAIN=moderation.example.com
DB_PASSWORD=$(t)
API_TOKENS=live:service:$(t),alice:moderator:$(t),bob:moderator:$(t),ops:admin:$(t)
EOF
docker compose -f docker-compose.yml -f docker-compose.prod.yml up -d --build
```

Create `.env` only once: changing `DB_PASSWORD` later does not change it in the existing
database. Caddy gets the HTTPS certificate and keeps `/metrics` and `/readyz` private.

CI tests every push to `main` and then publishes `ghcr.io/luongthehoang200/streamwarden`, tagged
`latest` and with the commit id. To update the server to it without building there:

```bash
git pull
export VERSION=latest   # or a full commit id, to pin or roll back
f="-f docker-compose.yml -f docker-compose.prod.yml"
docker compose $f pull && docker compose $f up -d --no-build
```

A new package on GitHub starts out private: make it public in its settings, or run
`docker login ghcr.io` on the server first.

[docs/DESIGN.md](docs/DESIGN.md) explains the decisions, their costs and the known limits.
