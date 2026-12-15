# AERIAL-RAN-PLATFORM

Private AI-native telecom platform. Small footprint (5–10 users). Built on **NVIDIA AI Aerial** (L1 GPU PHY) + **OpenAirInterface** (L2/L3) + **Open5GS** (5GC) + **FlexRIC** (Near-RT RIC) + a Go control plane on **k3d/k3s**.

Full research/design at `../AI_RAN_PRIVATE_TELECOM_RESEARCH.md` (~14.5K words). Read that for context. The tl;dr is in §10 of that doc.

## Architecture (control plane)

Go microservices on k3d (dev) / k3s (lab), Postgres schema-per-service, NATS Jetstream for events, OpenTelemetry everywhere. Mobile clients in Swift (iOS) + Kotlin (Android).

| Service | Port | Schema | Path Prefix | Responsibility |
|---------|------|--------|-------------|---------------|
| svc-aerial-iam            | 8081 | iam            | `/iam/v1/`        | OIDC, users, devices, JWT (Ory Kratos backend) |
| svc-aerial-subscriber     | 8082 | subscriber     | `/subscriber/v1/` | SUPI/IMSI/Ki registry; UDR-shadow for Open5GS; sysmoISIM provisioning |
| svc-aerial-esim           | 8083 | esim           | `/esim/v1/`       | Airalo/EMnify/Soracom adapter; LPA QR issuance; lifecycle webhooks |
| svc-aerial-provision      | 8084 | provision      | `/provision/v1/`  | Customer subscriptions, plan changes, top-ups |
| svc-aerial-ran-control    | 8085 | ranctl         | `/ran/v1/`        | Open5GS observer + **wavekube GNodeB CRUD** (declarative GPU cells); later FlexRIC xApp host |
| svc-aerial-billing        | 8086 | billing        | `/billing/v1/`    | CDR ingest → usage rollups → invoices |
| svc-aerial-messaging      | 8087 | messaging      | `/msg/v1/`        | E2E messaging over NATS Jetstream; presence |

Shared library: `lib-aerial-go` (bodylimit, env, envaudit, health, httplog, jwt, metrics, recover, respond, runner, secure, timeout, tracing). Checked against the directory listing in both directions by `runner.TestCLAUDEMD_LibPackageListMatchesTheDirectory`. This line used to name six directories that did not exist — `auth`, `cors`, `etag` and `ratelimit` still do not (cors lives inside `runner`; etag and a rate limiter are unwritten), and `secure`/`timeout` were created by the change that added this test — while omitting five that did.

## RAN plane (not the control plane)

| Component | Software | Compute | Notes |
|---|---|---|---|
| 5GC          | Open5GS v2.7.6 (Helm `towards5gs-helm`) | k3d pods | dev/Phase 0 |
| 5GC (prod)   | OAI CN5G (Helm `oai-cn5g-fed`)         | k3s pods | when paired with Aerial |
| gNB sim      | UERANSIM v3.2.8                         | k3d pods | Phase 0 |
| gNB real     | OAI gNB CU/DU (weekly tag pinned)       | bare metal | Phase 3 |
| L1           | NVIDIA Aerial CUDA-Accelerated RAN 26.1 | GPU bare metal (DGX Spark / GH200) | Phase 3 |
| O-RU         | Foxconn RPQN-7801 (n78 4T4R)            | hardware | Phase 3 |
| Near-RT RIC  | FlexRIC                                  | k3d pods | Phase 1 |
| Non-RT RIC   | O-RAN SC nonrtric                       | k3s pods (optional) | Phase 4 |

Open5GS, UERANSIM, FlexRIC are referenced via Helm — they do NOT live in this repo. Their values overlays live in `infra/helm/`.

## Code Structure (per Go service)

```
svc-aerial-{name}/
  cmd/server/main.go             # Entry, wiring, middleware chain
  internal/
    config/config.go             # Env loading (envconfig)
    handler/                     # HTTP handlers (thin — parse, validate, delegate)
    service/                     # Business logic
    repository/                  # PostgreSQL (pgxpool)
    model/                       # Domain types, validation, sentinel errors
    cache/                       # In-memory TTL where useful
  migrations/                    # SQL (numbered up/down)
  Dockerfile
  Makefile
  README.md
```

## Middleware Chain (all services)

```
recover → metrics → secure → cors → httplog → timeout → auth → bodyLimit → handler
```

Assembled by `runner.Handler`, named by `runner.ChainOrder()`, and checked against
this line by `runner.TestCLAUDEMD_MiddlewareChainMatchesTheCode`. Every middleware
also has a behavioural test proving it is in the chain and not merely imported
(`lib-aerial-go/runner/runner_chain_test.go`).

Timeout 15 s (`timeout.Default`; the request context carries the deadline AND the
middleware answers 504 itself if the handler ignores it); body limit 4 MiB
(`bodylimit.DefaultMaxBytes`).

`svc-aerial-messaging`'s WebSocket route `/v1/messages/stream` is exempt from the
timeout via `Opts.TimeoutExemptPaths` — it is meant to stay open, and the timeout's
buffering writer cannot be hijacked.

**Rate limiting is NOT implemented.** This line claimed "rate-limit 100 req/sec per
IP" for a middleware that did not exist. It is not a one-line addition: every
service sits behind the nginx gateway, so `r.RemoteAddr` is the gateway for all
traffic and a per-IP limiter keyed on it collapses into one global bucket, while
keying on `X-Forwarded-For` trusts a header any client can set unless the gateway is
known to overwrite it. That decision (which header, trusted on which deployments)
is why it is a separate change rather than part of the chain fix.

## Key Patterns

- **`respond.JSON/Error`**: pooled JSON responses; maps `context.Deadline` → 504, `context.Canceled` → 499.
- **Sentinel errors**: `model.ErrXxxNotFound`; check with `errors.Is()`.
- **Transaction support**: `repository.DBTX` + `TxBeginner` interface (events/payroll pattern from backend-log).
- **Background health**: `atomic.Bool` updated every 5s, not per-request DB ping.
- **HMAC request signing**: **not implemented.** `HMAC_SIGNING_KEY` / `HMAC_SKEW` are documented in `lib-aerial-go/envaudit` and read by nothing; there is no `hmacauth` package and no service applies such a middleware. Listed here because the env vars exist and will look wired to anyone who finds them.
- **Device-bound refresh tokens**: refresh tokens carry `device_id`, families with reuse detection.
- **NATS Jetstream contracts**: subjects in `core.event.*`; one consumer per service; retention by interest.
- **OTel auto-instrumentation**: all HTTP + DB calls; SDK pre-wired in `lib-aerial-go/tracing`.

## NATS Subjects (control plane)

```
core.event.subscriber.created/updated/deleted
core.event.esim.provisioned/topup/usage
core.event.session.started/ended      (from Open5GS SBI webhook adapter)
core.event.voip.call.started/ended    (CDR feed)
core.event.message.sent/delivered
core.event.ran.kpi                    (from FlexRIC xApp via KPM v3)
core.event.ran.policy.applied         (RC v1 actions taken)
core.event.ai.inference.requested/completed
core.event.alert.fired
```

## Spectrum / regulatory posture (default)

- Default test PLMN: **MCC=999 MNC=70** (per 3GPP TS 23.003, reserved for test networks)
- Phase 0: pure simulation in k3d — no RF
- Phase 1+: 6 GHz NR-U LPI (unlicensed) preferred; CBRS GAA n48 with SAS subscription as fallback (US)
- Colombia: only libre-uso bands (Res. ANE 711/2016) until MinTIC permiso pruebas técnicas issued
- See `docs/SPECTRUM.md` and §9 of research doc

## Two deployment modes

1. **Host-bound (fast dev loop)** — control-plane infra (Postgres/NATS/observability/nginx) in docker-compose, the 7 Go services as host processes via `make run-svcs`. Iterate quickly: rebuild one binary, restart it. Gateway on `:18080`. This is what `make all-up` brings up.
2. **Full Kubernetes (`make k8s-up`)** — everything runs *in* k3d under the `aerial` namespace: Postgres, NATS, a migrate Job, the 7 services (containerized), and the nginx gateway (NodePort 30080 → host `:18081`). Open5GS MongoDB is reached cross-namespace at `open5gs-mongodb.ran.svc.cluster.local`. Images are built locally (`Dockerfile.svc` with `GOWORK=off`) and imported into k3d — no registry. This is the production-shaped path and what Phase 3 (Aerial on GPU nodes) will extend.

Manifests: `infra/k8s/platform/{00-infra,10-migrate-job,20-services,30-gateway}.yaml`. Config in a ConfigMap + Secret (per-service DSNs live in the Secret because they embed the password). `make k8s-down` deletes the namespace.

## Testing

- **Unit tests** (no Docker): `make test-unit`. Pure logic only — JWT sign/verify/tamper/expiry, respond mapping, health checker, iam service flows (signup/login/rotation/reuse detection via a fake `Repo`), esim mock provider.
- **Integration tests** (needs Docker): `make test-integration`. Behind the `integration` build tag. Spin a throwaway Postgres via testcontainers, apply the real migrations, exercise the real repository SQL. Lives in `*_integration_test.go` per service that has an `internal/repository` package.
- Services expose a `Repo` interface in their `service` package ("consumer defines the interface") so logic is testable with fakes; the concrete `*repository.Postgres` satisfies it.
- Coverage focus is the security-critical + business-logic packages, not glue (`cmd/server`, `config`, middleware wiring). Current: jwt ~95%, iam service ~82%, health ~95%, respond ~88%.
- Run a single module: `cd svc-aerial-iam && GOWORK=$(pwd)/../go.work go test ./...`
- Integration uses `GOWORK=off` because testcontainers deps live in each module's own go.mod.

## CI

`.github/workflows/ci.yml` exists but is **NOT auto-pushed** (limited Actions minutes). Push manually to enable. Jobs: build+vet+unit (race), govulncheck, and integration (workflow_dispatch only).

## Commands

```sh
# Bring up dev stack (postgres, nats, otel, prom, grafana, loki, jaeger)
make up

# Run migrations
make migrate

# Bring up k3d cluster + Open5GS + UERANSIM
make k3d-up
make ran-up

# Check Open5GS health
make ran-health

# Run all unit tests
make test-unit

# Run all integration tests (testcontainers)
make test-integration

# Daily: stack up + tests + security scan
make daily

# Tear everything down
make down k3d-down
```

## Conventions

1. **NEVER commit secrets.** `.env` is gitignored; use `.env.example` to document keys.
2. **Module-gated features**: each new endpoint set requires a `module` flag on the org; `auth.RequireModule("module_name")` middleware enforces.
3. **All multi-table writes use transactions** (`TxBeginner` pattern).
4. **Sentinel errors only** — never string-compare errors.
5. **Handlers are thin**: parse → validate → service → respond.
6. **OTel everywhere**: every external call gets a span; gRPC + HTTP + DB auto-instrumented.
7. **Prom metrics on `/metrics`**: RED + DB pool gauges. RAN KPIs to ClickHouse via OTel exporter.
8. **Spanish UI text** when user-facing (CO operator UX).
9. **Currency**: COP integer cents; `FormatCOP()` helper for display.
10. **DON'T copy production patterns blindly** from `../backend-log`; this is a smaller team with different SLOs. Keep services lean.

## Observability

**Live today** (dev compose + k8s):
- Prometheus `/metrics` — **RED + DB-pool gauges**. RED:
  `http_requests_total{service,method,path,status}`, `http_request_duration_seconds`,
  `http_in_flight_requests`, wired via `metrics.Middleware` (the `status` label
  carries the error dimension). DB pool: `db_pool_{acquired,idle,total,max}_conns`
  + `db_pool_acquire_wait_seconds_total`, via a scrape-time collector
  (`metrics.RegisterDBPool`) that reads pgxpool `Stat()` on scrape — not per
  request. Both sets carry a `service` label and are wired in all 7 services. Pool
  saturation is invisible in RED (it surfaces only as rising latency with no
  cause), so these gauges are the signal that points at it.
- OTel **traces** → OTel Collector → Jaeger (dev). Services install a
  TracerProvider only — no OTLP *metrics* are sent, so the collector's metrics
  pipeline and its `otel-collector:8889` scrape carry no application metrics.
- Slow query log >200 ms — Postgres `log_min_duration_statement=200`, set in both
  `docker-compose.yml` and the k8s manifest.
- Prometheus also scrapes the Postgres exporter and NATS `/varz`.

**Claimed previously but NOT present — wire before relying on them:**
- **Grafana dashboards are not provisioned** — `otel/grafana/{dashboards,provisioning}`
  are empty (0 files); Grafana boots with none. There is no build-info metric, so
  no rollout-style always-false alert exists either (there are no alert rules).
- **Loki has no log shipper** — Loki runs but there is no Promtail/Alloy, so it
  ingests nothing; service logs go to stdout via slog only.

**Phased (not built, correctly deferred):**
- DCGM exporter for GPU (Phase 3) · Aerial Sample Apps exporter for L1 KPIs (Phase 3)
- KPM v3 → FlexRIC xApp → NATS → ClickHouse (Phase 2+)

## Mobile clients

- iOS: `mobile/ios/` (Swift, SwiftUI, URLSession + Apollo for GraphQL, WebRTC.framework, CallKit/PushKit)
- Android: `mobile/android/` (Kotlin, Compose, Ktor, WebRTC, ConnectionService)
- Both consume the same gRPC-Web gateway via `svc-aerial-iam`.

## Reference docs

- `../AI_RAN_PRIVATE_TELECOM_RESEARCH.md` — full research / design / cost / spectrum
- `docs/DEV_RUNBOOK.md` — local setup
- `docs/PHASE_0.md` — Phase 0 checklist
- `docs/PHASES.md` — full phased roadmap
- `docs/SPECTRUM.md` — regulatory posture

## Hard rules (read before edits)

- NEVER push `.github/workflows/*.yml` without explicit user confirmation (limited Actions minutes).
- NEVER include `Co-Authored-By` in commits.
- Single-line commit messages; no trailers.
- Don't commit binary RF captures (`.pcap`, `.iq`, `.sigmf-*`) — gitignored.
- Don't commit Ki/OPc keys — use Vault or `.env` (gitignored).
- Don't ship Aerial proprietary binaries in this repo — link to NGC.
