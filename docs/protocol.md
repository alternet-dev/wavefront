# Protocol

The bundle schema and the wire contract. This is the part that must not change
silently. The compatibility promise is stated in the
[stability declaration](#stability-declaration).

`wavefront` performs **zero inference**: the route → message binding is
materialized by the generator and loaded from the bundle manifest.

## The bundle

A directory the consumer generates and commits. `wavefront` loads it read-only
at boot. It holds one **layer** per contract version, plus the
operator-owned `resolution.yaml` at the root:

```
bundle/
  resolution.yaml            # operator-owned: per-version resolution overrides
  <contract-version>/        # one layer per version
    descriptors.binpb        #   proto FileDescriptorSet — this version's message shapes
    openapi.json             #   the frozen OpenAPI surface the version was cut from
    versions.yaml            #   the route bindings (one or more contracts)
    discriminators.yaml      #   OPTIONAL: discriminator wire-transform metadata (#132)
```

Normal `wavefront-bundle add` emits a layer once and refuses to overwrite
it. `add --force` explicitly replaces the layer for the same contract
version and can change its routes and message shapes. Keep published
contracts stable by reserving forced replacement for layers still in
development. When `resolution.yaml` is absent, every version routes to
the default backend with its body untouched.

The bundle lists contract versions from oldest to newest. `remove` and
`retire` use the same comparisons. Semantic versions follow semantic-version
precedence, so a prerelease comes before its release. A leading `v` is
accepted, and build metadata does not affect precedence. For other
comparisons, use the full names, comparing digit runs by numeric value
and other characters lexically. This keeps date-style names in
chronological order. Digit runs with the same numeric value have equal
precedence even when their leading zeros differ. The listing breaks ties
lexically by full name.

Mixed-name comparisons can conflict with semantic-version precedence.
The bundle lists semantic versions and other names by merging their
sorted lists, comparing the full names at the head of each list. `retire`
considers only layers strictly newer than the retiring layer. It chooses the
one with the lowest precedence, using the listing's lexical tie-break when
newer layers share precedence. Every layer that is older than or tied with
the retiring layer must compare strictly older than every candidate for
retirement's successor. Conflicts entirely beyond that successor do not
prevent the edit. `remove` requires the selected layer to compare strictly
older than every other layer.

The bundle root reserves the `.wavefront-tmp-` prefix for temporary edit
entries, including case variants. Names with that prefix are excluded from
layer discovery and packing. Both `add` and `add --force` reject those
version names.

Per-version proto packages are version-namespaced (the `wavefront.gen.v<version>`
convention) so layers are disjoint by construction. `bundle.Load` additionally
fails fast at boot if two layers contribute files into the same proto package —
a defense-in-depth check against the namespacing convention being violated, so
the merged `FileDescriptorSet` always has unambiguous name resolution.

## Layer manifest and resolution

Each layer's `versions.yaml` is a list of **bindings** — one entry per
`(route, method)` the layer's contract version covers, no transforms:

```yaml
version: 1                              # bundle-schema version
contracts:
  - contract_version: "2024-11"         # the contract a client speaks
    route: /v3/me/session               # path this contract binds (client URL + upstream URL)
    method: GET                         # HTTP method this contract binds
    request_message:  acme.v2024_11.SessionRequest   # FQ proto: decode the body into this
    response_message: acme.v2024_11.SessionResponse  # FQ proto: encode the reply from this
  - contract_version: "2024-11"         # same version, additional route bound at this layer
    route: /v3/items
    method: POST
    request_message:  acme.v2024_11.CreateItemRequest
    response_message: acme.v2024_11.Item
```

A layer may bind one route or many; all entries within a layer share the
same `contract_version` and differ by `(route, method)`. Two contracts
within or across layers binding the same `(contract_version, route,
method)` is invalid — the binding would be ambiguous.

`route`, `method`, `request_message`, `response_message` are the binding.
When generating a layer, `add` requires OpenAPI path keys to start with
`/`, contain no control characters and not end with whitespace. It encodes
each path as a YAML scalar with quoting as needed. The loader trims
surrounding whitespace from manifest routes.
Each binding maps an inbound request to exactly one upstream call, and
the inbound `(URL.Path, Method)` must match a contract's `(route, method)`
verbatim. A request that doesn't match any binding — unknown path, or known
path with a wrong method — returns `unknown_route` 404 (see the error
contract table). Each contract names exactly one method, so wrong-method
folds into the same 404 (no 405, no `Allow` header).

The operator-owned `resolution.yaml` at the bundle root overrides how a
version resolves — a `transform` shim, or a `route` to a named backend.
Optional `profile`, `tenant`, and `cohort` fields refine the version key:

```yaml
version: 1
overrides:
  - contract_version: "2024-11"         # the version this override applies to
    profile: mobile                      # optional exact-match selector
    transform:                          # mechanical stanzas applied to the body
      target: "2025-03"                 # optional: chain to another version's resolution
      request:
        - rename:  { from: displayName, to: display_name }
        - default: { field: locale, value: en-US }
      response:
        - optionalize: { field: avatar_url }
  - contract_version: "2023-05"
    tenant: partner-a                    # optional exact-match selector
    route:                              # ...or route this version to a named target
      target: legacy-backend
```

An override sets **exactly one** of `transform` or `route`. A selector field
must be non-blank when present. A selector-specific override matches only
when every selector it names exactly equals the corresponding configured
request-header value; unnamed selector axes are wildcards. A version-only
override (no selector fields) is the fallback. Two selector-specific
overrides that could match one request are invalid at bundle load, so runtime
resolution is never order-dependent. A selector-specific `transform.target`
continues through the target version's version-only resolution; it does not
silently carry selector rules across versions.

A `transform` whose `target` names another version **chains** — the proxy
applies each link's stanzas in turn, out to the version that terminates the
chain at a backend. A `route.target` names a backend from the deployment's
target table (`WAVEFRONT_TARGETS`); `WAVEFRONT_UPSTREAM_BASE_URL` is the
default target a version uses with no override.

### Typed discriminated unions

A discriminated `anyOf` / `oneOf` whose sibling `discriminator` carries an
explicit `mapping` of values to local `#/components/schemas/` references lowers
to a generated wrapper message holding a proto3 `oneof` — the client decodes a
typed variant instead of the opaque `google.protobuf.Struct` fallback. The
wrapper is nested in the containing message, named `<FieldNameCamelCase>Variant`,
and its single `oneof variant` carries one field per mapped member.

```yaml
# OpenAPI
PetEnvelope:
  type: object
  properties:
    pet:
      anyOf: [{ $ref: '#/components/schemas/Cat' }, { $ref: '#/components/schemas/Dog' }]
      discriminator:
        propertyName: petType
        mapping:
          cat: '#/components/schemas/Cat'
          dog: '#/components/schemas/Dog'
```

```proto
// generated
message PetEnvelope {
  PetVariant pet = 1;
  message PetVariant { oneof variant { Cat cat = 1; Dog dog = 2; } }
}
```

The two wire shapes differ: OpenAPI flattens the discriminator alongside the
member's fields (`{"petType":"cat","meow":"purr"}`), protojson wraps them
under the member key (`{"cat":{"petType":"cat","meow":"purr"}}`). Each layer that uses a
mapped discriminated union emits a `discriminators.yaml` sidecar; the proxy's
adapter reads it to transform between the two shapes on request decode
(protobuf → upstream) and response encode (upstream → protobuf).

```yaml
# <layer>/discriminators.yaml
version: 1
oneofs:
  - message: wavefront.gen.v2024_11.PetEnvelope.PetVariant
    property_name: "petType"
    mapping:
      "cat": cat
      "dog": dog
```

A discriminator with no `mapping` keeps the pre-#132 `Struct` lowering (the
implicit name-based mapping is ambiguous across the per-version proto
packages). Layers with no mapped discriminated unions emit no sidecar, so
bundles that don't need the construct stay byte-identical.

## Transform vocabulary

Mechanical only — no expressions, no code. Unknown verbs are refused at load
(strict decode, fail-fast):

- `rename { from, to }`
- `default { field, value }` — fill when absent or null
- `optionalize { field }` — tolerate absence
- `coerce { field, to }` — primitive type/representation change that preserves
  exact decimal values when converting between strings and numbers and leaves
  null unchanged. A converted number is written in plain form without trailing
  fraction zeros. For example, `1.50` becomes `1.5` and `1e-07` becomes
  `0.0000001`. A nonzero value written with an exponent keeps exponent notation
  if converting it to a double would overflow or round to zero, as with
  `1e309` or `1e-400`. If it rounds to a finite, nonzero double, Wavefront
  uses the original digits to produce the plain form. When converting from a
  string to a number, the transform accepts decimal notation with optional
  underscore separators between digits. It also accepts a hexadecimal
  floating-point string such as `0x1p4` if a double holds its value exactly.
- `route` — structural, not a body verb: the internal path a version binds to
  in its layer manifest, plus the named backend a `route` override in
  `resolution.yaml` selects.

Anything not expressible mechanically is out of scope (see Non-goals in
`concepts.md`); it does not belong in `wavefront`.

The four mechanical verbs operate on request/response body fields addressed by
the path grammar below.

### Path syntax

Each verb's `from` / `to` / `field` is a **path** into the request/response
JSON object. Grammar:

```
path    = segment ( "." segment )*
segment = name | name "[]"
name    = one or more UTF-8 bytes excluding "." and "["
```

Paths must end on a Name leaf (no trailing `[]`). Examples:

- `text` — top-level key.
- `data.user.email` — nested keys.
- `data[].createdAt` — per-element on an array.
- `groups[].members[].id` — nested arrays.

Per-leaf semantics: `rename` is leaf-only (the new name applies within the
same parent; cross-parent moves aren't supported). `default` auto-creates a
missing-or-null **object** intermediate along the path; an intermediate
that exists as a non-object or non-null is a contract violation and fails
the request. `optionalize {field: P}` covers every path whose first
segments equal P **by name** (the `[]` flag doesn't change coverage) — so
`optionalize {data}` covers `data.x`, `data[].y`, and `data.user.email`.
Missing array intermediates can't be auto-created; an empty array iterates
zero times (silent no-op).

At bundle load, paths are validated against the proto descriptors for the
**external-targeting** stanza fields — `rename.from`, `coerce.field`,
`optionalize.field` on request stanzas; `rename.to`, `default.field` on
response stanzas. `error_responses` stanzas (which transform declared error
bodies — see the upstream status dispatch below) validate those same
response-side fields against the message `error_messages` binds for that
status. Internal-targeting paths get only grammar validation; the live
upstream is the gate.

## Version negotiation

The client declares its contract version in
`WAVEFRONT_CONTRACT_VERSION_HEADER` (default `X-Api-Contract-Version`).
Missing / unknown / unsupported ⇒ a typed `unsupported_contract_version`
error (see the error contract below), never a silent best-guess.

## Codec negotiation

The external request and response representations are negotiated
independently. Both are descriptor-validated against the message names in the
resolved route binding and both become JSON at the internal backend boundary.

- A request with a body must send one `Content-Type` field with
  `application/protobuf` or `application/json`. Media-type matching is
  case-insensitive and permits parameters. Missing, repeated, or invalid
  fields, including comma-separated media types, return
  `unsupported_media_type` (415) before the body is read. When request framing
  indicates no body, the decoder falls back to protobuf.
- `Accept` selects the response representation from `application/protobuf` and
  `application/json`. The most specific matching range supplies each codec's
  weight. An omitted `q` means 1. Weights range from 0 through 1 with up to
  three decimal places, as specified in
  [RFC 9110 §12.4.2](https://www.rfc-editor.org/rfc/rfc9110.html#section-12.4.2).
  Wavefront skips ranges with invalid weights. If `Accept` is absent or
  permits both representations equally, the request codec wins. An empty
  `Accept` field or a list without a supported representation of positive
  weight returns `not_acceptable` (406).
- Request and response choices are independent: a JSON request may ask for a
  protobuf response, and the reverse is also valid.

For responses that pass the route gate, including 415 and 406 errors, `Vary`
lists `Accept`, `Content-Type`, and the configured contract version, profile,
tenant, and cohort header names. Shared caches can then distinguish requests
that select different codecs or contract shapes. If the upstream sends
`Vary: *`, wavefront preserves the wildcard.
The internal request always asks the backend for `application/json`; when it
has a body, that body is also sent as `application/json`.

JSON uses protobuf's JSON mapping for the binding's message descriptor.
Wavefront writes field keys under their JSON names and preserves explicitly
supplied values in JSON requests, success responses, and declared error
bodies. Explicit values include zero, false, empty strings, empty arrays,
empty objects, and null. When flattening a mapped discriminated union for the
backend, Wavefront adds or replaces the discriminator property with the active
member's tag. Explicit nulls on the union's member keys count as unset when
flattening. A wrapper with no active member becomes an empty object. Other
omitted fields stay omitted. When wrapping a backend response, Wavefront keeps
the discriminator property only if the selected member declares it. Mapped
unions inside `google.protobuf.Any` use the wrapped protobuf JSON shape in both
directions. The backend must supply that shape in its responses.

Malformed JSON, unknown fields, or values incompatible with the descriptor
return `decode_failed` on requests.

Wavefront writes 64-bit protobuf integers as JSON numbers in backend requests
from either codec and in JSON responses, including list items, map values, and
resolved extensions.
It accepts both numbers and quoted numbers when reading these fields. Use a
request `coerce` transform with `to: string` when the backend needs the string
representation.

Untyped JSON values, such as open objects, unconstrained schemas, and untagged
unions, retain their numeric digits between a JSON client and the backend. For
protobuf clients, these numbers use double precision as defined by
`google.protobuf.Value`.

Successful and contract-declared typed responses use the negotiated response
codec. Wavefront-originated failures keep the fixed protobuf
`wavefront.v0.Error` envelope described below, including failures that occur
before a codec can be negotiated.

The same handler negotiates codecs and resolves contract versions for
HTTP/1.1, h2c, HTTP/2 over TLS, and HTTP/3.

## Profile, tenant, and cohort selectors

After version negotiation, `wavefront` reads the optional profile, tenant,
and cohort headers configured by `WAVEFRONT_PROFILE_HEADER`,
`WAVEFRONT_TENANT_HEADER`, and `WAVEFRONT_COHORT_HEADER` (defaults
`X-Wavefront-Profile`, `X-Wavefront-Tenant`, and `X-Wavefront-Cohort`). A
missing or blank optional selector simply cannot match a rule that names it;
it does not produce a negotiation error. These values are opaque bundle keys,
not authentication or authorization claims.

## Error contract

The error contract is **stable** — iterated additively, never broken (that
stability is the entire point of `wavefront`).

**Success** has no envelope or wrapper: the reply is the negotiated protobuf or
JSON representation shaped exactly by the contract's `response_message`.

### Wavefront-originated failures

Failures in negotiation, decode, or transport — distinct from a backend domain
error — return:

- a proper **HTTP status** (table below),
- correctly-set **standard headers** — `Content-Type`, and `Retry-After` where
  semantically valid,
- an extension header **`X-Wavefront-Error: <code>`** (machine-readable; an old
  client simply ignores it),
- **`X-Wavefront-Contract-Version`** on *every* response (success and error),
- a body that is a fixed, version-independent **`wavefront.v0.Error { code,
  message }`** protobuf message — decodable even when negotiation failed,
  because the type never varies.

| `X-Wavefront-Error` | HTTP | Standard headers | Trigger |
|---|---|---|---|
| `unsupported_contract_version` | 400 | `Content-Type` | version header missing / unknown / unsupported |
| `decode_failed` | 400 | `Content-Type` | client body fails to decode into `request_message` |
| `not_acceptable` | 406 | `Content-Type`, `Vary` | request `Accept` permits neither `application/protobuf` nor `application/json` |
| `unsupported_media_type` | 415 | `Content-Type`, `Vary` | a request with a body fails the `Content-Type` requirement before the body is read |
| `request_body_too_large` | 413 | `Content-Type` | inbound body exceeds `WAVEFRONT_MAX_BODY_BYTES` |
| `upstream_timeout` | 504 | `Content-Type`, `Retry-After` | upstream exceeds `WAVEFRONT_REQUEST_TIMEOUT_MS` |
| `upstream_error` | 502 | `Content-Type` | upstream unreachable / reply un-encodable / capability ceiling (see below) / undeclared status under `strict: true` |
| `upstream_status` | (upstream's status) | `Content-Type`; `Retry-After` preserved verbatim for 429 | upstream returned an undeclared non-success status under a non-strict contract — the upstream's status and a UTF-8-coerced relay of the upstream body are returned as the `wavefront.v0.Error` aid envelope |
| `transform_failed` | 422 | `Content-Type` | a request transform verb can't apply — well-formed request, unprocessable under this contract's mapping |
| `transform_failed` | 502 | `Content-Type` | a response transform verb can't apply — live internal shape drifted from the bundle's response stanzas |
| `internal_error` | 500 | `Content-Type` | a panic in the request path or other unrecoverable fault inside wavefront itself; the recovered panic value and stack are logged, never sent on the wire |
| `unknown_route` | 404 | `Content-Type` | no contract binds the inbound request's `(path, method)`; wrong-method folds in (no 405, no `Allow` header) because each contract names exactly one method |
| `request_header_timeout` | 408 | `Content-Type` | the client did not finish request headers within `WAVEFRONT_READ_HEADER_TIMEOUT_MS` |
| `expectation_failed` | 417 | `Content-Type` | the client sent an `Expect` value other than `100-continue` |
| `request_header_too_large` | 431 | `Content-Type` | request headers exceeded the server header limit |
| `unavailable` | 503 | `Content-Type`, `Retry-After` | the proxy path received a request before the bundle finished loading at boot; a short `Retry-After` hint is attached so clients back off briefly |

No client library is shipped: a client checks the HTTP status; structured
handling (reading the header or decoding `wavefront.v0.Error`) is the
consumer's own choice.

### Upstream status dispatch

The upstream's status determines how wavefront shapes the response.

**200–203 (success).** Status preserved, body = the encoded `response_message`.
Success transforms run.

**204/205 (no content).** Status preserved, no body. Wavefront does not encode
an empty `response_message`; the protocol contract is that 204/205 carry no
body.

**Capability ceiling: 206/207/208/226 and all 3xx.** Hard `upstream_error` 502
at every strictness, regardless of any declared binding. These are wire features
wavefront does not model: 206 (partial content / range), 207/208 (WebDAV),
226 (IM Used / delta encoding), and redirects. Upstream redirects are not
followed (`http.Client.CheckRedirect` returns `http.ErrUseLastResponse`), so a
3xx reaches the proxy as a final response and falls into this ceiling.

**Declared (route, status) — typed error response.** When a `versions.yaml`
`error_messages` stanza binds the upstream's status to a proto message, the
response is a first-class typed contract response: the upstream's status is
preserved, the body is the bound message encoded in the negotiated response
codec from the upstream JSON, no `X-Wavefront-Error` header is set, and
`X-Wavefront-Contract-Version` is set — exactly like a 2xx success. The
declared-error body does not run the 2xx-scoped `response` transforms; it runs
the per-status `error_responses` transforms instead (below).

**Transforming declared error bodies.** A `resolution.yaml` `transform` may
carry an `error_responses` map — numeric status → the same four verbs
(`rename`, `default`, `optionalize`, `coerce`) — applied only to declared
`(route, status)` bodies, scoped per status and chained across versions like
the `response` stanzas. Each status's ops are validated at load against that
status's bound `error_messages` message. Undeclared statuses take the aid
envelope, which carries no typed body to transform; keying `error_responses`
on an undeclared status or a non-numeric key is refused at load.

```yaml
# resolution.yaml — transform a declared error body, per status
overrides:
  - contract_version: "2024-11"
    transform:
      error_responses:
        "409":
          - rename: { from: detail, to: message }
```

**Undeclared + `strict: true` — hard 502.** When the upstream returns a status
not declared in `error_messages` and the contract carries `strict: true`, the
response collapses to a hard `upstream_error` 502. This protects consumers from
unexpected shapes in strict contracts.

**Undeclared + non-strict — aid envelope.** When the upstream returns a status
not declared in `error_messages` and the contract is non-strict (the default),
the response preserves the upstream's status, sets
`X-Wavefront-Error: upstream_status`, and relays the upstream body verbatim
(UTF-8-coerced) as the `wavefront.v0.Error.message` field. This is an opaque
debugging aid — the body is the aid envelope, not a contract type. For 429, the
upstream `Retry-After` (if any) is preserved verbatim.

**Declaring error types in `versions.yaml`.** The `error_messages` map binds
non-success statuses to proto message types drawn from the layer's descriptor
set. A status cannot be 2xx (success shapes belong to `response_message`) or
a capability ceiling. Unresolvable message names are refused at load.

```yaml
contracts:
  - contract_version: "2024-11"
    route: /v3/items
    method: POST
    request_message:  acme.v2024_11.CreateItemRequest
    response_message: acme.v2024_11.Item
    error_messages:
      "409": acme.v2024_11.ConflictError
      "422": acme.v2024_11.ValidationError
    strict: true          # undeclared statuses collapse to 502, not aid-relayed
```

The generator writes `error_messages` automatically from a layer's OpenAPI
non-success response schemas; the operator may also add or override entries
manually.

### Disambiguating shared statuses

The same HTTP status can fire for different reasons; `X-Wavefront-Error` is
the discriminator.

| HTTP | Wavefront-originated | Upstream-originated |
|---|---|---|
| 404 | `unknown_route` — no contract binds `(path, method)` | typed response (if declared) or `upstream_status` aid — upstream returned 404 |
| 422 | `transform_failed` — a request transform verb couldn't apply | typed response (if declared) or `upstream_status` aid — upstream returned 422 |
| *(declared status)* | — | no `X-Wavefront-Error` — a contract-declared typed response |

A client that branches on HTTP status alone will conflate these; one that
reads `X-Wavefront-Error` separates wavefront-originated from
upstream-originated cases and detects typed contract responses by the absence of
the header.

### Stdlib-boundary statuses

Go's `net/http` request reader can fail **before** any wavefront handler runs.
For `417` and `431`, the data-plane listener preserves the stdlib parser,
intercepts `net/http`'s replies before they reach the client, and replaces each
with the normal wire-error envelope. For `408`, `net/http` closes the
connection without writing a reply; the listener synthesizes a new `408`
wire-error envelope when it observes the header-read timeout. Because no
`http.Request` is available at that point, `X-Wavefront-Contract-Version` is
`unknown`.

| HTTP | `X-Wavefront-Error` | Cause |
|---|---|---|
| 408 Request Timeout | `request_header_timeout` | slow client failed to send headers within `WAVEFRONT_READ_HEADER_TIMEOUT_MS` |
| 417 Expectation Failed | `expectation_failed` | non-`100-continue` `Expect:` header |
| 431 Request Header Fields Too Large | `request_header_too_large` | request headers exceed `net/http`'s `MaxHeaderBytes` limit |

Occurrences remain surfaced as the Prometheus counter
`wavefront_stdlib_boundary_total`, labelled by the captured status code or
`unknown` when no status line was observed before the connection closed.

### Response header invariant

`X-Wavefront-Contract-Version` is set on every response, success or error. On
pre-negotiate failures (route-gate miss, panic recovery, `not_acceptable`,
`unsupported_media_type`, `unavailable`), wavefront echoes the raw client
`X-Api-Contract-Version` header value, or the literal `unknown` if the client
sent none. Only this response header echoes raw values — the metric label and
structured log line stay at bundle-known versions so the Prometheus cardinality
stays bounded.

### CORS

wavefront is browser-facing but does not own CORS — the upstream is the single
source of truth. A CORS preflight (`OPTIONS` with `Origin` +
`Access-Control-Request-Method`) is forwarded to the default upstream and its
response relayed, bypassing routing and the codec; it never 404s as an unbound
route. For a negotiated request, wavefront copies the upstream's
`Access-Control-*` headers after reading the response body and merges its
`Vary` tokens with the codec and contract selector headers. A negotiation
failure, an unreachable upstream, or a failure to read the upstream body
therefore leaves the browser without upstream CORS headers. If transforming
or encoding the reply fails after the read, the error retains those headers
and the browser can read it when the upstream policy permits.

## Stability declaration

**Status: stable.** Bundle schema version 1 and the client-facing wire contract
described in this document are compatibility surfaces, not implementation
details. This declaration applies from the first wavefront release that
contains it; it is independent of wavefront's pre-1.0 product version.

### Stable surfaces

The **bundle-schema promise** covers:

- the layer layout and the roles of `descriptors.binpb`, `openapi.json`,
  `versions.yaml`, and `resolution.yaml`;
- the version 1 fields, accepted values, defaults, validation rules, and
  semantics of `versions.yaml` and `resolution.yaml`; and
- the transform verb names, path grammar, and verb semantics.

The **wire-contract promise** covers:

- the request media type, contract-version negotiation, and route/method
  matching rules;
- success and non-success status dispatch, protobuf body selection, and the
  no-body rule for 204/205;
- the meanings of `X-Wavefront-Error` and
  `X-Wavefront-Contract-Version`, including when each is present; and
- the `wavefront.v0.Error` field numbers and types, existing error-code
  meanings and HTTP status mappings, and the documented standard headers.

Operational configuration, metrics, logs, CLI presentation, and the internal
JSON shape spoken to an upstream are not part of these two stability surfaces.
The human-readable `wavefront.v0.Error.message` text is diagnostic, not a
machine-readable contract; clients branch on status, headers, and `code`.

### Compatible evolution

Within bundle schema version 1, a bundle that conforms to the documented schema
remains valid and keeps the same meaning in later readers. Existing files,
fields, accepted values, defaults, transform verbs, and validation semantics
are not removed, renamed, repurposed, or tightened for conforming inputs.
Compatible additions may introduce optional fields, accepted values, or
transform verbs; a bundle that does not use the addition behaves as before. A
deprecated version 1 field or verb remains accepted for the lifetime of
version 1.

Compatibility runs from an older bundle to a newer runtime. The loader uses
strict YAML decoding, so the reverse is deliberately not promised: an older
runtime can reject a bundle that uses a field or verb introduced by a newer
release. It fails at load rather than ignoring an instruction. Upgrade the
runtime before generating a bundle that uses a newly introduced schema
feature; keeping `wavefront` and `wavefront-bundle` on the same release is the
simple rule.

The wire contract evolves additively. New response headers, error codes,
statuses for new failure classes, and protobuf fields may be added. Existing
ones keep their meanings and are not reused. Clients must ignore unknown
response headers and protobuf fields and treat an unknown, non-empty
`X-Wavefront-Error` (and its matching `Error.code`) as a generic
wavefront-originated failure. Those rules let an older client continue to
interoperate with a newer runtime.

Fixing behavior that contradicts this document is not a contract break.
Changing undocumented byte serialization, header order or casing, diagnostic
text, or behavior for an input the schema already rejects is also outside the
promise.

### Breaking evolution

A breaking bundle change requires a new schema version; version 1 is never
reinterpreted in place. A breaking wire change requires a separately
identifiable wire version and a documented migration path; it does not silently
replace the contract above. Deprecation by itself does not permit removal from
an existing version.

The `wavefront.v0.Error` wire message is declared canonically at
[`proto/wavefront/v0/error.proto`](../proto/wavefront/v0/error.proto). It is
gated by `buf breaking` in CI against `trunk`, so a breaking edit to the
proto is mechanically refused. The in-code descriptor in
`internal/wireerror/errorproto.go` is pinned to this file by
`internal/wireerror/proto_consistency_test.go` — the two cannot drift apart
without a test failure. Strict bundle decoding and the explicit schema-version
check provide the corresponding fail-fast boundary for bundle changes;
semantic compatibility remains a review requirement.
