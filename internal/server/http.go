package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/alternet-dev/wavefront/internal/adapter"
	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/negotiate"
	"github.com/alternet-dev/wavefront/internal/tracing"
	"github.com/alternet-dev/wavefront/internal/transform"
	"github.com/alternet-dev/wavefront/internal/wireerror"
)

// Wavefront response header names used by the success path — re-exported
// from wireerror so the success and error paths cannot drift. The error
// path goes through wireerror.Write and never references these locally.
const (
	headerContentType     = wireerror.HeaderContentType
	headerContentLength   = "Content-Length"
	headerContractVersion = wireerror.HeaderContractVersion
	headerAccept          = "Accept"
	headerCacheControl    = "Cache-Control"
)

// versionUnknown is the contract_version label value (and response-header
// value) used when negotiation has not yet resolved a real version: a
// pre-negotiate error, or a client header that does not name a known
// contract. It pins metric cardinality and keeps the response header
// well-defined.
const versionUnknown = wireerror.VersionUnknown

// outcomeOK is the structured-log `outcome` value for a request that
// completed without a wavefront-originated failure.
const outcomeOK = "ok"

// hopByHop are the RFC 7230 §6.1 connection-scoped headers plus the
// framing/representation headers wavefront owns for the freshly-built upstream
// request. wavefront forwards every OTHER client header through untouched — it
// is an auth-transparent edge proxy, not a policy/authz engine; header policy,
// if a deployment wants it, belongs to the ingress, not here. These are
// withheld purely for HTTP correctness, never as policy: hop-by-hop must not
// cross a proxy boundary; Host/Content-Length/Transfer-Encoding are framing
// net/http manages; Content-Type and Accept describe the internal JSON side of
// the selected codecs.
var hopByHop = map[string]bool{
	"Accept":              true,
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Host":                true,
	"Content-Length":      true,
	"Content-Type":        true,
}

// forwardClientHeaders copies every client header to the upstream request
// except the connection/framing/representation fields in hopByHop and any
// header the client itself named in Connection (RFC 7230 §6.1 —
// connection-scoped by the sender's declaration).
func forwardClientHeaders(dst, src http.Header) {
	skip := map[string]bool{}
	for _, c := range src["Connection"] {
		for _, tok := range strings.Split(c, ",") {
			if name := http.CanonicalHeaderKey(strings.TrimSpace(tok)); name != "" {
				skip[name] = true
			}
		}
	}
	for k, vs := range src {
		if hopByHop[k] || skip[k] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// hasRequestBody reports whether the inbound request presents bytes to the
// proxy. A declared positive Content-Length, or a chunked Transfer-Encoding,
// counts; an explicit zero-length body does not. This is what gates the 415
// envelope check: a request with no body has not declared any envelope, so
// the codec contract has nothing to enforce. net/http sets ContentLength to
// the parsed value when the client supplied a Content-Length header, to -1
// when the framing is chunked/unknown, and to 0 when the body is empty.
func hasRequestBody(r *http.Request) bool {
	if r.ContentLength > 0 {
		return true
	}
	if r.ContentLength < 0 {
		// Chunked or otherwise framed without a length — bytes are coming.
		return true
	}
	for _, te := range r.TransferEncoding {
		if te != "identity" && te != "" {
			return true
		}
	}
	return false
}

// isCORSPreflight reports whether r is a CORS preflight: an OPTIONS request
// carrying the browser's preflight markers (Origin + Access-Control-Request-
// Method). wavefront forwards these to the upstream rather than routing them as
// a contract request (#147).
func isCORSPreflight(r *http.Request) bool {
	return r.Method == http.MethodOptions &&
		r.Header.Get("Origin") != "" &&
		r.Header.Get("Access-Control-Request-Method") != ""
}

// addVary merges comma-separated Vary tokens into one deduplicated field. A
// wildcard replaces named tokens because `Vary: *` already covers every
// request field. Keeping one field also makes additions from codec negotiation
// and the upstream compose predictably.
func addVary(h http.Header, values ...string) {
	tokens := make([]string, 0)
	seen := make(map[string]bool)
	for _, value := range append(h.Values("Vary"), values...) {
		for _, token := range strings.Split(value, ",") {
			token = strings.TrimSpace(token)
			if token == "" {
				continue
			}
			if token == "*" {
				h.Set("Vary", "*")
				return
			}
			key := strings.ToLower(token)
			if !seen[key] {
				seen[key] = true
				tokens = append(tokens, token)
			}
		}
	}
	h.Set("Vary", strings.Join(tokens, ", "))
}

// copyCORSHeaders carries the upstream's CORS response headers (Access-Control-*
// and the accompanying Vary) onto dst. wavefront does not own CORS — the
// upstream is the single source of truth (#147) — so Access-Control-* values
// are relayed verbatim and Vary is merged with wavefront's selector headers.
// A response wavefront synthesizes without calling an upstream carries
// none (the documented pass-through gap).
func copyCORSHeaders(dst, src http.Header) {
	for k, vs := range src {
		if k == "Vary" {
			addVary(dst, vs...)
			continue
		}
		if strings.HasPrefix(k, "Access-Control-") {
			for _, v := range vs {
				dst.Add(k, v)
			}
		}
	}
}

func (s *Server) proxy(w http.ResponseWriter, r *http.Request) {
	// CORS preflight: forward to the upstream and relay its CORS answer. A
	// preflight is not a contract request, so it is handled before tracing,
	// metrics, routing, and negotiation (#147).
	if isCORSPreflight(r) {
		s.proxyPreflight(w, r)
		return
	}

	start := time.Now()
	// One wavefront-attributed span per request, continuing the inbound W3C
	// traceparent when present. nil (tracing disabled / unsampled) is a safe
	// no-op for every Span method, so the request path is unchanged.
	span := s.tracer.StartSpan("wavefront.proxy", r.Header.Get("traceparent"))
	// version is the bundle-known contract version (or versionUnknown until
	// negotiate succeeds). It labels the metrics and the structured log line —
	// staying inside that bounded set keeps Prometheus cardinality finite.
	//
	// responseVersion is what we echo in X-Wavefront-Contract-Version. On the
	// success path it's the negotiated version; on a pre-negotiate error path
	// it's the raw client-supplied header value (or versionUnknown when the
	// client sent none) so the client can correlate the error with the value
	// it sent. Only the response header echoes the raw value — the metric and
	// log keep the bounded version to protect cardinality.
	version := versionUnknown
	responseVersion := versionUnknown
	if v := r.Header.Get(s.cfg.ContractVersionHeader); v != "" {
		responseVersion = v
	}
	var route, target string
	resolutionKind := ""
	outcome := outcomeOK
	upstreamStatus := 0
	transformOutcome := ""

	fail := func(werr *wireerror.Error, tout string) {
		outcome = werr.Code()
		transformOutcome = tout
		s.writeError(w, werr, version, responseVersion, tout)
	}

	defer func() {
		s.metrics.requests.WithLabelValues(version).Inc()
		level := slog.LevelInfo
		switch outcome {
		case outcomeOK:
			// already info
		case "transform_failed":
			level = slog.LevelError
		default:
			level = slog.LevelWarn
		}
		s.logger.LogAttrs(r.Context(), level, "proxy",
			slog.String("contract_version", version),
			slog.String("route", route),
			slog.String("target", target),
			slog.String("resolution_kind", resolutionKind),
			slog.Int("upstream_status", upstreamStatus),
			slog.String("outcome", outcome),
			slog.Int64("latency_ms", time.Since(start).Milliseconds()),
		)

		span.SetAttr("contract_version", version)
		span.SetAttr("target", target)
		span.SetAttr("transform_outcome", transformOutcome)
		if outcome == outcomeOK {
			span.SetStatus(tracing.StatusOK)
		} else {
			span.SetStatus(tracing.StatusError)
		}
		span.End()
	}()

	resolver := s.resolver.Load()
	if resolver == nil {
		// The data listener accepted the request before the bundle finished
		// loading (the boot-time race), so there is no upstream to call yet
		// — this is a readiness condition, not an upstream failure. Issue
		// #39 extends the `unavailable` code (originally `/ready`-only) to
		// the proxy path so the data plane matches what the ops readiness
		// probe is already saying. Retry-After: 1 second is a short hint
		// suitable for the boot race; clients honouring it back off briefly
		// and retry.
		//
		// Graceful drain is handled implicitly by http.Server.Shutdown
		// (Run() in server.go): it stops accepting new connections and
		// waits for in-flight to complete within shutdownTimeout. No
		// explicit drain flag is wired here because the bundle pointer is
		// never cleared on shutdown, so accepted-but-pre-Load requests in
		// the drain window still find a live bundle — they finish
		// normally on the way out.
		fail(wireerror.Unavailable("bundle not loaded").WithRetryAfter("1"), "")
		return
	}

	// First-pass routing gate: the inbound (path, method) must match a
	// contract registered in the bundle at SOME version. The matched
	// contract is intentionally discarded — a multi-route bundle may bind
	// the same (path, method) at multiple contract_versions, and the
	// version-aware dispatch happens below in negotiate.Resolve once the
	// client's contract-version header is in scope. The gate's only job is
	// to fail-fast on an unbound (path, method) before any body read or
	// negotiation work; the metric label and structured log's
	// `contract_version` stay `versionUnknown` (bounded cardinality), while
	// the response header echoes the raw client value via `responseVersion`
	// so a caller can correlate the failure with what it sent. Wrong-method
	// folds into the same 404 (no 405, no `Allow` header) because each
	// contract names exactly one method and the bundle is the only routing
	// source of truth.
	if _, ok := resolver.Bundle().LookupRoute(r.URL.Path, r.Method); !ok {
		fail(wireerror.UnknownRoute("no contract binds "+r.Method+" "+r.URL.Path), "")
		return
	}

	// Content negotiation is transport work and happens before the body read.
	// Content-Type selects the request decoder whenever bytes are present;
	// Accept independently selects the response encoder. A wrong request
	// envelope is 415 rather than downstream decode_failed, while an Accept
	// value that excludes every shipped codec is 406.
	//
	// Ordering: AFTER the route gate (so unknown_route still wins on an
	// unmatched path) and BEFORE the body read/decode (so decode_failed is
	// reached only through a valid envelope — it covers malformed protobuf,
	// and for the JSON adapter malformed, unknown-field, or descriptor-
	// incompatible JSON).
	//
	// No-body rule: with no bytes there is no request envelope to negotiate;
	// protobuf is the compatibility fallback decoder, and Accept still chooses
	// the response. With bytes, the request must declare a single Content-Type
	// field with a media type from the registry.
	// Include every header that selects the codec or contract, even when the
	// request omits it. Set Vary here so the 415 and 406 responses carry it too.
	vary := []string{headerAccept, headerContentType, s.cfg.ContractVersionHeader,
		s.cfg.ProfileHeader, s.cfg.TenantHeader, s.cfg.CohortHeader}
	contentTypes := r.Header.Values(headerContentType)
	hasBody := hasRequestBody(r)
	requestCodec, ok := resolver.RequestCodec(contentTypes, hasBody)
	var stableReadCodec bool
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		vary = append(vary, headerContentLength)
		if ok {
			// Matching decoders also keep the Accept tie-breaker stable.
			otherCodec, valid := resolver.RequestCodec(contentTypes, !hasBody)
			stableReadCodec = valid && otherCodec == requestCodec
		}
		// Only a response derived from the upstream can inherit its cache
		// directives. Keep proxy-generated errors out of the cache.
		w.Header().Set(headerCacheControl, "no-store")
	}
	addVary(w.Header(), vary...)
	if !ok {
		fail(wireerror.UnsupportedMediaType("request body requires a single Content-Type of "+adapter.MediaTypeProtobuf+" or "+adapter.MediaTypeJSON), "")
		return
	}
	responseCodec, ok := resolver.ResponseCodec(r.Header.Values(headerAccept), requestCodec)
	if !ok {
		fail(wireerror.NotAcceptable("request Accept does not permit "+adapter.MediaTypeProtobuf+" or "+adapter.MediaTypeJSON), "")
		return
	}

	// Early Content-Length size check: if the client declared a length that
	// already exceeds MaxBodyBytes, reject with 413 BEFORE touching the body.
	// This matters for Expect: 100-continue (RFC 7231 §5.1.1): Go's
	// http.Server auto-emits "100 Continue" on the first body Read, so any
	// rejection that happens via MaxBytesReader (which trips inside Read)
	// would arrive after the client had already received the go-ahead.
	// Reading r.ContentLength here keeps us out of Read until the size
	// budget is known to be satisfiable. Chunked-encoded requests carry no
	// Content-Length (r.ContentLength == -1) and are still caught by the
	// MaxBytesReader mid-read — acceptable, because a client combining
	// chunked + Expect-100 has no ground to complain about wasted bandwidth
	// (it sent the body in pieces by its own choice).
	if r.ContentLength > 0 && r.ContentLength > s.cfg.MaxBodyBytes {
		fail(wireerror.RequestBodyTooLarge(""), "")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			fail(wireerror.RequestBodyTooLarge(""), "")
			return
		}
		fail(wireerror.DecodeFailed("could not read request body"), "")
		return
	}

	resolved, werr := resolver.Resolve(negotiate.Selector{
		Path:          r.URL.Path,
		Method:        r.Method,
		Version:       r.Header.Get(s.cfg.ContractVersionHeader),
		RequestCodec:  requestCodec,
		ResponseCodec: responseCodec,
		Attributes: bundle.Selectors{
			Profile: strings.TrimSpace(r.Header.Get(s.cfg.ProfileHeader)),
			Tenant:  strings.TrimSpace(r.Header.Get(s.cfg.TenantHeader)),
			Cohort:  strings.TrimSpace(r.Header.Get(s.cfg.CohortHeader)),
		},
	})
	if werr != nil {
		fail(werr, "")
		return
	}
	// Negotiation resolved a real version: from here on, both the metric
	// label and the response header carry the same bundle-known value.
	c := resolved.Contract
	version = c.ContractVersion()
	responseVersion = version
	route = c.Route()
	resolutionKind = describeResolution(c)

	call, werr := resolved.Decoder.DecodeRequest(c, body)
	if werr != nil {
		fail(werr, "")
		return
	}

	chain := c.Chain()
	for _, link := range chain {
		call.Body, werr = transform.ApplyRequest(link.RequestOps(), call.Body)
		if werr != nil {
			fail(werr, "request")
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	terminal := chain[len(chain)-1]
	target = terminal.Target()
	base, ok := s.cfg.TargetURL(target)
	if !ok {
		fail(wireerror.UpstreamError("unknown backend target "+target), "")
		return
	}
	url := strings.TrimRight(base, "/") + call.Path
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery // verbatim query passthrough
	}
	ureq, err := http.NewRequestWithContext(ctx, call.Method, url, bytes.NewReader(call.Body))
	if err != nil {
		fail(wireerror.UpstreamError("could not build upstream request"), "")
		return
	}
	forwardClientHeaders(ureq.Header, r.Header)
	// Both external codecs target the internal HTTP/JSON backend. Do not leak
	// the client's external Accept through: explicitly request JSON upstream.
	ureq.Header.Set(headerAccept, adapter.MediaTypeJSON)
	// A bodyless upstream call (synthetic Empty request_message) declares no
	// envelope: leave Content-Type unset so the upstream GET/path-only POST is
	// clean. Content-Type is codec-owned here, so no client value leaks through.
	if call.ContentType != "" {
		ureq.Header.Set(headerContentType, call.ContentType)
	}

	uresp, err := s.client.Do(ureq)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
			fail(wireerror.UpstreamTimeout(""), "")
			return
		}
		fail(wireerror.UpstreamError("upstream unreachable"), "")
		return
	}
	defer uresp.Body.Close()
	upstreamStatus = uresp.StatusCode

	upBody, err := io.ReadAll(uresp.Body)
	if err != nil {
		fail(wireerror.UpstreamError("could not read upstream response"), "")
		return
	}

	// Carry the upstream's CORS headers onto whatever response we derive from
	// its reply — success, 204/205, declared-error, aid envelope, and the
	// capability-ceiling 502 all flow from here. Set before the status dispatch
	// so every later write (including writeError via fail()) already has them.
	// wavefront does not own CORS; the upstream is the source of truth (#147).
	copyCORSHeaders(w.Header(), uresp.Header)

	writeUpstreamStatus := func() {
		// Equal Content-Length values can carry different payloads. Only
		// empty reads can safely inherit the upstream's cache directives.
		if stableReadCodec && len(body) == 0 {
			h := w.Header()
			h.Del(headerCacheControl)
			for _, value := range uresp.Header.Values(headerCacheControl) {
				h.Add(headerCacheControl, value)
			}
			if r.ContentLength != 0 || r.Header.Get(headerContentLength) == "" {
				// A bodyless read and one with an unknown-length body can
				// match the same Vary fields. Require validation before reuse.
				h.Add(headerCacheControl, "no-cache")
			}
		}
		w.WriteHeader(uresp.StatusCode)
	}

	// HTTP status dispatch (issue #39 and #53): the upstream's status
	// determines how wavefront shapes the response.
	//
	//   200–203         → success: status preserved, body = encoded
	//                     response_message, success transforms run.
	//   204/205         → status preserved, NO body (wavefront must not
	//                     encode an empty response_message; the protocol
	//                     contract is that 204/205 carry no body, period).
	//   capability ceiling (206/207/208/226 + any 3xx)
	//                   → hard 502 upstream_error at every strictness,
	//                     regardless of any declared binding.
	//   declared (route, status) in error_messages
	//                   → first-class typed response: upstream status
	//                     preserved, body = bound message encoded from the
	//                     upstream JSON, NO X-Wavefront-Error, contract-
	//                     version header set. Declared-error bodies do not run
	//                     the 2xx-scoped ResponseOps, but they DO run the
	//                     per-status ErrorResponseOps (error_responses ops).
	//   undeclared + strict:true
	//                   → hard 502 upstream_error.
	//   undeclared + non-strict (aid envelope)
	//                   → upstream status preserved,
	//                     X-Wavefront-Error: upstream_status, upstream body
	//                     relayed verbatim (UTF-8-coerced) in message. For
	//                     429 the upstream Retry-After is relayed.
	//
	// 404 and 422 are dual-origin: a 404 from wavefront's own route gate is
	// `unknown_route` (see the route lookup above); a 404 from the upstream
	// is `upstream_status` here (unless declared, in which case it is typed).
	// Likewise 422 is either `transform_failed` (if a request transform
	// stanza failed earlier) or typed/upstream_status (here). Clients
	// disambiguate via X-Wavefront-Error.
	switch {
	case uresp.StatusCode >= 200 && uresp.StatusCode <= 203:
		// Success — fall through to transform + encode below.
	case uresp.StatusCode == http.StatusNoContent || uresp.StatusCode == http.StatusResetContent:
		// 204/205 carry no body; encoding an empty response_message would
		// violate the protocol contract.
		w.Header().Set(headerContractVersion, version)
		writeUpstreamStatus()
		return
	case wireerror.IsCapabilityCeiling(uresp.StatusCode):
		// 206/207/208/226 + any 3xx: a wire feature wavefront does not model.
		// Hard 502 at every strictness, regardless of any declared binding.
		fail(wireerror.UpstreamError("upstream returned unsupported status "+strconv.Itoa(uresp.StatusCode)), "")
		return
	default:
		// Non-success, non-ceiling. A declared (route, status) is a first-class
		// typed contract response — status preserved, typed body, NO
		// X-Wavefront-Error, exactly like a 2xx. Declared-error bodies do not
		// run the 2xx-scoped ResponseOps, but they DO run the per-status
		// ErrorResponseOps bound for that status (transform.error_responses).
		// An undeclared status falls to the aid envelope, unless the contract
		// is strict (hard 502).
		if _, declared := c.ErrorMessage(uresp.StatusCode); declared {
			for i := len(chain) - 1; i >= 0; i-- {
				upBody, werr = transform.ApplyResponse(chain[i].ErrorResponseOps(uresp.StatusCode), upBody)
				if werr != nil {
					fail(werr, "response")
					return
				}
			}
			out, ct, eerr := resolved.Encoder.EncodeError(c, uresp.StatusCode, upBody)
			if eerr != nil {
				fail(eerr, "")
				return
			}
			if ct == "" {
				ct = responseCodec
			}
			w.Header().Set(headerContentType, ct)
			w.Header().Set(headerContractVersion, version)
			writeUpstreamStatus()
			_, _ = w.Write(out)
			return
		}
		if c.Strict() {
			fail(wireerror.UpstreamError("upstream returned undeclared status "+strconv.Itoa(uresp.StatusCode)+" (strict)"), "")
			return
		}
		// Aid envelope: relay the upstream body verbatim as the message (the
		// envelope coerces it to valid UTF-8). Empty body falls back to the
		// default "upstream returned X" message via msgOr.
		werr := wireerror.UpstreamStatus(uresp.StatusCode, string(upBody))
		// For 429, relay the upstream's Retry-After verbatim if present.
		// WithRetryAfter("") is a no-op so we don't need to branch on
		// presence — and we never fabricate a Retry-After ourselves.
		if uresp.StatusCode == http.StatusTooManyRequests {
			werr = werr.WithRetryAfter(uresp.Header.Get("Retry-After"))
		}
		fail(werr, "")
		return
	}

	for i := len(chain) - 1; i >= 0; i-- {
		upBody, werr = transform.ApplyResponse(chain[i].ResponseOps(), upBody)
		if werr != nil {
			fail(werr, "response")
			return
		}
	}

	out, ct, werr := resolved.Encoder.EncodeResponse(c, upBody)
	if werr != nil {
		fail(werr, "")
		return
	}
	w.Header().Set(headerContentType, ct)
	w.Header().Set(headerContractVersion, version)
	writeUpstreamStatus()
	_, _ = w.Write(out)
}

// proxyPreflight forwards a CORS preflight to the default upstream and relays
// its CORS response (#147). A preflight carries no body, no contract-version
// header, and resolves no route, so it bypasses routing, negotiation, and the
// codec entirely. It is sent to the default upstream (WAVEFRONT_UPSTREAM_BASE_URL):
// a deployment's allowed origins are uniform, so one upstream's answer suffices
// even for a multi-target bundle.
func (s *Server) proxyPreflight(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	url := strings.TrimRight(s.cfg.UpstreamBaseURL, "/") + r.URL.Path
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}
	ureq, err := http.NewRequestWithContext(ctx, http.MethodOptions, url, nil)
	if err != nil {
		http.Error(w, "preflight request build failed", http.StatusBadGateway)
		return
	}
	// Origin and Access-Control-Request-* must reach the upstream so its CORS
	// middleware can decide the answer.
	forwardClientHeaders(ureq.Header, r.Header)

	uresp, err := s.client.Do(ureq)
	if err != nil {
		http.Error(w, "preflight upstream unreachable", http.StatusBadGateway)
		return
	}
	defer uresp.Body.Close()

	copyCORSHeaders(w.Header(), uresp.Header)
	// A preflight response may also advertise the allowed methods via Allow.
	if allow := uresp.Header.Get("Allow"); allow != "" {
		w.Header().Set("Allow", allow)
	}
	w.WriteHeader(uresp.StatusCode)
	_, _ = io.Copy(w, uresp.Body)
}

// describeResolution classifies a contract's resolution for the structured
// log line: "transform" if a `resolution.yaml` override has installed any
// transform stanzas or pointed at another version; otherwise "route".
func describeResolution(c *bundle.Contract) string {
	if len(c.RequestOps()) > 0 || len(c.ResponseOps()) > 0 || c.TransformTarget() != "" {
		return "transform"
	}
	return "route"
}

// writeError emits a wavefront-originated failure and increments the error
// counter. `metricVersion` is the bundle-known version (or versionUnknown)
// that labels the wavefront_errors_total counter — keeping it bounded
// protects Prometheus cardinality. `respVersion` is the value echoed in the
// X-Wavefront-Contract-Version response header: on pre-negotiate errors it
// carries the raw client-sent value (or versionUnknown when the client sent
// none) so a caller can correlate the failure with what it sent.
func (s *Server) writeError(w http.ResponseWriter, werr *wireerror.Error, metricVersion, respVersion, transformOutcome string) {
	s.metrics.errors.WithLabelValues(werr.Code(), metricVersion, transformOutcome).Inc()
	wireerror.Write(w, werr, respVersion)
}
