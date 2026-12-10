package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

const jsonValuesOpenAPI = `{
  "openapi": "3.0.0", "info": {"title": "echo", "version": "2024-11"},
  "paths": {"/v3/echo": {"post": {
    "operationId": "echo",
    "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Echo"}}}},
    "responses": {
      "200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Echo"}}}},
      "409": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Echo"}}}}
    }
  }}},
  "components": {"schemas": {
    "Echo": {"type": "object", "properties": {
      "count": {"type": "integer"},
      "enabled": {"type": "boolean"},
      "display-name": {"type": "string"},
      "note": {"type": "string", "nullable": true},
      "omitted": {"type": "string"},
      "nested": {"$ref": "#/components/schemas/Nested"},
      "parts": {"type": "array", "items": {"$ref": "#/components/schemas/Nested"}},
      "id": {"type": "integer", "format": "int64"},
      "ids": {"type": "array", "items": {"type": "integer", "format": "int64"}},
      "by-name": {"type": "object", "additionalProperties": {"type": "integer", "format": "int64"}},
      "open": {"type": "object"},
      "value": {}
    }},
    "Nested": {"type": "object", "properties": {
      "count": {"type": "integer"},
      "enabled": {"type": "boolean"},
      "labels": {"type": "array", "items": {"type": "string"}},
      "name": {"type": "string"},
      "note": {"type": "string", "nullable": true}
    }}
  }}
}`

func jsonValuesBundle(t *testing.T, resolution string) *bundle.Bundle {
	t.Helper()
	root := t.TempDir()
	spec := filepath.Join(root, "openapi.json")
	if err := os.WriteFile(spec, []byte(jsonValuesOpenAPI), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "bundle")
	if err := bundlegen.Add(spec, dir, false); err != nil {
		t.Fatal(err)
	}
	if resolution != "" {
		bundletest.WriteResolution(t, dir, resolution)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func checkJSONExchange(t *testing.T, b *bundle.Bundle, contentType, input, wantRequest string, status int, reply, wantReply string) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertExactJSON(t, r.Body, wantRequest)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	defer up.Close()
	s := New(testCfg(up.URL))
	s.SetBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/v3/echo", strings.NewReader(input))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Contract-Version", "2024-11")
	resp := httptest.NewRecorder()
	s.DataHandler().ServeHTTP(resp, req)
	if resp.Code != status || resp.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("got status %d and content type %q, want %d and application/json", resp.Code, resp.Header().Get("Content-Type"), status)
	}
	assertExactJSON(t, resp.Body, wantReply)
}

func decodeExactJSON(src io.Reader) (any, error) {
	var doc any
	dec := json.NewDecoder(src)
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	switch err := dec.Decode(new(any)); err {
	case io.EOF:
		return doc, nil
	case nil:
		return nil, errors.New("multiple top-level JSON values")
	default:
		return nil, err
	}
}

func assertExactJSON(t *testing.T, body io.Reader, expected string) {
	t.Helper()
	got, err := decodeExactJSON(body)
	if err != nil {
		t.Errorf("decode JSON: %v", err)
		return
	}
	want, err := decodeExactJSON(strings.NewReader(expected))
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("body = %#v, want %s (fixture error: %v)", got, expected, err)
	}
}

func TestDecodeExactJSONRequiresSingleValue(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		wantError    bool
	}{
		{name: "whitespace", suffix: " \n\t"},
		{name: "second object", suffix: " {}", wantError: true},
		{name: "invalid trailing data", suffix: " invalid", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeExactJSON(strings.NewReader(`{"id":9007199254740993}` + tc.suffix))
			if (err != nil) != tc.wantError {
				t.Errorf("error = %v, want error = %t", err, tc.wantError)
			}
		})
	}
}

func TestJSONExchangeKeepsExplicitValues(t *testing.T) {
	b := jsonValuesBundle(t, "")
	const explicit = `{"count":0,"enabled":false,"display_name":"","nested":{"count":0,"enabled":false,"labels":[],"name":"","note":null},"parts":[],"note":null,"open":{}}`
	const expected = `{"count":0,"enabled":false,"display-name":"","nested":{"count":0,"enabled":false,"labels":[],"name":"","note":null},"parts":[],"note":null,"open":{}}`
	for name, status := range map[string]int{"success": http.StatusOK, "declared error": http.StatusConflict} {
		t.Run(name, func(t *testing.T) {
			checkJSONExchange(t, b, "application/json", explicit, expected, status, explicit, expected)
		})
	}
}

func TestJSONExchangeWritesInt64Numbers(t *testing.T) {
	b := jsonValuesBundle(t, "")
	const numbers = `{"id":9007199254740993,"ids":[-9223372036854775808,0,7],"by-name":{"primary":9223372036854775807}}`
	const stringsForm = `{"id":"9007199254740993","ids":["-9223372036854775808","0","7"],"by_name":{"primary":"9223372036854775807"}}`
	md, err := b.Message("wavefront.gen.v2024_11.Echo")
	if err != nil {
		t.Fatal(err)
	}
	msg := dynamicpb.NewMessage(md)
	if err := protojson.Unmarshal([]byte(numbers), msg); err != nil {
		t.Fatal(err)
	}
	wire, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, mediaType, input string }{
		{"JSON numbers", "application/json", numbers},
		{"JSON strings", "application/json", stringsForm},
		{"protobuf", "application/protobuf", string(wire)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkJSONExchange(t, b, tc.mediaType, tc.input, numbers, http.StatusOK, stringsForm, numbers)
		})
	}
}

func TestJSONExchangeKeepsUntypedDigits(t *testing.T) {
	b := jsonValuesBundle(t, "")
	const body = `{"open":{"id":9007199254740993},"value":[-9007199254740993]}`
	checkJSONExchange(t, b, "application/json", body, body, http.StatusOK, body, body)
}

func TestJSONExchangeTransformsKeepDigitsAndExplicitValues(t *testing.T) {
	b := jsonValuesBundle(t, `version: 1
overrides:
  - contract_version: "2024-11"
    transform:
      request:
        - default: { field: count, value: 99 }
        - rename: { from: count, to: n }
        - rename: { from: "parts[].count", to: "parts[].n" }
      response:
        - rename: { from: n, to: count }
      error_responses:
        "409":
          - rename: { from: n, to: count }
`)
	const request = `{"count":0,"parts":[],"value":9007199254740993}`
	const backend = `{"n":0,"parts":[],"value":9007199254740993}`
	for name, status := range map[string]int{"success": http.StatusOK, "declared error": http.StatusConflict} {
		t.Run(name, func(t *testing.T) {
			checkJSONExchange(t, b, "application/json", request, backend, status, backend, request)
		})
	}
}
