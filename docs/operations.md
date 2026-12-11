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

## Inbound protocols

`WAVEFRONT_PROTOCOL_INBOUND` selects one data-plane mode:

| Mode | TCP listener | UDP listener | TLS files |
|---|---|---|---|
| `http1` (default) | plaintext HTTP/1.1 | — | — |
| `h2c` | plaintext HTTP/1.1 + prior-knowledge HTTP/2 | — | — |
| `https` | TLS HTTP/1.1 + HTTP/2 (ALPN) | — | required |
| `https+h3` | TLS HTTP/1.1 + HTTP/2 (ALPN) | HTTP/3 on the same address | required |

TLS modes require `WAVEFRONT_TLS_CERT_FILE` and `WAVEFRONT_TLS_KEY_FILE`.
The files are loaded at startup; a missing or invalid pair is fatal. Certificate
issuance, renewal, and rotation are operator responsibilities, so replacing a
pair requires restarting the process. The ops listener remains plaintext on
`WAVEFRONT_METRICS_ADDR` in every mode.

For `https+h3`, publish both TCP and UDP for `WAVEFRONT_LISTEN_ADDR`. HTTPS
responses carry `Alt-Svc` for the configured port so capable clients can move
to HTTP/3. Direct HTTP/3 clients may connect without first fetching that
advertisement.

Service-mesh h2c with prior knowledge needs only the mode switch:

```bash
WAVEFRONT_PROTOCOL_INBOUND=h2c ./wavefront
```

A direct-edge container serving HTTPS and HTTP/3 needs the same container port
published for both transports:

```bash
docker run --rm \
  -p 8080:8080/tcp -p 8080:8080/udp \
  -e WAVEFRONT_PROTOCOL_INBOUND=https+h3 \
  -e WAVEFRONT_TLS_CERT_FILE=/run/wavefront/tls.crt \
  -e WAVEFRONT_TLS_KEY_FILE=/run/wavefront/tls.key \
  -e WAVEFRONT_BUNDLE_PATH=/etc/wavefront/bundle \
  -e WAVEFRONT_UPSTREAM_BASE_URL=http://core-api:9000 \
  -v /operator/tls:/run/wavefront:ro \
  -v $(pwd)/bundle:/etc/wavefront/bundle:ro \
  ghcr.io/alternet-dev/wavefront:latest
```

The port in `Alt-Svc` is taken from `WAVEFRONT_LISTEN_ADDR`. Publish that same
port externally; deployments that remap it should have their edge overwrite
`Alt-Svc` with the externally reachable UDP port.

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
- `wavefront_stdlib_boundary_total` is available in the dedicated `http1`
  inbound mode only. Its status-line detector is deliberately not attached to
  multiplexed h2c or encrypted TLS/QUIC connections. Requests that reach the
  handler retain the regular request and error metrics in every mode.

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
  layers by default. The `.wavefront-tmp-` prefix and its case variants are
  reserved for temporary edit entries. Loading, packing, retirement, and
  removal exclude those names from the set of versions. `add --force`
  stages the replacement before publishing it. It uses atomic directory
  exchange where available. With ordinary renames it moves the old layer
  to a reserved name at the bundle root and attempts to restore it if
  installation fails. If the rollback rename also fails, the error gives
  the backup's location. Once directory reads can proceed, loads and packing
  use the backup while the live layer is absent, and the next edit restores it.
  If the new layer was installed before the interruption, reads use the
  new layer. Recovery lets editors with write access to the bundle root
  continue once the live layer is in place. The owner can clean up any
  reserved files that the recovering editor lacked permission to delete.
- **Retire an old version.** `wavefront-bundle retire` scaffolds a
  transform override in `resolution.yaml` targeting the next newer version.
  The version must have no existing override, including any rule scoped
  to a tenant, profile, or cohort. The command preserves other versions'
  overrides and comments. Fill the request and response stanzas to map
  the retired contract onto the current internal surface.
- **Remove the oldest version.** `wavefront-bundle remove` removes its
  layer and its overrides from `resolution.yaml`. If a remaining override
  targets that version through `transform.target`, the command identifies
  the override so you can change it before retrying. Both commands validate
  the proposed bundle before publishing their edits. On Unix, they preserve
  the mode and group of an existing `resolution.yaml` and transfer its owner
  to the staged file when permitted. On Linux, they also preserve the file's
  POSIX access ACL. If the system refuses the owner change
  and the manifest is writable by the editor's group, the editor owns the
  replacement and the shared group retains access. Save manual routing edits
  before running either command and wait for it to finish before saving again.
  The commands recheck the manifest before publication and ask you to retry
  if they detect a concurrent save. Replacing an existing manifest requires
  write access to that file. Creating a manifest also requires that the name
  still be available at publication. On Windows, the CLI installs a new
  manifest using an exclusive rename that needs no hard links. The rename
  still needs runtime verification on exFAT.
  Removal stages a new manifest only when it deletes overrides. Once the
  layer moves, directory loads and packing use the staged manifest when
  the live manifest still matches the original hash in the removal record.
  They check the staged manifest's hash and compare its contents with the
  edit derived from the live manifest, including edits staged by earlier
  CLI revisions that handled comments on shared anchors differently. If
  packing reports a missing manifest during a concurrent edit, let the
  edit finish and retry. Once publication is confirmed, recovery accepts
  later saves that leave a valid bundle with no references to the removed
  version. If publication is unconfirmed and the live manifest differs
  from the recorded revisions, recovery retains the backup for restoration.
  If publication fails, the command attempts to restore the layer. If the
  rollback rename also fails, the error gives the staging location of the
  backup. A new retirement or removal validates against the layers and
  manifest that readers see before finishing an interrupted removal. A
  refusal leaves the earlier recovery state intact. To publish the pending
  removal, the editor needs to read the staged manifest and have write
  access to the bundle root and live manifest. A private staged manifest
  can require the interrupted editor to run the recovery.
  Recovery publishes a fresh copy of the validated edit using the live
  manifest's current access metadata. It copies Unix mode and group,
  preserves ownership when permitted, and copies the POSIX access ACL on
  Linux. If the recovering editor lacks permission to clean up a stage
  owned by another editor, recovery can clear the record and succeed.
  The stage's owner can then clean up the reserved backup.
  If recovery reports a manifest mismatch,
  move the backup layer from the named staging directory back to its live
  path before retrying. The retry clears the abandoned record and its
  staging directory before starting a new removal with the current
  manifest. Other backup cleanup failures after publication identify the
  affected path in the error.
- **Recover an interrupted edit using the portable directory lock.**
  The CLI uses a `held` subdirectory in `.wavefront-tmp-edit-lock` on
  platforms without advisory locks and when the filesystem reports that
  `flock` on Unix or `LockFileEx` on Windows is unsupported.
  Loads and packing read from the directory they opened and continue while
  `held` exists. They ask you to retry if an edit changes the
  bundle during the read. Other edits fail while `held` exists. If it
  remains after an interruption, confirm that no editor is running, delete
  only that subdirectory, and retry the edit.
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
| Spike of `not_acceptable` (406) | client `Accept` excludes both supported response codecs | request `application/protobuf`, `application/json`, or a matching wildcard |
| Spike of `unsupported_media_type` (415) | clients sending bodies without a supported `Content-Type` | send `application/protobuf` or `application/json` for the request envelope |
| Spike of `unknown_route` (404) | client URL `(path, method)` not bound by any contract in the bundle | check the bundle's bindings; wrong-method folds here on purpose (no `Allow` header) |
| Spike of `internal_error` (500) | a handler panic recovered by middleware | check logs for the panic stack — this is always a bug |
| `unavailable` (503) on the proxy path at boot | request arrived before the bundle finished loading | `Retry-After: 1` hint; legitimate boot race, brief and self-healing |
| Non-zero `wavefront_stdlib_boundary_total` with a `408`, `417`, or `431` label in `http1` mode | clients hitting `net/http`'s boundary (408 slow header / 417 bad `Expect` / 431 oversized headers) before the wavefront handler runs | tune `WAVEFRONT_READ_HEADER_TIMEOUT_MS` or check client behavior; wavefront returns the matching wire-error envelope |
| Non-zero `wavefront_stdlib_boundary_total` with an `unknown` label or a non-matching status label in `http1` mode | a pre-handler connection closed without producing one of the three intercepted statuses (e.g., abrupt client disconnect mid-read or net/http wrote a non-intercepted status) | investigate client behavior; no wire-error envelope was sent for these cases |

## Publishing a release

Push an annotated `v*` tag pointing to a commit in `trunk` history. The hosted
Release workflow verifies that ancestry before building the Linux CLI
tarballs or the multi-architecture container image. CI, the image build,
and the CLI build use the Go patch version in `go.mod`.

The image tag is the Git tag, with `-` in place of characters that image tags
do not allow. For example, the image for `v1.2.3+build.1` is tagged
`v1.2.3-build.1`. Only the highest stable version tagged on `trunk` is eligible
for `latest`. Rerunning a release compares the published tarballs and SHA-256
checksum files with the rebuilt files, uploads missing files, and fails on any
difference. That comparison runs before the image tags are published, and the
GitHub Release is created after them.

After the image and GitHub Release are published, the workflow queues
Homebrew formula updates one at a time. The image, GitHub Release, and tap
all classify any tag containing a hyphen as a prerelease, including
`v0.11.0+build-2`. The tap skips incoming prerelease and malformed tags. It
updates for a higher numeric version and for the stable release of an installed
prerelease with the same numeric version.

Only maintainers can push a release tag. GitHub runs the Release workflow
from the tagged commit. The `trunk` check, the `latest` rule, the Homebrew
version check, and the shared queues apply only to tags on commits that include
them. The `trunk` check catches a release tagged from the wrong commit by
mistake.

GitHub Actions reruns use the original tag's workflow and are available for up
to 30 days after the initial run. The last release run before the Homebrew
version check, for `v0.7.4` on June 15, 2026, is outside that window. See the
[GitHub Actions rerun rules](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs)
and the [`v0.7.4` release run](https://github.com/alternet-dev/wavefront/actions/runs/27580363595).

The first publish requires an absent formula path. For later publishes,
the workflow requires the URL and version declarations to match the
renderer’s format, including indentation and double quotes. It reads the
installed tag from the release archive URLs, including older macOS tarball
URLs. The source URL and any explicit version must agree with that tag.
Invalid Ruby syntax, unsupported URL or version declarations, disagreeing
tags, a missing archive URL, and symlinks or unexpected path types stop the
update before it requests tap write access. The syntax check and version
read run without executing the formula.
The formula downloads a Linux archive on Linux and builds the tagged source
on Apple Silicon Macs.

### Build the CLI on macOS

Install Git and the Go toolchain specified in `go.mod` at the release tag.
In a checkout of `alternet-dev/wavefront`, select the release tag and build the
CLI:

```bash
tag=v0.7.4 # Replace with the release tag you want to build.
git fetch origin tag "$tag"
git switch --detach "$tag"
CGO_ENABLED=0 go build -ldflags='-s -w' -trimpath -o wavefront-bundle ./cmd/wavefront-bundle
```

Run `./wavefront-bundle` to see the available commands.

### Verify a Linux CLI download

Download the archive and its checksum into the same directory and run
verification from that directory:

```bash
tag=vX.Y.Z # Replace with the release tag.
target=x86_64-unknown-linux-gnu # Use aarch64-unknown-linux-gnu for ARM64.
archive="wavefront-bundle-${tag}-${target}.tar.gz"
download_dir=$(mktemp -d)
gh release download "$tag" --repo alternet-dev/wavefront --dir "$download_dir" \
  --pattern "$archive" --pattern "$archive.sha256"
(cd "$download_dir" && shasum -a 256 -c "$archive.sha256")
```

For older releases whose checksum includes `dist/`, put both files in a
`dist/` subdirectory and verify the checksum from its parent directory.

## Failure modes

`wavefront`-originated failures map to typed errors per the
[error contract](protocol.md#error-contract):

| Condition | Behavior |
|---|---|
| Bad bundle or required env unset at boot | refuse to start (fail-fast) |
| Unknown / missing contract version | `unsupported_contract_version` (400) |
| Client body fails to decode into `request_message` | `decode_failed` (400) |
| Client body exceeds `WAVEFRONT_MAX_BODY_BYTES` | `request_body_too_large` (413) |
| Client's `Accept` excludes protobuf and JSON | `not_acceptable` (406) |
| Client body has no supported `Content-Type` | `unsupported_media_type` (415) |
| Request URL `(path, method)` not bound by any contract | `unknown_route` (404) |
| Request transform verb can't apply | `transform_failed` (422) |
| Response transform verb can't apply | `transform_failed` (502) |
| Upstream non-success status declared in `error_messages` | typed contract response — status preserved, body = negotiated representation of the bound message, no `X-Wavefront-Error` |
| Upstream non-success status, undeclared, non-strict | `upstream_status` — status preserved, body = `wavefront.v0.Error` aid envelope relaying the upstream body; `Retry-After` relayed for 429 |
| Upstream non-success status, undeclared, `strict: true` | `upstream_error` (502) |
| Upstream capability ceiling (206/207/208/226) or 3xx, unreachable, or reply un-encodable | `upstream_error` (502) |
| Upstream exceeds `WAVEFRONT_REQUEST_TIMEOUT_MS` | `upstream_timeout` (504) |
| Bundle not yet loaded when a request arrives on the proxy path | `unavailable` (503) with a `Retry-After: 1` hint |
| Recovered handler panic | `internal_error` (500) |
| Slow header / oversized headers / non-`100-continue` `Expect:` in `http1` mode | net/http stdlib boundary: `408 / 431 / 417`, intercepted at the data-plane listener and returned as the matching wire-error envelope; counted via `wavefront_stdlib_boundary_total` |
