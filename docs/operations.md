# Operations

Running `wavefront` in production. Pure HTTP, stateless; the same image runs
single-instance for dev and N-replica for prod with no extra coordination.

## Replicas

`wavefront` is stateless — the bundle is immutable, loaded-once input, so
every replica is byte-identical. Run N replicas behind the ingress and scale
on CPU/RPS like any stateless HTTP service; there is nothing to coordinate
between them. Single-instance is fine for dev or low traffic; the same image
goes to an N-replica pool unchanged.

## Upstreams

`WAVEFRONT_UPSTREAM_BASE_URL` is the default backend target;
`WAVEFRONT_TARGETS` registers named targets as comma-separated `name=url`
pairs. A contract version reaches a named target via a `route` override in
the bundle's `resolution.yaml`; with no override it uses the default. So one
`wavefront` pool can front several backends — an old contract routed to a
legacy service while current contracts hit today's backend. Still exactly one
upstream call per request; routing is fixed at boot, no service discovery.

## Configuration

All via environment, read once at startup — see the table in
[README.md](../README.md#configuration). Required: `WAVEFRONT_BUNDLE_PATH`
and `WAVEFRONT_UPSTREAM_BASE_URL`.

## Bundle rollout

The bundle is loaded at boot from either its canonical directory or an
optional gzip-compressed tar archive produced by `wavefront-bundle pack`. A
packed archive is a derived delivery artifact: keep using the directory for
`add`, `remove`, `retire`, and consumer descriptor generation, then pack it
for an image or mount. The proxy decompresses an archive in memory during
load; it does not extract files onto disk. Expanded archive file content is
capped at 1 GiB; use the canonical directory directly for a larger bundle.

A missing, invalid, or malformed compressed bundle at boot is fatal —
`wavefront` refuses to start (fail-fast), so a bad bundle cannot take traffic.
Because replicas are stateless, a normal rolling deploy is a clean swap —
readiness gates on the bundle, so the load balancer does not send traffic to
a fresh pod until it has loaded.

For in-place updates without a redeploy, `wavefront` accepts `SIGHUP`: on
the signal it re-reads `WAVEFRONT_BUNDLE_PATH` and atomically swaps the
live bundle. A reload failure (malformed layer, dangling `resolution.yaml`
reference) is logged at error level and the previous bundle keeps serving —
the signal is non-destructive. In-flight requests finish against the
bundle they started under; the proxy reads the bundle pointer once per
request.

## Observability

- `GET /metrics` (on `WAVEFRONT_METRICS_ADDR`) — Prometheus. Two counters,
  both labelled by negotiated `contract_version` (or the literal `unknown`
  when negotiation has not resolved a real version):
  `wavefront_requests_total` (proxy requests handled), and
  `wavefront_errors_total` (`wavefront`-originated failures), additionally
  labelled by error `code` and a `transform_outcome` dimension that splits
  `transform_failed` into `request` vs `response`. A rising
  `wavefront_errors_total{code=…, contract_version=…}` is the headline
  signal an operator watches — a specific old cohort breaking against the
  current backend stands out by version, not just by code.
- `/health` (liveness) always returns 200 once the process is up;
  `/ready` (readiness) returns 200 only once a valid bundle is loaded, 503
  before. Both served on the metrics listener.
- The container image ships a built-in `HEALTHCHECK` that execs
  `wavefront probe --ready` — the binary GETs its own `/ready` (on the
  configured `WAVEFRONT_METRICS_ADDR`) and exits 0 only on a 200. The image is
  distroless (no shell, no wget/curl), so an exec-style shell healthcheck
  (`CMD-SHELL wget …`) cannot run in-container; inherit the built-in
  healthcheck, or probe the ops port from outside the container (a Kubernetes
  `httpGet` probe hits the port directly and needs no exec).
- Lifecycle events — config, bundle load, listen, shutdown — are logged as
  structured JSON.
- Distributed tracing is opt-in via `WAVEFRONT_TRACES_OTLP_ENDPOINT` (unset =
  disabled, zero overhead). When set, wavefront emits one `wavefront.proxy`
  span per request to that OTLP/HTTP collector, continuing the inbound W3C
  `traceparent` — the client's `traceparent`/`tracestate` are still forwarded
  untouched, so wavefront adds a span rather than terminating the trace. Each
  span carries `contract_version`, `target`, and `transform_outcome`
  attributes and a `service.name` resource (`WAVEFRONT_TRACES_SERVICE_NAME`,
  default `wavefront`); `WAVEFRONT_TRACES_SAMPLE_RATIO` in `(0,1]` sets the
  root-trace sample probability. Emission is non-blocking and best-effort: a
  full queue or a collector error drops the span, never the request.
- Every proxied request emits one structured `slog` line with
  `contract_version`, `route`, `target`, `resolution_kind`
  (`route` / `transform`), `upstream_status`, `outcome`, and `latency_ms`.
  Successful requests log at `info`; non-2xx upstream and pre-negotiate
  failures at `warn`; `transform_failed` at `error`. The same fields ship
  through any handler the operator configures via `slog.SetDefault`.
- Every response (success or error) carries `X-Wavefront-Contract-Version`,
  so an ingress log or client trace pins which version a request resolved
  against without help from the proxy.

## Common scenarios

- **Scale the pool.** Stateless, so horizontal scaling is whatever your
  orchestrator already does — HPA, manual `kubectl scale`, more replicas in
  Compose. New replicas come up, pass `/ready`, then take traffic.
- **Roll a new bundle.** Build or mount the new bundle and roll the
  `wavefront` processes. The fail-fast at boot catches a broken bundle
  before the rollout replaces healthy instances; standard rolling-deploy
  mechanics apply.
- **Add a new contract version.** Generate a new layer with
  `wavefront-bundle add`, commit, redeploy. `add` never rewrites existing
  layers — old versions keep working untouched.
- **Retire an old version.** `wavefront-bundle retire` scaffolds a
  transform-shim override in `resolution.yaml`; the operator fills the
  stanzas to re-point the retired version onto the current internal surface
  (a shim chains through newer versions to reach the live backend).
- **Route a version to a legacy backend.** Add the legacy backend to
  `WAVEFRONT_TARGETS`, then put a `route` override for that version in
  `resolution.yaml` selecting the named target. Other versions are
  unaffected; this is a per-version routing decision, not a deployment split.
- **Investigate a `transform_failed` spike.** Slice
  `wavefront_errors_total{code="transform_failed"}` by `contract_version`
  to find the affected cohort and by `transform_outcome` to see whether the
  client request or the upstream response is the failing side. Inspect that
  version's `resolution.yaml` entry — runtime transform failure usually
  means a source field is absent in the live payload or a `coerce` is
  impossible for the value.

## Symptoms → cause → fix

| Symptom | Cause | Fix |
|---|---|---|
| Process refuses to start | bad/missing bundle or required env unset | stderr logs the specific error; check `WAVEFRONT_BUNDLE_PATH`, `WAVEFRONT_UPSTREAM_BASE_URL` |
| Spike of `unsupported_contract_version` (400) | client header value not in the bundle | check the bundle has that version; check `WAVEFRONT_CONTRACT_VERSION_HEADER` matches between ingress and the proxy |
| Spike of `transform_failed` (422) on one version | a request stanza can't apply to live payloads | inspect that version's `resolution.yaml` entry; the source field is absent or unparseable |
| Spike of `transform_failed` (502) on one version | the live upstream shape drifted from that version's response stanzas | regenerate the bundle or update the version's response stanzas to the new shape |
| Spike of `upstream_timeout` (504) | upstream slow | raise `WAVEFRONT_REQUEST_TIMEOUT_MS` or fix the upstream |
| Spike of `upstream_error` (502) on one named target only | one backend is unreachable, returning a capability-ceiling status (206/207/208/226 or 3xx), or returning an undeclared status under a strict contract | other versions are unaffected; investigate that backend |
| Spike of `request_body_too_large` (413) | clients sending bodies > `WAVEFRONT_MAX_BODY_BYTES` | raise the cap or fix the client |
| Spike of `upstream_status` | upstream returning an undeclared non-success status (non-strict contract) — wavefront relays the status and body verbatim as the aid envelope; investigate the upstream, not wavefront |
| Spike of `unsupported_media_type` (415) | clients sending bodies without `Content-Type: application/protobuf` | check the client; the request envelope is the codec's media type |
| Spike of `unknown_route` (404) | client URL `(path, method)` not bound by any contract in the bundle | check the bundle's bindings; wrong-method folds here on purpose (no `Allow` header) |
| Spike of `internal_error` (500) | a handler panic recovered by middleware | check logs for the panic stack — this is always a bug |
| `unavailable` (503) on the proxy path at boot | request arrived before the bundle finished loading | `Retry-After: 1` hint; legitimate boot race, brief and self-healing |
| Non-zero `wavefront_stdlib_boundary_total` with a `408`, `417`, or `431` label | clients hitting `net/http`'s boundary (408 slow header / 417 bad `Expect` / 431 oversized headers) before the wavefront handler runs | tune `WAVEFRONT_READ_HEADER_TIMEOUT_MS` or check client behavior; wavefront returns the matching wire-error envelope |
| Non-zero `wavefront_stdlib_boundary_total` with an `unknown` label or a non-matching status label | a pre-handler connection closed without producing one of the three intercepted statuses (e.g., abrupt client disconnect mid-read or net/http wrote a non-intercepted status) | investigate client behavior; no wire-error envelope was sent for these cases |

## Publishing a release

Push the annotated `v*` tag from `trunk`. The hosted Release workflow builds
and publishes the two Linux CLI tarballs and the multi-architecture container
image. Wait until the tag's GitHub release is visible before uploading the
Apple Silicon macOS CLI from the maintainer's Mac.

Use a clean checkout and the Go version in `go.mod`. Authenticate `gh` with
access to publish release assets for `alternet-dev/wavefront`, then run:

```bash
tag=v0.8.0 # Replace with the release tag.
git fetch origin tag "$tag"
git switch --detach "$tag"
bash scripts/release/upload-macos.sh "$tag"
```

The script checks that `HEAD` matches the pushed tag and the checkout is clean.
It builds `wavefront-bundle` for `darwin/arm64`, then uploads the tarball and
its `.sha256` file to the existing release.

The script signals GitHub after both macOS files upload successfully. The
Linux tap job checks for both macOS files after the hosted release finishes
and again when it receives the upload notification. Once both files are
available and the tag's image manifest and GitHub release jobs have succeeded,
the tap job reads the three CLI checksums and publishes the Homebrew formula.
Tap updates run one at a time. The tap records the original tag-push workflow
run with each formula update. The job checks the highest run number recorded
in the formula's Git history, including when a maintainer has since edited the
formula. For an older formula without a recorded run, the job uses its
release URLs to look up the original tag-push run. The job stops before
editing the tap if it cannot identify that run. Only a later tag-push run
can update the formula, including for a maintenance release with a lower
version number. A notification retry leaves the published formula in place.

Download the two macOS files into the same empty directory and check the
archive before extracting it:

```bash
archive="wavefront-bundle-${tag}-aarch64-apple-darwin.tar.gz"
gh release download "$tag" --repo alternet-dev/wavefront \
  --pattern "$archive" --pattern "$archive.sha256"
shasum -a 256 -c "$archive.sha256"
```

For a Linux CLI download, put both files in `dist/` and run
`shasum -a 256 -c "dist/$archive.sha256"` from the parent directory, with
`archive` set to the Linux tarball's name.

If the upload fails, the script prints the directory containing both files.
Use `gh release upload` with the files still missing from the release, then
rerun `bash scripts/release/upload-macos.sh "$tag"` to notify GitHub. If the
script warns that the Homebrew notification failed, rerun the same command.
When both files are already attached, the script skips the build and upload
and sends the notification. The command exits successfully once both files
are attached, even if the notification fails.

## Failure modes

`wavefront`-originated failures map to typed errors per the
[error contract](protocol.md#error-contract):

| Condition | Behavior |
|---|---|
| Bad bundle or required env unset at boot | refuse to start (fail-fast) |
| Unknown / missing contract version | `unsupported_contract_version` (400) |
| Client body fails to decode into `request_message` | `decode_failed` (400) |
| Client body exceeds `WAVEFRONT_MAX_BODY_BYTES` | `request_body_too_large` (413) |
| Client body's `Content-Type` is not `application/protobuf` | `unsupported_media_type` (415) |
| Request URL `(path, method)` not bound by any contract | `unknown_route` (404) |
| Request transform verb can't apply | `transform_failed` (422) |
| Response transform verb can't apply | `transform_failed` (502) |
| Upstream non-success status declared in `error_messages` | typed contract response — status preserved, body = bound proto message, no `X-Wavefront-Error` |
| Upstream non-success status, undeclared, non-strict | `upstream_status` — status preserved, body = `wavefront.v0.Error` aid envelope relaying the upstream body; `Retry-After` relayed for 429 |
| Upstream non-success status, undeclared, `strict: true` | `upstream_error` (502) |
| Upstream capability ceiling (206/207/208/226) or 3xx, unreachable, or reply un-encodable | `upstream_error` (502) |
| Upstream exceeds `WAVEFRONT_REQUEST_TIMEOUT_MS` | `upstream_timeout` (504) |
| Bundle not yet loaded when a request arrives on the proxy path | `unavailable` (503) with a `Retry-After: 1` hint |
| Recovered handler panic | `internal_error` (500) |
| Slow header / oversized headers / non-`100-continue` `Expect:` | net/http stdlib boundary: `408 / 431 / 417`, intercepted at the data-plane listener and returned as the matching wire-error envelope; counted via `wavefront_stdlib_boundary_total` |
