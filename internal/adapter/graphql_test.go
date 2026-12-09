package adapter

import (
	"strconv"
	"testing"
)

var _ Adapter = (*GraphQL)(nil)

func TestGraphQLDecodeRequestProducesGraphQLUpstreamCall(t *testing.T) {
	a := NewGraphQL()
	const want = "{\n" +
		`  "query": "query Item($id: ID!) { item(id: $id) { id name } }",` + "\n" +
		`  "operationName": "Item",` + "\n" +
		`  "variables": {"id": "item-7"},` + "\n" +
		`  "extensions": {"trace": true, "largeNumber": 1e400}` + "\n" +
		"}"

	call, werr := a.DecodeRequest(tb{
		method: "GET", route: "/ignored", req: "acme.v1.Ping", resp: "acme.v1.Pong",
	}, []byte(want))
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if call.Method != "POST" || call.Path != "/graphql" {
		t.Errorf("method/path = %q %q, want POST /graphql", call.Method, call.Path)
	}
	if call.RawQuery != "" {
		t.Errorf("RawQuery = %q, want empty", call.RawQuery)
	}
	if call.ContentType != "application/json" {
		t.Errorf("ContentType = %q, want application/json", call.ContentType)
	}
	if string(call.Body) != want {
		t.Errorf("body changed:\n got: %s\nwant: %s", call.Body, want)
	}
}

func TestGraphQLDecodeRequestAcceptsNullableOptionalParameters(t *testing.T) {
	a := NewGraphQL()
	const want = `{"query":"{ viewer { id } }","operationName":null,"variables":null,"extensions":null}`

	call, werr := a.DecodeRequest(tb{}, []byte(want))
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if string(call.Body) != want {
		t.Errorf("body changed: got %s, want %s", call.Body, want)
	}
}

func TestGraphQLDecodeRequestLeavesDocumentValidationUpstream(t *testing.T) {
	a := NewGraphQL()
	const want = `{"query":""}`

	call, werr := a.DecodeRequest(tb{}, []byte(want))
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if string(call.Body) != want {
		t.Errorf("body changed: got %s, want %s", call.Body, want)
	}
}

func TestGraphQLDecodeRequestIgnoresUnknownParameters(t *testing.T) {
	a := NewGraphQL()
	for name, want := range map[string]string{
		"unknown parameter":   `{"query":"{ viewer { id } }","trace":true}`,
		"case-sensitive name": `{"query":"{ viewer { id } }","Variables":42}`,
	} {
		t.Run(name, func(t *testing.T) {
			call, werr := a.DecodeRequest(tb{}, []byte(want))
			if werr != nil {
				t.Fatalf("DecodeRequest: %v", werr)
			}
			if string(call.Body) != want {
				t.Errorf("body changed: got %s, want %s", call.Body, want)
			}
		})
	}
}

func TestGraphQLDecodeRequestRejectsInvalidEnvelope(t *testing.T) {
	tests := map[string][]byte{
		"malformed JSON":          []byte(`{"query":`),
		"non-object":              []byte(`[{"query":"{ viewer { id } }"}]`),
		"missing query":           []byte(`{"variables":{}}`),
		"null query":              []byte(`{"query":null}`),
		"non-string query":        []byte(`{"query":42}`),
		"operationName boolean":   []byte(`{"query":"{ viewer { id } }","operationName":true}`),
		"variables array":         []byte(`{"query":"{ viewer { id } }","variables":[]}`),
		"extensions array":        []byte(`{"query":"{ viewer { id } }","extensions":[]}`),
		"misnamed query":          []byte(`{"Query":"{ viewer { id } }"}`),
		"duplicate member":        []byte(`{"query":"{ viewer { id } }","query":"{ item { id } }"}`),
		"nested duplicate member": []byte(`{"query":"{ viewer { id } }","variables":{"id":"1","id":"2"}}`),
		"malformed UTF-8":         {0x7b, 0x22, 0x71, 0x75, 0x65, 0x72, 0x79, 0x22, 0x3a, 0x22, 0xff, 0x22, 0x7d},
		"trailing JSON":           []byte(`{"query":"{ viewer { id } }"} {}`),
	}

	a := NewGraphQL()
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			_, werr := a.DecodeRequest(tb{}, in)
			if werr == nil || werr.Code() != "decode_failed" {
				t.Fatalf("DecodeRequest error = %v, want decode_failed", werr)
			}
		})
	}
}

func TestGraphQLEncodeResponsePreservesRequestShapedEnvelope(t *testing.T) {
	a := NewGraphQL()
	const want = "{\n" +
		`  "data": {"aliasedItem": {"id": "item-7", "largeNumber": 1e400}},` + "\n" +
		`  "extensions": {"cost": 2}` + "\n" +
		"}"

	out, ct, werr := a.EncodeResponse(tb{resp: "acme.v1.Pong"}, []byte(want))
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if ct != "application/graphql-response+json" {
		t.Errorf("contentType = %q, want application/graphql-response+json", ct)
	}
	if string(out) != want {
		t.Errorf("response changed:\n got: %s\nwant: %s", out, want)
	}
}

func TestGraphQLEncodeResponseAcceptsErrorEnvelope(t *testing.T) {
	a := NewGraphQL()
	const want = `{"data":null,"errors":[{"message":"not found","locations":[{"line":1,"column":1},{"line":2,"column":4}],"path":["item",0],"extensions":{"code":"NOT_FOUND"}}]}`

	out, ct, werr := a.EncodeResponse(tb{}, []byte(want))
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if ct != "application/graphql-response+json" {
		t.Errorf("contentType = %q, want application/graphql-response+json", ct)
	}
	if string(out) != want {
		t.Errorf("response changed: got %s, want %s", out, want)
	}
}

func TestGraphQLEncodeResponseRejectsInvalidEnvelope(t *testing.T) {
	tests := map[string][]byte{
		"malformed JSON":            []byte(`{"data":`),
		"non-object":                []byte(`[1,2,3]`),
		"no result member":          []byte(`{"extensions":{"cost":1}}`),
		"data array":                []byte(`{"data":[]}`),
		"null data alone":           []byte(`{"data":null}`),
		"empty errors":              []byte(`{"errors":[]}`),
		"errors null":               []byte(`{"errors":null}`),
		"error not object":          []byte(`{"errors":["bad"]}`),
		"message missing":           []byte(`{"errors":[{"path":["item"]}]}`),
		"message null":              []byte(`{"errors":[{"message":null}]}`),
		"message not text":          []byte(`{"errors":[{"message":42}]}`),
		"unknown top-level member":  []byte(`{"data":{},"unexpected":true}`),
		"path object":               []byte(`{"errors":[{"message":"not found","path":{}}]}`),
		"path null":                 []byte(`{"errors":[{"message":"not found","path":null}]}`),
		"path empty":                []byte(`{"errors":[{"message":"not found","path":[]}]}`),
		"path starts with index":    []byte(`{"errors":[{"message":"not found","path":[0]}]}`),
		"path empty field name":     []byte(`{"errors":[{"message":"not found","path":[""]}]}`),
		"path digit-prefixed name":  []byte(`{"errors":[{"message":"not found","path":["1item"]}]}`),
		"path dotted field name":    []byte(`{"errors":[{"message":"not found","path":["item","a.b"]}]}`),
		"path non-ASCII field name": []byte(`{"errors":[{"message":"not found","path":["item","caf\u00e9"]}]}`),
		"path null segment":         []byte(`{"errors":[{"message":"not found","path":["item",null]}]}`),
		"path negative index":       []byte(`{"errors":[{"message":"not found","path":["item",-1]}]}`),
		"path boolean segment":      []byte(`{"errors":[{"message":"not found","path":["item",true]}]}`),
		"locations object":          []byte(`{"errors":[{"message":"not found","locations":{}}]}`),
		"locations null":            []byte(`{"errors":[{"message":"not found","locations":null}]}`),
		"location missing column":   []byte(`{"errors":[{"message":"not found","locations":[{"line":2}]}]}`),
		"location zero line":        []byte(`{"errors":[{"message":"not found","locations":[{"line":0,"column":1}]}]}`),
		"location zero column":      []byte(`{"errors":[{"message":"not found","locations":[{"line":1,"column":0}]}]}`),
		"location non-integer line": []byte(`{"errors":[{"message":"not found","locations":[{"line":"two","column":4}]}]}`),
		"extensions array":          []byte(`{"data":{},"extensions":[]}`),
		"extensions null":           []byte(`{"data":{},"extensions":null}`),
		"duplicate member":          []byte(`{"data":{},"data":{}}`),
		"nested duplicate member":   []byte(`{"data":{"item":{"id":"1","id":"2"}}}`),
		"malformed UTF-8":           {0x7b, 0x22, 0x64, 0x61, 0x74, 0x61, 0x22, 0x3a, 0x7b, 0x22, 0x6e, 0x61, 0x6d, 0x65, 0x22, 0x3a, 0x22, 0xff, 0x22, 0x7d, 0x7d},
		"trailing JSON":             []byte(`{"data":{}} {}`),
	}

	a := NewGraphQL()
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, werr := a.EncodeResponse(tb{}, in)
			if werr == nil || werr.Code() != "upstream_error" {
				t.Fatalf("EncodeResponse error = %v, want upstream_error", werr)
			}
		})
	}
}

func TestGraphQLEncodeResponseRejectsInvalidErrorExtensions(t *testing.T) {
	a := NewGraphQL()

	for name, in := range map[string]string{
		"array": `{"errors":[{"message":"not found","extensions":["invalid"]}]}`,
		"null":  `{"errors":[{"message":"not found","extensions":null}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, werr := a.EncodeResponse(tb{}, []byte(in))
			if werr == nil || werr.Code() != "upstream_error" {
				t.Fatalf("EncodeResponse error = %v, want upstream_error", werr)
			}
		})
	}
}

func TestGraphQLEncodeErrorUsesGraphQLEnvelope(t *testing.T) {
	a := NewGraphQL()
	for name, want := range map[string]string{
		"absent data": `{"errors":[{"message":"rate limited"}]}`,
		"null data":   `{"data":null,"errors":[{"message":"rate limited"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			out, ct, werr := a.EncodeError(tb{}, 429, []byte(want))
			if werr != nil {
				t.Fatalf("EncodeError: %v", werr)
			}
			if ct != "application/graphql-response+json" {
				t.Errorf("contentType = %q, want application/graphql-response+json", ct)
			}
			if string(out) != want {
				t.Errorf("response changed: got %s, want %s", out, want)
			}
		})
	}
}

func TestGraphQLEncodeErrorRejectsInvalidEnvelope(t *testing.T) {
	tests := map[string][]byte{
		"malformed JSON":            []byte(`{"errors":`),
		"no result member":          []byte(`{"extensions":{"cost":1}}`),
		"empty errors":              []byte(`{"errors":[]}`),
		"non-null data":             []byte(`{"data":{"item":1}}`),
		"non-null data with errors": []byte(`{"data":{"item":1},"errors":[{"message":"fetch warning"}]}`),
	}

	a := NewGraphQL()
	for name, in := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, werr := a.EncodeError(tb{}, 500, in)
			if werr == nil || werr.Code() != "upstream_error" {
				t.Fatalf("EncodeError error = %v, want upstream_error", werr)
			}
		})
	}
}

func TestGraphQLEncodeErrorNonNullDataStatusBoundaries(t *testing.T) {
	const body = `{"data":{"item":1}}`
	tests := []struct {
		status            int
		wantUpstreamError bool
	}{
		{status: 199, wantUpstreamError: true},
		{status: 200},
		{status: 299},
		{status: 300, wantUpstreamError: true},
	}

	a := NewGraphQL()
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			_, _, werr := a.EncodeError(tb{}, tt.status, []byte(body))
			if tt.wantUpstreamError {
				if werr == nil || werr.Code() != "upstream_error" {
					t.Fatalf("EncodeError error = %v, want upstream_error", werr)
				}
			} else if werr != nil {
				t.Fatalf("EncodeError error = %v, want nil", werr)
			}
		})
	}
}

func TestGraphQLEncodeResponseAcceptsPartialResult(t *testing.T) {
	a := NewGraphQL()
	// GraphQL spec allows data and errors together for partial results.
	const want = `{"data":{"item":{"id":"1"}},"errors":[{"message":"fetch warning","path":["item","\u005fExtra1"]}]}`

	out, ct, werr := a.EncodeResponse(tb{}, []byte(want))
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if ct != "application/graphql-response+json" {
		t.Errorf("contentType = %q, want application/graphql-response+json", ct)
	}
	if string(out) != want {
		t.Errorf("response changed: got %s, want %s", out, want)
	}
}

func TestGraphQLDecodeRequestAcceptsEmptyObjectParameters(t *testing.T) {
	a := NewGraphQL()
	// Empty objects are valid for variables and extensions per the spec.
	const want = `{"query":"{ viewer { id } }","variables":{},"extensions":{}}`

	call, werr := a.DecodeRequest(tb{}, []byte(want))
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if string(call.Body) != want {
		t.Errorf("body changed: got %s, want %s", call.Body, want)
	}
}
