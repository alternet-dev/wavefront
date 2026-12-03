# Architecture

Implementation shape — package layout and the request path.

## Components

- **bundle** (`internal/bundle/`) — loads + validates the descriptor bundle: a
  directory of immutable per-version layers plus the operator-owned
  `resolution.yaml`. Read-only; loaded once at boot; fail-fast on invalid.
- **negotiate** (`internal/negotiate/`) — resolves the route binding, request
  decoder, and response encoder together. The selector carries the path, method,
  contract version, optional profile/tenant/cohort, and both negotiated media types.
- **adapter** (`internal/adapter/`) — descriptor-backed codec pairs. Decode
  external protobuf, external JSON, or unary gRPC-framed protobuf to the
  internal JSON value tree, then encode the response. `ProtoJSON` and
  `JSONJSON` share descriptor validation and discriminator conversion. Both
  flatten a mapped oneof for the upstream request and wrap it again when
  encoding a successful reply or a declared error.
  `GRPCJSON` wraps the same conversion in strict unary gRPC message framing
  and does not participate in `Accept` negotiation — a gRPC request is always
  answered with a gRPC response. The server transport, not the adapter, owns
  HTTP/2 routing and `grpc-status` trailers.
- **transform** (`internal/transform/`) — applies the declarative mapping
  (add/rename/optionalize/default/coerce, route remap) in both directions.
- **server** (`internal/server/`) — `net/http` listener, the one upstream
  client, health + metrics endpoints. Header pass-through lives here.
- **config** (`internal/config/`) — env parsed once at startup.

## Request path

`server` accepts → route gate (path+method) → content negotiation normalizes
`Content-Type` and `Accept` to media types → `negotiate` resolves the binding
and adapters from the selector → the request adapter decodes →
`transform` maps request → `server` calls the resolved upstream → `transform`
maps response → the response adapter encodes → `server` responds. On any
wavefront-originated failure, the fixed protobuf error type is returned.

## Concurrency model

Each request takes one resolver snapshot. On reload, the server atomically
installs a resolver whose adapters use the new bundle’s descriptors and
discriminator mappings. In-flight requests finish with their original resolver.

## Memory bounds

Inbound body capped by `WAVEFRONT_MAX_BODY_BYTES`. The bundle is loaded at
boot and swapped atomically on SIGHUP; each request reads the pointer once
from an `atomic.Pointer` and sees a stable view. An optional packed bundle
is decompressed in memory at each load (boot and each SIGHUP reload), capped
at 1 GiB of expanded file content, and discarded after the resolved bundle is
built. Larger canonical directories still load directly.
No per-client state, no queues, no buffers that grow with client count.

## What's NOT in the binary

No broker/DB/cache client. No cloud/k8s SDK. No auth server. No TLS/cert/host
routing. No WebSocket. No business logic. Backend- and version-specific
behavior is entirely in the bundle.
