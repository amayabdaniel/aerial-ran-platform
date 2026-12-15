# Dependency vulnerability audit

`govulncheck` against every module in the workspace. Update this file on every
rerun; the audit trail belongs in the repo, not in a session transcript.

## Latest run — 2026-12-15 (first run in this repo)

- **Tool:** `govulncheck v1.11.0`, DB `https://vuln.go.dev` (updated 2026-12-11)
- **Toolchain:** go1.27.5 (raised from no directive at all; see below)
- **Reachable before:** **27 in every one of the 8 modules**, from 7–8 modules
  plus the Go standard library
- **Reachable after:** **0 in all 8**

### What cleared them

| Fix | Why |
|---|---|
| `toolchain go1.27.5` in all 8 `go.mod` **and in `go.work`** | Most of the 27 were Go **standard library** findings. No dependency bump can clear those — only the toolchain that compiles the code. |
| `golang.org/x/net` → v0.64.0 | Several also had a vendored-`http2` trace through the stdlib, so the toolchain bump alone was not sufficient. |
| `golang.org/x/crypto` → v0.60.0, `golang.org/x/text` → v0.44.0 | |
| `google.golang.org/grpc` → v1.83.2 | |
| `github.com/jackc/pgx/v5` → v5.9.2 | |
| `github.com/golang-jwt/jwt/v5` → v5.2.2 (graph resolved v5.3.0) | |
| `github.com/go-chi/chi/v5` → v5.3.0 | |
| `github.com/klauspost/compress` → v1.20.2 | |
| `go.opentelemetry.io/otel` family → v1.47.0 | `otel`, `sdk`, `trace`, `metric`, and both `otlptrace` exporters move together. |

Verified: all 8 modules `go build ./...` clean and `go test ./...` green
(21 packages ok, 0 failures) under go1.27.5.

### The builder image has to move with the floor

`infra/dockerfiles/Dockerfile.svc` carried `ARG GO_VERSION=1.26`, which is now
below the floor. A toolchain floor above the builder image is not free: with
`GOTOOLCHAIN=auto` the image build silently downloads the newer toolchain into
the builder layer, and with `GOTOOLCHAIN=local` it refuses the build outright.
Either way the base stops describing what compiles the binary. Default raised to
`1.27.5`.

Note this one base is **not** digest-pinned, unlike the rest of the fleet, and
cannot be while the version is an `ARG`: a digest names one exact image, so it
cannot vary with the argument it is meant to parameterise. The build is
reproducible to a patch version here, not to a digest. If this repo later wants
digest-level reproducibility, the choice is between dropping the `ARG` and
resolving the digest per build in the caller.

### `go.work` is in the diff on purpose

`go.work` is **tracked** in this repo, and its `go`/`toolchain` lines
**override** every module's own `toolchain` directive for any build resolved
through the workspace. A floor set only in the `go.mod` files fixes the
container images — each service builds without the workspace — and leaves every
local `go build` and `go test` on the older stdlib.

Measured in voxpulse, same layout but with an *untracked* `go.work`: same tree,
same command, workspace active gave `go version` go1.27.1 and 19 stdlib
findings; `GOWORK=off` gave go1.27.5 and none.

## How to rerun

Per module. `go build ./...` or `govulncheck ./...` from the repo root fails
with *"directory prefix . does not contain modules listed in go.work"*, which is
not a result:

```sh
go install golang.org/x/vuln/cmd/govulncheck@latest   # with the Go on PATH
govulncheck -version                                  # must agree with `go version`
for d in lib-aerial-go svc-aerial-*; do ( cd "$d" && govulncheck ./... ); done
```

The version check is not ceremony: a `govulncheck` built by an older toolchain
cannot parse the newer stdlib and prints a **package-load error instead of a
count**. It does not report zero — but anything grepping the output for
vulnerability lines reads it as clean. That happened on the machine that ran
this audit.

Exit codes: `0` clean, `3` findings.

## Cadence

**Monthly**, and ad hoc after any `go get -u` or an advisory naming a direct
dep. Next due **2027-01-15**. The 95-day gap in `research-factory` is what put
22 reachable findings back into that tree after two consecutive clean runs:
*0 reachable is a statement about a date, not a property of the repo.*
