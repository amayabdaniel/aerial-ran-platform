# Error-swallow sweep

A recurring habit in this codebase: an error discarded into a zero value, an
empty slice, a default struct, or a `nil` that reads as absence — surfacing as a
successful-looking wrong answer. This is the full swept list across all 8
modules, with a triage verdict for each.

**Triage rule:** a swallow is *actionable* if the plausible-wrong answer drives a
decision — someone bills on it, provisions on it, or makes an operational/security
call from it. Actionable ones get fixed; the rest are named here so they are not
rediscovered.

## Fixed

| # | Location | Swallow | Wrong answer | Verdict | Commit |
|---|----------|---------|--------------|---------|--------|
| 1 | `svc-aerial-billing/internal/billing/billing.go` MyMonth | any DB error → zero rollup | every user reads `$0.00` during an outage | actionable (billing) | a47a615 |
| 2 | `svc-aerial-subscriber/internal/service/sim.go` Create | Open5GS `Upsert` error dropped | 201 with an "active" SIM a UE can't attach with | actionable (provisioning) | 78193be |
| 3 | `svc-aerial-ran-control/internal/ranctl/ranctl.go` Status | `CountDocuments` error → 0 | `subscribers: 0` reads as an empty network | actionable (operational) | 18437aa |
| 4 | `svc-aerial-subscriber/internal/service/sim.go` Suspend & Terminate | `open5gs.Delete` error dropped | 204 "suspended"/"terminated" for a line the UE can still attach with | actionable (security + billing) | d7ad500 |
| 5 | `svc-aerial-iam/internal/service/iam.go` Refresh (reuse detection) | `RevokeFamily` error dropped | returns `ErrTokenReuse` ("family revoked") while the compromised family stays valid | actionable (security) | 476b508 |
| 6 | `svc-aerial-iam/internal/service/iam.go` Signup (duplicate check) | `GetUserByEmail` error dropped, **and the repo returned a non-nil pointer with it** | `ErrUserExists` for an address nobody has registered — a free signup refused with a message no retry clears | actionable (correctness + UX) | `service/signup_lookup_failure_test.go`, `repository/nil_on_error_test.go` |

## Reviewed — actionable, not yet fixed (follow-ups)

_None._

Previously the last actionable item was #5 (iam Refresh reuse-detection
swallowing `RevokeFamily`): on a revoke failure the service now fails closed and
returns `ErrReuseRevokeFailed` (→ 500 `reuse_revoke_failed`) instead of a clean
"reuse handled". The window is narrow (needs a live reuse attack plus a DB
failure on the revoke), but a security control that fails silently is exactly
the kind that should fail loud.

The 2026-12-11 re-run then found #6, which this sweep's own greps could not
see — see **Method**. Its shape is worth stating separately, because it is the
one that makes a discarded error dangerous rather than merely untidy:

> `GetUserByEmail` allocated `u := &model.User{}` *before* the query, scanned
> into it, mapped only `pgx.ErrNoRows` to `(nil, ErrUserNotFound)`, and ended
> `return u, err`. On every other failure the caller received a **non-nil
> pointer to a half-scanned struct alongside a non-nil error**. `Signup`
> discarded the error and tested the pointer, so any lookup failure read as
> "this email is taken".

A discarded error is usually a zero value that reads as absence. Here it was a
non-zero value that read as *presence*, which is why no existing test caught
it: the service's `fakeRepo` returns `(nil, ErrUserNotFound)` on a miss and had
no failure mode at all, so every fake lookup failure was kinder than the real
one. Fixed on both layers — the service distinguishes "no such user" from
"could not find out" and fails loud before any write; the repository now
returns a nil pointer with every error, so a future caller that tests the
pointer cannot resurrect it.

## Reviewed — not actionable (intentional / durable / inert)

- **`svc-aerial-messaging/.../messaging.go`, `Service.Send`** — discards
  the JetStream publish error. The message row is already committed to Postgres
  (source of truth) and surfaces on the next Inbox poll, so live fan-out is a
  best-effort optimization, not a lost message. Not actionable.
- **`svc-aerial-messaging/.../messaging.go`, `Handler.stream`** — `_ = msg.Ack()`. JetStream is
  at-least-once; a missed ack means redelivery, not loss. Not actionable.
- **`svc-aerial-esim/internal/service/esim.go`, `ESIM.Cancel`** — `_ = s.prov.Cancel(...)`. The eSIM is marked cancelled locally regardless; the Airalo adapter's
  `Cancel` is a documented no-op and the mock just drops in-memory state. Low
  cost risk; revisit only if a provider with real cancellation billing is wired.
- **`svc-aerial-ran-control/internal/gnb/gnb.go`, `toView`** — `NestedString/…`
  `(value, found, err)` triples ignore `found`/`err`. These read optional fields
  off CRs we created; a missing field correctly defaults (e.g. phase → "Pending").
  Not an error-into-wrong-answer; intentional optional extraction.
- **`lib-aerial-go/respond/respond.go`, `JSON`** — `_, _ = w.Write(...)`. A failed
  write means the client already disconnected; nothing actionable remains.
- **`lib-aerial-go/timeout/timeout.go`, `bufferedWriter.commit` and
  `bufferedWriter.timedOut`** — `_, _ = b.inner.Write(...)` (×2). Both are the
  terminal write of the response to the real `ResponseWriter`: `commit` flushes
  the buffered handler body, `timedOut` writes the 504 envelope. A failed write
  at that point means the client is already gone and there is no later step to
  skip — same shape as `respond.JSON` above. Note the *other* discard in this
  file is deliberate and is not this class: `bufferedWriter.Write` returns
  `(len(p), nil)` once `expired` is set, reporting bytes as written that are
  dropped on purpose, so a handler still running after the deadline does not
  treat the drop as an I/O error. That one is a documented lie to the handler,
  not a swallowed error, and the reason is in the code comment.
- **`svc-aerial-ran-control/internal/ranctl/ranctl.go`, `New`** — `if err == nil`
  around the boot-time Mongo ping. Deliberate best-effort init (the service must
  start even if Open5GS lags); the count path (#3) now reports the outage.

- **`claims, _ := jwt.FromContext(...)`** in `billing.me`/`billing.org`,
  `messaging` and `provision` handlers — `FromContext` returns `(*Claims, bool)`
  and the `bool` is dropped, so a miss would be a nil-pointer dereference on the
  next line, not a wrong answer. Unreachable as wired: `runner.authSkipPaths`
  leaves only `/metrics`, `/v1/health` and `/v1/ready` unguarded and none of
  these services adds to `Opts.AuthSkipPaths`, so the middleware rejects the
  request before the handler runs. **Becomes actionable the moment a handler
  path is added to `Opts.AuthSkipPaths`** — the public route would then panic
  into a 500 (caught by `recover`) instead of returning 401. If that happens,
  check the `bool`.
- **`req, _ := http.NewRequestWithContext(...)`** in `esim/provider/airalo.go`
  (×2) and `ranctl.go` — errors only on a malformed method or URL, both
  compile-time constants here; a failure would be a nil-request panic at the
  first `Do`, not a plausible wrong answer. Inert.
- **`body, _ := io.ReadAll(res.Body)` / `buf, _ := json.Marshal(...)`** in
  `airalo.go` and `messaging.Send` — read for an error message or marshal a
  struct with no unmarshalable field. A truncated error string is not a wrong
  answer that drives a decision. Inert.

## Method

Swept with: `grep 'if err == nil'`, err-branch-returns-default, and
`_ =`/`_, _ =` discards across `svc-aerial-*` + `lib-aerial-go`, excluding
harmless shutdown/close/rand/io.Copy. Re-run those greps after adding code that
touches an external dependency (DB, Mongo, NATS, k8s API) — that boundary is
where this habit recurs.

**2026-12-11 — the method had a blind spot, now closed.** The `_ =`/`_, _ =`
prong is anchored at the start of a statement, so it only ever matched a
*discard-only* line. It never saw the far more common Go shape where the value
is kept and the error dropped:

```sh
# the prong that was missing (value kept, error dropped)
git grep -nIP ',\s*_\s*:?=' -- 'svc-aerial-*' 'lib-aerial-go' ':!*_test.go' \
  | grep -vP '^\S+:\d+:\s*_(,\s*_)*\s*='   # drop what prong 3 already covers
```

The counts, so a re-runner can tell drift from a real change: the bare `grep -P`
matches **23** lines (2026-12-15; **21** at the 2026-12-11 sweep), of which **6**
(`respond.JSON`'s `w.Write`, `iam`'s `rand.Read`, `messaging.Send`'s
`js.Publish`, `ranctl`'s `io.Copy`, and the two `bufferedWriter` writes added by
this branch) the original `_ =` prong already catches. That leaves **17** of the
new shape — unchanged from 2026-12-11, and **18** before the commit that fixed
#6, because finding #6 was the eighteenth and it was the one actionable swallow
in that whole re-run.

**Reading the drift correctly matters more than the totals.** Bare went 21 → 23
and the filtered figure did not move, which is the signature of new code adding
only prong-3-shaped discards — not of the sweep going stale. Both new lines came
in with this branch's `timeout` middleware and are classified above. Compare the
*filtered* number first: it is the one that tracks the shape this prong exists
to find. Everything the sweep had found until
then was an `_ =` discard; the bug that mattered was an `existing, _ :=`. All of
them are classified above or in **Fixed**; re-run this prong too, not just the
original three.

A second lesson from #6, for whoever re-runs this: a swallow's danger is set by
what the callee returns *alongside* the error, which no grep shows. `(nil, err)`
makes a discarded error read as absence; `(non-nil, err)` makes it read as
presence, and presence is what gets acted on. When a hit is a value-plus-error
discard, open the callee and check what the value is on the error path.
