# Client integration

Building a consumer — frontend, backend service, or anything else — that calls
a `wavefront`-fronted backend. The bundle a consumer holds (the same one the
proxy loads) is the contract; the consumer derives its message types from it
and writes a thin HTTP layer in whatever language it ships in.

Consumers generate message types with their language's protobuf toolchain and
supply their own HTTP layer. Both use the same pinned contract version.

## The bundle is the contract

A bundle is a directory the consumer commits and `wavefront` loads read-only:

```
bundle/
  resolution.yaml            # operator-owned: per-version resolution overrides
  <contract-version>/        # one immutable layer per contract version
    descriptors.binpb        #   proto FileDescriptorSet — this version's message shapes
    openapi.json             #   the frozen OpenAPI surface this version was cut from
    versions.yaml            #   the route bindings for this contract
```

`descriptors.binpb` is a standard protobuf `FileDescriptorSet`. Any language
with protobuf support — TypeScript, Go, Python, Java, Rust, C# — can read it
with its native protoc plugin. The bundle plus the wire contract below is
everything a consumer needs.

See [protocol.md](protocol.md) for the bundle schema; see
[concepts.md](concepts.md) for vocabulary.

## What a consumer needs per request

A consumer that wants to call route `R` with method `M` needs four facts from
the bundle's `versions.yaml`:

| Field | Where | What it is |
|---|---|---|
| `route` | layer's `versions.yaml` entry | HTTP path on the wavefront proxy |
| `method` | same entry | HTTP method |
| `contract_version` | same entry (and the layer dir name) | the value to send in `X-Api-Contract-Version` |
| `request_message` / `response_message` | same entry | fully-qualified protobuf message names |

A single layer's `versions.yaml` entry, abbreviated:

```yaml
- contract_version: "2024-11"
  route: /v3/items
  method: POST
  request_message:  wavefront.gen.v2024_11.CreateItemRequest
  response_message: wavefront.gen.v2024_11.CreateItemResponse
```

### Wire envelope

- Request body: the `request_message` encoded as protobuf bytes or protobuf
  JSON.
- Request `Content-Type`: `application/protobuf` or `application/json`. It is
  required when the request carries a body and selects the request decoder.
- Optional request `Accept`: a weighted list containing
  `application/protobuf` and/or `application/json`; it selects the response
  encoder independently. When omitted, the response follows the request codec
  (or protobuf for a bodyless request).
- Request must carry `X-Api-Contract-Version: <contract_version>`.
- A deployment may also resolve a request by optional `X-Wavefront-Profile`,
  `X-Wavefront-Tenant`, and `X-Wavefront-Cohort` headers (or operator-configured
  replacements). Send them only when the selected bundle defines a matching
  resolution rule; they are opaque values, not credentials.
- Response on success (2xx): the `response_message` encoded in the negotiated
  representation, with its matching `Content-Type`.
- Response on `wavefront`-originated failure: a `wavefront.v0.Error` protobuf,
  always `Content-Type: application/protobuf`, plus an
  `X-Wavefront-Error: <code>` extension header. This fixed envelope also covers
  failures that happen before codec negotiation.
- Every response (success or error) carries `X-Wavefront-Contract-Version`
  echoing the negotiated (or raw) contract version.

The full error contract is in [protocol.md](protocol.md#error-contract); the
canonical `wavefront.v0.Error` declaration is at
[`proto/wavefront/v0/error.proto`](../proto/wavefront/v0/error.proto).

### Non-2xx responses

Non-2xx responses fall into three categories. Inspect `X-Wavefront-Error` to
distinguish them:

**No `X-Wavefront-Error` header — typed contract error.** The upstream returned
a status declared in the bundle's `error_messages` map. Decode the body in the
negotiated response codec as the message bound to that `(route, status)` — it
is a first-class contract type, not a wavefront envelope. Look up the message
name from the layer's `versions.yaml` `error_messages` entry for the received
status.

**`X-Wavefront-Error: upstream_status` — aid envelope.** The upstream returned a
status not declared in `error_messages` (and the contract is non-strict). The
body is a `wavefront.v0.Error` protobuf; its `message` field carries an
opaque relay of the upstream body (UTF-8-coerced) as a debugging aid. The HTTP
status is the upstream's own. For 429 responses, the upstream `Retry-After` (if
present) is preserved verbatim.

**Any other `X-Wavefront-Error` value — wavefront-originated failure.** The
failure is an infrastructure-layer event (decode failure, route miss, timeout,
etc.), not a backend domain error. Decode the body as `wavefront.v0.Error` and
read `code` for the specific failure type. Full table in
[protocol.md](protocol.md#error-contract).

## Generating message types

Install `protoc` and select the layer for the version your client sends in
`X-Api-Contract-Version`. Each command below uses the `2024-11` layer
created by `wavefront-bundle add`. Its descriptor set contains the source
named `wavefront/gen/2024_11.proto`. Pass that name as the final argument
to `protoc`. The compiler reads the source from the descriptor set, so the
client only needs the bundle.

To find the source names for another layer, decode its descriptor set and
read the `name` at the start of each `file` entry.

```bash
protoc --decode=google.protobuf.FileDescriptorSet google/protobuf/descriptor.proto \
  < ./bundle/core-api/2024-11/descriptors.binpb
```

List each application source you want to generate as a separate argument.
The language runtime supplies well-known types such as `google.protobuf.Struct`.

### TypeScript

Install the generator in the consumer project and put it on the build
script's search path.

```bash
npm install --save-dev @bufbuild/protoc-gen-es
npm install @bufbuild/protobuf
export PATH="$PWD/node_modules/.bin:$PATH"
```

```bash
mkdir -p src/gen
protoc --descriptor_set_in=./bundle/core-api/2024-11/descriptors.binpb \
  --es_out=./src/gen --es_opt=target=ts,import_extension=none \
  wavefront/gen/2024_11.proto
```

`src/gen/wavefront/gen/2024_11_pb.ts` exports the message types and the
schema constants used by `@bufbuild/protobuf` to encode and decode them.

### Go

Install `protoc-gen-go` and put the installed binary on `PATH`. The example
uses a consumer module named `example.com/myapp`. Set the `M` mapping to
your module's generated package because `add` emits language-neutral
descriptors without a `go_package` option.

```bash
go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
```

```bash
mkdir -p gen
protoc --descriptor_set_in=./bundle/core-api/2024-11/descriptors.binpb \
  --go_out=./gen --go_opt=paths=source_relative \
  --go_opt=Mwavefront/gen/2024_11.proto=example.com/myapp/gen/wavefront/gen \
  wavefront/gen/2024_11.proto
```

The generated package imports the `google.golang.org/protobuf` runtime.

### Python

Use protoc's built-in Python generator and install the `protobuf` runtime
in the consumer environment.

```bash
mkdir -p gen
protoc --descriptor_set_in=./bundle/core-api/2024-11/descriptors.binpb \
  --python_out=./gen \
  wavefront/gen/2024_11.proto
```

The module is `gen/wavefront/gen/2024_11_pb2.py`. Its name begins with a
digit, so the HTTP example loads it with `importlib.import_module`.

### Rust

Install the Prost generator and put `protoc-gen-prost` on `PATH`.

```bash
cargo install protoc-gen-prost
```

```bash
mkdir -p src/generated
protoc --descriptor_set_in=./bundle/core-api/2024-11/descriptors.binpb \
  --prost_out=./src/generated --prost_opt=flat_output_dir \
  wavefront/gen/2024_11.proto
```

The generated `.rs` file uses the `prost` runtime. The HTTP example includes
that file in a module under the consumer's `src/` directory.

### Other languages

Use the same descriptor set and source arguments with your generator's
output flag, such as `--java_out` or `--csharp_out`.

## The HTTP layer

This is the part `wavefront` does not generate. The shape is identical
across languages: build the request message, marshal, POST with two headers,
decode the response, branch on status.

### TypeScript

```typescript
import { create, toBinary, fromBinary } from "@bufbuild/protobuf";
import {
  CreateItemRequestSchema,
  CreateItemResponseSchema,
} from "./gen/wavefront/gen/2024_11_pb";

const WAVEFRONT_URL = "https://api.example.com";
const CONTRACT_VERSION = "2024-11";

export async function createItem(name: string): Promise<{ id: string }> {
  const req = create(CreateItemRequestSchema, { name });
  const body = toBinary(CreateItemRequestSchema, req);

  const resp = await fetch(`${WAVEFRONT_URL}/v3/items`, {
    method: "POST",
    headers: {
      "Content-Type": "application/protobuf",
      "X-Api-Contract-Version": CONTRACT_VERSION,
    },
    body,
  });

  const bytes = new Uint8Array(await resp.arrayBuffer());
  if (!resp.ok) {
    const code = resp.headers.get("X-Wavefront-Error") ?? "unknown";
    throw new Error(`wavefront ${resp.status} ${code}`);
  }
  return fromBinary(CreateItemResponseSchema, bytes);
}
```

For structured error handling on non-2xx responses, branch on
`X-Wavefront-Error`:

- **header absent** — a declared typed error: look up the status in
  `versions.yaml` `error_messages` to find the bound proto type, then decode
  `bytes` as that type.
- **`upstream_status`** — an undeclared upstream status (non-strict): decode
  `bytes` as `wavefront.v0.Error`; the `message` field is an opaque relay of
  the upstream body.
- **any other value** — a wavefront-originated failure: decode `bytes` as
  `wavefront.v0.Error` and surface `code` to the caller.

### Go

```go
package itemclient

import (
    "bytes"
    "fmt"
    "io"
    "net/http"

    "google.golang.org/protobuf/proto"

    itemspb "example.com/myapp/gen/wavefront/gen"
)

const (
    wavefrontURL    = "https://api.example.com"
    contractVersion = "2024-11"
)

func CreateItem(name string) (*itemspb.CreateItemResponse, error) {
    body, err := proto.Marshal(&itemspb.CreateItemRequest{Name: name})
    if err != nil {
        return nil, fmt.Errorf("marshal: %w", err)
    }

    req, err := http.NewRequest("POST", wavefrontURL+"/v3/items", bytes.NewReader(body))
    if err != nil {
        return nil, err
    }
    req.Header.Set("Content-Type", "application/protobuf")
    req.Header.Set("X-Api-Contract-Version", contractVersion)

    resp, err := http.DefaultClient.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()

    raw, err := io.ReadAll(resp.Body)
    if err != nil {
        return nil, err
    }
    if resp.StatusCode/100 != 2 {
        return nil, fmt.Errorf("wavefront %d %s",
            resp.StatusCode, resp.Header.Get("X-Wavefront-Error"))
    }

    var out itemspb.CreateItemResponse
    if err := proto.Unmarshal(raw, &out); err != nil {
        return nil, fmt.Errorf("unmarshal: %w", err)
    }
    return &out, nil
}
```

### Python

```python
from importlib import import_module

import requests

items_pb2 = import_module("gen.wavefront.gen.2024_11_pb2")

WAVEFRONT_URL = "https://api.example.com"
CONTRACT_VERSION = "2024-11"


def create_item(name: str) -> items_pb2.CreateItemResponse:
    req = items_pb2.CreateItemRequest(name=name)
    body = req.SerializeToString()

    resp = requests.post(
        f"{WAVEFRONT_URL}/v3/items",
        data=body,
        headers={
            "Content-Type": "application/protobuf",
            "X-Api-Contract-Version": CONTRACT_VERSION,
        },
    )

    if not resp.ok:
        code = resp.headers.get("X-Wavefront-Error", "unknown")
        raise RuntimeError(f"wavefront {resp.status_code} {code}")

    return items_pb2.CreateItemResponse.FromString(resp.content)
```

### Rust

```rust
use prost::Message;
use reqwest::header::{HeaderMap, HeaderValue};

mod generated {
    include!(concat!(env!("CARGO_MANIFEST_DIR"), "/src/generated/wavefront.gen.v2024_11.rs"));
}
use generated::{CreateItemRequest, CreateItemResponse};

const WAVEFRONT_URL: &str = "https://api.example.com";
const CONTRACT_VERSION: &str = "2024-11";

pub async fn create_item(name: String) -> Result<CreateItemResponse, Box<dyn std::error::Error>> {
    let req = CreateItemRequest { name };
    let mut body = Vec::with_capacity(req.encoded_len());
    req.encode(&mut body)?;

    let mut headers = HeaderMap::new();
    headers.insert("Content-Type", HeaderValue::from_static("application/protobuf"));
    headers.insert("X-Api-Contract-Version", HeaderValue::from_static(CONTRACT_VERSION));

    let resp = reqwest::Client::new()
        .post(format!("{}/v3/items", WAVEFRONT_URL))
        .headers(headers)
        .body(body)
        .send()
        .await?;

    if !resp.status().is_success() {
        let code = resp.headers().get("X-Wavefront-Error")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("unknown");
        return Err(format!("wavefront {} {}", resp.status(), code).into());
    }

    let bytes = resp.bytes().await?;
    Ok(CreateItemResponse::decode(bytes)?)
}
```

The pattern is the same in any HTTP-capable language: marshal, POST with the
two headers, branch on status, unmarshal.

## Insulating from contract-version churn

The contract version is in the layer directory name (`bundle/core-api/2024-11/`)
and propagates into the generated files' paths. A consumer that imports
directly from version-suffixed paths re-points every callsite when the
version bumps. A re-export shim concentrates the change in one file.

TypeScript:

```typescript
// src/api/index.ts — the only file that knows the contract version
export {
  CreateItemRequestSchema,
  CreateItemResponseSchema,
} from "../gen/wavefront/gen/2024_11_pb";

export const CONTRACT_VERSION = "2024-11";
```

Every other file imports from `src/api`. Bumping the contract version is a
two-line change to `index.ts`; the rest of the codebase is untouched. The
same pattern works in Go (a `pkg/api/api.go` re-export shim), Python (an
`api/__init__.py`), and Rust (a `src/api/mod.rs` `pub use` block).

## What to commit

**Backend (the bundle producer):** commit the bundle directory. It is the
single source of truth for every consumer; per
[embedding.md](embedding.md), the bundle is the only contract between
backend and proxy.

**Consumer:** commit either the generated message files or a build-time
regeneration step that pulls a pinned bundle:

- Committing the generated files keeps consumer builds hermetic — no protoc
  or generator on `PATH`, no toolchain version skew. The trade-off is the
  consumer's repo holds derived artifacts.
- Regenerating in CI from a pinned bundle version drops the derived
  artifacts in exchange for a build-time dependency on the toolchain.

Both are valid; pick on the consumer's CI ergonomics.

## Errors

A non-2xx response is one of three shapes; the `X-Wavefront-Error` response
header is the discriminator:

| `X-Wavefront-Error` | Body type | Meaning |
|---|---|---|
| absent | the negotiated representation of the per-status contract type from `error_messages` | a declared typed error — decode as the message bound to this status |
| `upstream_status` | `wavefront.v0.Error` | undeclared upstream status (non-strict): status preserved, `message` = opaque relay of upstream body |
| any other value | `wavefront.v0.Error` | wavefront-originated failure — decode `code` for the specific cause |

The `wavefront.v0.Error` codes consumers see most often:

- `upstream_status` — the upstream returned a non-success status not declared
  in `error_messages`. The HTTP status is the upstream's; the `message` field
  relays the raw upstream body as an opaque debugging aid.
- `unsupported_contract_version` (400) — the value the consumer sent in
  `X-Api-Contract-Version` is missing, unknown, or unsupported. Check the
  header value against the layers in the bundle.
- `not_acceptable` (406) — `Accept` excludes both supported response codecs.
  Request `application/protobuf`, `application/json`, or a matching wildcard.
- `unsupported_media_type` (415) — a request with a body omitted
  `Content-Type` or named an unsupported request codec. Send
  `application/protobuf` or `application/json`.
- `transform_failed` (422 on request, 502 on response) — a transform stanza
  for this contract couldn't apply. 422 means the client's request didn't
  satisfy the bundle's request stanzas (well-formed but unprocessable under
  this contract); 502 means the upstream shape drifted from the bundle's
  response stanzas. Both are server-side: the consumer surfaces the failure
  but can't fix it.
- `unknown_route` (404) — no contract in the bundle binds the inbound
  `(path, method)`. Wrong method folds into this same 404 because each
  contract names exactly one method.
- `decode_failed` (400) — the marshaled body didn't parse as the contract's
  `request_message`. Usually a stale generator vs. the bundle on the
  consumer side.
- `request_header_timeout` (408) — request headers did not arrive before the
  configured header timeout.
- `expectation_failed` (417) — the request sent an `Expect` value other than
  `100-continue`.
- `request_header_too_large` (431) — request headers exceeded the server
  header limit.

The data-plane listener converts its own 408, 417, and 431 request-reader
failures into `wavefront.v0.Error` envelopes with `X-Wavefront-Error` set,
so clients handle them through the same path as other wavefront-originated
failures. Net/http can still emit other pre-handler responses — such as a 400
for a malformed request line — without that header; those are not typed
contract errors.
