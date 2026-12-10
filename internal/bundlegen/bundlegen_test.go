package bundlegen_test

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
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
	"gopkg.in/yaml.v3"

	"github.com/alternet-dev/wavefront/internal/adapter"
	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"github.com/alternet-dev/wavefront/internal/bundletest"
)

const sampleOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/echo": {
      "post": {
        "operationId": "echo",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoRequest"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoReply"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "EchoRequest": {"type": "object", "properties": {
        "text": {"type": "string"},
        "count": {"type": "integer", "format": "int64"}
      }},
      "EchoReply": {"type": "object", "properties": {
        "text": {"type": "string"},
        "note": {"type": "string", "nullable": true},
        "tags": {"type": "array", "items": {"type": "string"}},
        "inner": {"$ref": "#/components/schemas/Inner"}
      }},
      "Inner": {"type": "object", "properties": {"v": {"type": "string"}}}
    }
  }
}`

func writeOpenAPI(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "openapi.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write openapi: %v", err)
	}
	return p
}

// protoName converts a plain string to a protoreflect.Name; a string variable
// does not implicitly convert at a Fields().ByName call site (only an untyped
// string literal does).
func protoName(s string) protoreflect.Name { return protoreflect.Name(s) }

// fullName reports the fully-qualified message name a field references, or a
// placeholder if the field is nil or not a message field — for failure messages.
func fullName(f protoreflect.FieldDescriptor) string {
	if f != nil && f.Message() != nil {
		return string(f.Message().FullName())
	}
	return "<non-message>"
}

func TestAddFromURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sampleOpenAPI))
	}))
	defer srv.Close()

	out := t.TempDir()
	if err := bundlegen.Add(srv.URL+"/openapi.json", out, false); err != nil {
		t.Fatalf("Add from URL: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	if _, ok := b.Contract("2026-05-17"); !ok {
		t.Fatal(`Contract("2026-05-17") not found`)
	}
}

func TestAddFromURLNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	if err := bundlegen.Add(srv.URL, t.TempDir(), false); err == nil {
		t.Fatal("expected a hard error on non-200 OpenAPI fetch, got nil")
	}
}

func TestAddProducesLoadableLayer(t *testing.T) {
	in := writeOpenAPI(t, sampleOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	layerDir := filepath.Join(out, "2026-05-17")
	for _, f := range []string{"descriptors.binpb", "openapi.json", "versions.yaml"} {
		if _, err := os.Stat(filepath.Join(layerDir, f)); err != nil {
			t.Fatalf("missing %s in layer dir: %v", f, err)
		}
	}

	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	c, ok := b.Contract("2026-05-17")
	if !ok {
		t.Fatal(`Contract("2026-05-17") not found`)
	}
	if c.Route() != "/v3/echo" || c.Method() != "POST" {
		t.Errorf("route/method = %q %q", c.Route(), c.Method())
	}
	if !strings.HasSuffix(c.RequestMessage(), ".EchoRequest") {
		t.Errorf("request_message = %q", c.RequestMessage())
	}
	if !strings.HasSuffix(c.ResponseMessage(), ".EchoReply") {
		t.Errorf("response_message = %q", c.ResponseMessage())
	}

	rm, err := b.Message(c.RequestMessage())
	if err != nil {
		t.Fatalf("resolve request message: %v", err)
	}
	if rm.Fields().ByName("text") == nil || rm.Fields().ByName("count") == nil {
		t.Error("EchoRequest missing fields text/count")
	}
	if f := rm.Fields().ByName("count"); f != nil && f.Kind().String() != "int64" {
		t.Errorf("count kind = %s, want int64", f.Kind())
	}

	rp, err := b.Message(c.ResponseMessage())
	if err != nil {
		t.Fatalf("resolve response message: %v", err)
	}
	tags := rp.Fields().ByName("tags")
	if tags == nil || !tags.IsList() {
		t.Error("EchoReply.tags should be a repeated field")
	}
	note := rp.Fields().ByName("note")
	if note == nil || !note.HasPresence() {
		t.Error("EchoReply.note (nullable) should be a proto3 optional with presence")
	}
	inner := rp.Fields().ByName("inner")
	if inner == nil || inner.Message() == nil || !strings.HasSuffix(string(inner.Message().FullName()), ".Inner") {
		t.Error("EchoReply.inner should be a message field referencing Inner")
	}
}

func TestAddIsDeterministic(t *testing.T) {
	// The untagged-union fixture embeds google/protobuf/struct.proto, so it
	// guards reproducibility of the WKT-injection path alongside the plain one —
	// the consumer's buf-breaking gate relies on byte-identical output run to run.
	for name, doc := range map[string]string{"plain": sampleOpenAPI, "with struct.proto": untaggedUnionOpenAPI} {
		t.Run(name, func(t *testing.T) {
			in := writeOpenAPI(t, doc)
			o1, o2 := t.TempDir(), t.TempDir()
			if err := bundlegen.Add(in, o1, false); err != nil {
				t.Fatalf("add1: %v", err)
			}
			if err := bundlegen.Add(in, o2, false); err != nil {
				t.Fatalf("add2: %v", err)
			}
			a, _ := os.ReadFile(filepath.Join(o1, "2026-05-17", "descriptors.binpb"))
			b, _ := os.ReadFile(filepath.Join(o2, "2026-05-17", "descriptors.binpb"))
			if string(a) != string(b) {
				t.Error("descriptors.binpb is not byte-reproducible across runs")
			}
		})
	}
}

func TestAddHardErrors(t *testing.T) {
	cases := map[string]string{
		"allOf": `{"openapi":"3.0.0","info":{"version":"1"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","properties":{"x":{"allOf":[{"type":"string"}]}}}}}}`,
		// additionalProperties:true alongside declared properties is the mixed
		// form — an object with known fields PLUS arbitrary extras. A pure open
		// object (#121) lowers to google.protobuf.Struct, but the mixed form has
		// no clean proto lowering and stays a hard error.
		"additionalProperties true mixed with properties": `{"openapi":"3.0.0","info":{"version":"1"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","additionalProperties":true,"properties":{"x":{"type":"string"}}}}}}`,
		"additionalProperties typed dict mixed with properties": `{"openapi":"3.0.0","info":{"version":"1"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","additionalProperties":{"type":"string"},"properties":{"x":{"type":"string"}}}}}}`,
		"inline non-ref schema": `{"openapi":"3.0.0","info":{"version":"1"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"type":"object","properties":{"x":{"type":"string"}}}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","properties":{"x":{"type":"string"}}}}}}`,
		// A property carrying a keyword but no type and no $ref (here format) is
		// not the unconstrained {} that #121 lowers to google.protobuf.Value —
		// it is a malformed leaf and stays a hard error.
		"typeless non-empty property": `{"openapi":"3.0.0","info":{"version":"1"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","properties":{"x":{"format":"uuid"}}}}}}`,
		"missing info.version": `{"openapi":"3.0.0","info":{"title":"x"},"paths":{"/x":{"post":{
			"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}},
			"responses":{"200":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/A"}}}}}}}},
			"components":{"schemas":{"A":{"type":"object","properties":{"x":{"type":"string"}}}}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			in := writeOpenAPI(t, body)
			if err := bundlegen.Add(in, t.TempDir(), false); err == nil {
				t.Fatalf("%s: expected a hard error, got nil", name)
			}
		})
	}
}

// additionalPropsFalseOpenAPI carries additionalProperties: false on its
// component schema — the Pydantic v2 extra='forbid' default. A proto
// message is closed by construction, so the constraint is already the
// target representation and must be ignored. additionalPropsAbsentOpenAPI
// is the control with the key removed; the two must emit byte-identical
// descriptors. (#113)
const additionalPropsFalseOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/widget": {
      "post": {
        "operationId": "makeWidget",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Widget"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Widget"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Widget": {"type": "object", "additionalProperties": false, "properties": {
        "name": {"type": "string"}
      }}
    }
  }
}`

// nullableAnyOfOpenAPI exercises #112: the OpenAPI 3.1 nullable idiom
// anyOf:[T, {type: null}]. `label` is a nullable scalar and `meta` is a
// nullable $ref to a sibling component. Both must lower to proto3 optional
// (the same lowering as 3.0's `nullable: true`); the nullable $ref must
// still pull its target (Meta) into the descriptor set via the schema walk.
const nullableAnyOfOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/node": {
      "post": {
        "operationId": "makeNode",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Node"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Node"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Node": {"type": "object", "properties": {
        "id": {"type": "string"},
        "label": {"anyOf": [{"type": "string"}, {"type": "null"}]},
        "meta": {"anyOf": [{"$ref": "#/components/schemas/Meta"}, {"type": "null"}]}
      }},
      "Meta": {"type": "object", "properties": {
        "key": {"type": "string"}
      }}
    }
  }
}`

const additionalPropsAbsentOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/widget": {
      "post": {
        "operationId": "makeWidget",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Widget"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Widget"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Widget": {"type": "object", "properties": {
        "name": {"type": "string"}
      }}
    }
  }
}`

// mapAdditionalPropsOpenAPI exercises #119: a Pydantic Dict[str, V] surfaces
// as a property whose schema is {type:object, additionalProperties:<V>} with
// no declared properties of its own. `labels` is Dict[str, str] and must
// lower to map<string,string>; `items` is Dict[str, Item] and must lower to
// map<string,Item>, pulling the value $ref's target (Item) into the
// descriptor set via the schema walk.
const mapAdditionalPropsOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/bag": {
      "post": {
        "operationId": "makeBag",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Bag"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Bag"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Bag": {"type": "object", "properties": {
        "labels": {"type": "object", "additionalProperties": {"type": "string"}},
        "items": {"type": "object", "additionalProperties": {"$ref": "#/components/schemas/Item"}}
      }},
      "Item": {"type": "object", "properties": {
        "sku": {"type": "string"}
      }}
    }
  }
}`

// TestAddAdditionalPropertiesFalseIsANoOp: a schema with
// additionalProperties: false bundles cleanly and emits descriptors
// byte-identical to the same schema with the key absent — the key is fully
// ignored, not merely tolerated. (#113)
func TestAddAdditionalPropertiesFalseIsANoOp(t *testing.T) {
	falseDir := t.TempDir()
	if err := bundlegen.Add(writeOpenAPI(t, additionalPropsFalseOpenAPI), falseDir, false); err != nil {
		t.Fatalf("Add with additionalProperties:false: %v", err)
	}
	b, err := bundle.Load(falseDir)
	if err != nil {
		t.Fatalf("bundle did not load: %v", err)
	}
	m, err := b.Message("wavefront.gen.v2026_05_17.Widget")
	if err != nil {
		t.Fatalf("resolve Widget: %v", err)
	}
	if m.Fields().ByName("name") == nil {
		t.Error("Widget missing declared field name")
	}

	absentDir := t.TempDir()
	if err := bundlegen.Add(writeOpenAPI(t, additionalPropsAbsentOpenAPI), absentDir, false); err != nil {
		t.Fatalf("Add with key absent: %v", err)
	}
	fa, _ := os.ReadFile(filepath.Join(falseDir, "2026-05-17", "descriptors.binpb"))
	fb, _ := os.ReadFile(filepath.Join(absentDir, "2026-05-17", "descriptors.binpb"))
	if string(fa) != string(fb) {
		t.Error("additionalProperties:false produced different descriptors than the key being absent")
	}
}

// TestAddTypedAdditionalPropertiesBecomesMap: a property whose schema is a
// pure typed dict ({type:object, additionalProperties:<scalar|$ref>} with no
// declared properties) lowers to a proto3 map field. The scalar value form
// becomes map<string,string>; the $ref value form becomes map<string,Item>
// and pulls Item into the descriptor set. (#119)
func TestAddTypedAdditionalPropertiesBecomesMap(t *testing.T) {
	in := writeOpenAPI(t, mapAdditionalPropsOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}

	bag, err := b.Message("wavefront.gen.v2026_05_17.Bag")
	if err != nil {
		t.Fatalf("resolve Bag: %v", err)
	}

	labels := bag.Fields().ByName("labels")
	if labels == nil || !labels.IsMap() {
		t.Fatal("Bag.labels (Dict[str,str]) should be a map field")
	}
	if k := labels.MapKey().Kind().String(); k != "string" {
		t.Errorf("Bag.labels map key kind = %q, want string", k)
	}
	if v := labels.MapValue().Kind().String(); v != "string" {
		t.Errorf("Bag.labels map value kind = %q, want string", v)
	}

	items := bag.Fields().ByName("items")
	if items == nil || !items.IsMap() {
		t.Fatal("Bag.items (Dict[str,Item]) should be a map field")
	}
	if k := items.MapKey().Kind().String(); k != "string" {
		t.Errorf("Bag.items map key kind = %q, want string", k)
	}
	if v := items.MapValue().Kind().String(); v != "message" {
		t.Fatalf("Bag.items map value kind = %q, want message", v)
	}
	if mv := items.MapValue().Message(); mv == nil || !strings.HasSuffix(string(mv.FullName()), ".Item") {
		t.Error("Bag.items map value should reference the Item message")
	}

	// The value $ref's target was walked into the descriptor set.
	if _, err := b.Message("wavefront.gen.v2026_05_17.Item"); err != nil {
		t.Errorf("map value $ref target Item not collected: %v", err)
	}
}

// TestAddNullableAnyOfLowersToProto3Optional: a 3.1 anyOf:[T,{type:null}]
// property lowers to a proto3 optional field, for both a scalar leaf and a
// $ref. The $ref target is collected into the descriptor set. (#112)
func TestAddNullableAnyOfLowersToProto3Optional(t *testing.T) {
	in := writeOpenAPI(t, nullableAnyOfOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}

	node, err := b.Message("wavefront.gen.v2026_05_17.Node")
	if err != nil {
		t.Fatalf("resolve Node: %v", err)
	}

	// A plain proto3 scalar has no presence; the nullable scalar does.
	if id := node.Fields().ByName("id"); id == nil || id.HasPresence() {
		t.Error("Node.id should be a plain scalar with no presence")
	}
	if label := node.Fields().ByName("label"); label == nil || !label.HasPresence() {
		t.Error("Node.label (nullable anyOf scalar) should be a proto3 optional with presence")
	}

	// The nullable $ref is a message field referencing Meta, with presence.
	meta := node.Fields().ByName("meta")
	if meta == nil || meta.Message() == nil || !strings.HasSuffix(string(meta.Message().FullName()), ".Meta") {
		t.Fatal("Node.meta (nullable anyOf $ref) should be a message field referencing Meta")
	}
	if !meta.HasPresence() {
		t.Error("Node.meta (nullable anyOf $ref) should have presence")
	}

	// The nullable $ref's target was walked into the descriptor set.
	if _, err := b.Message("wavefront.gen.v2026_05_17.Meta"); err != nil {
		t.Errorf("nullable $ref target Meta not collected: %v", err)
	}
}

// untaggedUnionOpenAPI exercises #121's untagged-union and unconstrained-schema
// lowering. None of these shapes carries a discriminator, so each is a bare JSON
// value on the wire that proto3 oneof (a tagged union) cannot decode; the
// correct target is google.protobuf.Value:
//   - loc: an array whose items are an untagged anyOf of scalars (the FastAPI
//     ValidationError.loc shape) → repeated google.protobuf.Value;
//   - code: a property-level untagged oneOf → google.protobuf.Value;
//   - either: a property-level untagged anyOf of $refs → google.protobuf.Value
//     (the member messages A/B are absorbed into Value, not collected);
//   - extra: an unconstrained {} → google.protobuf.Value.
const untaggedUnionOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/poly": {
      "post": {
        "operationId": "poly",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Poly"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Poly"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Poly": {"type": "object", "properties": {
        "loc": {"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}},
        "code": {"oneOf": [{"type": "string"}, {"type": "integer"}]},
        "either": {"anyOf": [{"$ref": "#/components/schemas/A"}, {"$ref": "#/components/schemas/B"}]},
        "extra": {}
      }},
      "A": {"type": "object", "properties": {"a": {"type": "string"}}},
      "B": {"type": "object", "properties": {"b": {"type": "string"}}}
    }
  }
}`

// TestAddUntaggedUnionAndUnconstrainedLowerToValue: untagged anyOf/oneOf (no
// discriminator) and the unconstrained {} schema lower to google.protobuf.Value,
// singular at the property level and repeated as array items. The bundle loads,
// which proves the synthetic google/protobuf/struct.proto dependency resolves. (#121)
func TestAddUntaggedUnionAndUnconstrainedLowerToValue(t *testing.T) {
	in := writeOpenAPI(t, untaggedUnionOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	poly, err := b.Message("wavefront.gen.v2026_05_17.Poly")
	if err != nil {
		t.Fatalf("resolve Poly: %v", err)
	}

	loc := poly.Fields().ByName("loc")
	if loc == nil || !loc.IsList() {
		t.Fatal("Poly.loc (array of untagged anyOf) should be a repeated field")
	}
	if loc.Message() == nil || string(loc.Message().FullName()) != "google.protobuf.Value" {
		t.Errorf("Poly.loc element type = %v, want google.protobuf.Value", fullName(loc))
	}

	for _, name := range []string{"code", "either", "extra"} {
		f := poly.Fields().ByName(protoName(name))
		if f == nil || f.IsList() {
			t.Errorf("Poly.%s should be a singular message field", name)
			continue
		}
		if f.Message() == nil || string(f.Message().FullName()) != "google.protobuf.Value" {
			t.Errorf("Poly.%s type = %v, want google.protobuf.Value", name, fullName(f))
		}
	}
}

// openObjectOpenAPI exercises #121's open-object lowering: an object property
// with additionalProperties:true or additionalProperties:{} and no declared
// properties of its own is dict[str, Any] and lowers to google.protobuf.Struct.
const openObjectOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/open": {
      "post": {
        "operationId": "open",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Open": {"type": "object", "properties": {
        "meta": {"type": "object", "additionalProperties": true},
        "bag": {"type": "object", "additionalProperties": {}}
      }}
    }
  }
}`

// TestAddOpenObjectLowersToStruct: an open object (additionalProperties:true or
// {}, no declared properties) lowers to google.protobuf.Struct rather than a
// proto3 map; a Struct decodes a bare JSON object directly. (#121)
func TestAddOpenObjectLowersToStruct(t *testing.T) {
	in := writeOpenAPI(t, openObjectOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	open, err := b.Message("wavefront.gen.v2026_05_17.Open")
	if err != nil {
		t.Fatalf("resolve Open: %v", err)
	}
	for _, name := range []string{"meta", "bag"} {
		f := open.Fields().ByName(protoName(name))
		if f == nil || f.IsMap() || f.IsList() {
			t.Errorf("Open.%s (open object) should be a singular message field, not a map/list", name)
			continue
		}
		if f.Message() == nil || string(f.Message().FullName()) != "google.protobuf.Struct" {
			t.Errorf("Open.%s type = %v, want google.protobuf.Struct", name, fullName(f))
		}
	}
}

// discriminatedUnionOpenAPI exercises the typed discriminated-union lowering
// (#132). A tagged anyOf/oneOf carrying a sibling discriminator with an
// explicit mapping lowers to a generated wrapper message whose single `oneof`
// carries one field per mapped member. The adapter transforms between the
// OpenAPI flattened upstream wire shape (discriminator property + member
// fields at the top level) and the wrapped protojson shape. pet is a
// property-level discriminated anyOf; pets is an array whose items are a
// discriminated oneOf.
const discriminatedUnionOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/pet": {
      "post": {
        "operationId": "pet",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/PetEnvelope"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/PetEnvelope"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "PetEnvelope": {"type": "object", "properties": {
        "pet": {
          "anyOf": [{"$ref": "#/components/schemas/Cat"}, {"$ref": "#/components/schemas/Dog"}],
          "discriminator": {"propertyName": "petType", "mapping": {"cat": "#/components/schemas/Cat", "dog": "#/components/schemas/Dog"}}
        },
        "pets": {"type": "array", "items": {
          "oneOf": [{"$ref": "#/components/schemas/Cat"}, {"$ref": "#/components/schemas/Dog"}],
          "discriminator": {"propertyName": "petType", "mapping": {"cat": "#/components/schemas/Cat", "dog": "#/components/schemas/Dog"}}
        }}
      }},
      "Cat": {"type": "object", "properties": {"petType": {"type": "string"}, "meow": {"type": "string"}, "count": {"type": "integer", "format": "int64"}}},
      "Dog": {"type": "object", "properties": {"petType": {"type": "string"}, "woof": {"type": "string"}}}
    }
  }
}`

// TestAddDiscriminatedUnionLowersToTypedOneof: a mapped discriminated
// anyOf/oneOf lowers to a nested wrapper message carrying a proto3 oneof —
// singular at the property level, repeated as array items (#132). The member
// messages (Cat, Dog) are collected as regular proto messages so a client
// decodes a typed variant rather than an opaque Struct.
func TestAddDiscriminatedUnionLowersToTypedOneof(t *testing.T) {
	in := writeOpenAPI(t, discriminatedUnionOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	env, err := b.Message("wavefront.gen.v2026_05_17.PetEnvelope")
	if err != nil {
		t.Fatalf("resolve PetEnvelope: %v", err)
	}

	pet := env.Fields().ByName("pet")
	if pet == nil || pet.IsList() {
		t.Fatal("PetEnvelope.pet (discriminated anyOf) should be a singular message field")
	}
	if pet.Message() == nil || string(pet.Message().FullName()) != "wavefront.gen.v2026_05_17.PetEnvelope.PetVariant" {
		t.Errorf("PetEnvelope.pet type = %v, want wavefront.gen.v2026_05_17.PetEnvelope.PetVariant", fullName(pet))
	}

	pets := env.Fields().ByName("pets")
	if pets == nil || !pets.IsList() {
		t.Fatal("PetEnvelope.pets (array of discriminated oneOf) should be a repeated field")
	}
	if pets.Message() == nil || string(pets.Message().FullName()) != "wavefront.gen.v2026_05_17.PetEnvelope.PetsVariant" {
		t.Errorf("PetEnvelope.pets element type = %v, want wavefront.gen.v2026_05_17.PetEnvelope.PetsVariant", fullName(pets))
	}

	// The wrapper message carries one oneof whose members are the mapped
	// variants; verify the shape so the adapter's transform assumptions hold.
	wrapper := pet.Message()
	if wrapper.Oneofs().Len() != 1 {
		t.Fatalf("PetVariant must declare exactly one oneof, got %d", wrapper.Oneofs().Len())
	}
	oneof := wrapper.Oneofs().Get(0)
	for _, name := range []string{"cat", "dog"} {
		f := wrapper.Fields().ByName(protoreflect.Name(name))
		if f == nil || f.ContainingOneof() == nil || f.ContainingOneof() != oneof {
			t.Errorf("PetVariant.%s should be a member of the discriminator oneof", name)
			continue
		}
		if f.Message() == nil {
			t.Errorf("PetVariant.%s should be a message type", name)
		}
	}

	// Union members are promoted to top-level messages, not absorbed into a WKT.
	for _, name := range []string{"Cat", "Dog"} {
		if _, err := b.Message("wavefront.gen.v2026_05_17." + name); err != nil {
			t.Errorf("union member %s should be collected as a typed message: %v", name, err)
		}
	}

	// The discriminators sidecar records the propertyName + mapping the adapter
	// needs; verify both wrappers were registered.
	for _, wrapperName := range []string{
		"wavefront.gen.v2026_05_17.PetEnvelope.PetVariant",
		"wavefront.gen.v2026_05_17.PetEnvelope.PetsVariant",
	} {
		prop, mapping, ok := b.Discriminator(wrapperName)
		if !ok {
			t.Errorf("Discriminator(%s) not registered", wrapperName)
			continue
		}
		if prop != "petType" {
			t.Errorf("Discriminator(%s).propertyName = %q, want petType", wrapperName, prop)
		}
		if mapping["cat"] != "cat" || mapping["dog"] != "dog" {
			t.Errorf("Discriminator(%s).mapping = %v, want cat->cat, dog->dog", wrapperName, mapping)
		}
	}
}

// TestDiscriminatedUnionRoundTripsViaAdapter is the end-to-end proof for #132:
// a generated bundle whose discriminated-union property lowers to a typed
// oneof wrapper round-trips a realistic flattened upstream body through the
// ProtoJSON adapter — upstream flat JSON → wrapped protojson → typed proto →
// adapter output flat JSON. The pre-#132 Struct lowering accepted this body
// as an opaque object; the point of this test is that the client now sees a
// typed Cat variant instead.
func TestDiscriminatedUnionRoundTripsViaAdapter(t *testing.T) {
	in := writeOpenAPI(t, discriminatedUnionOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}

	a := adapter.NewProtoJSON(b)
	bind := discBinding{
		method: "POST", route: "/v3/pet",
		req:  "wavefront.gen.v2026_05_17.PetEnvelope",
		resp: "wavefront.gen.v2026_05_17.PetEnvelope",
	}

	// EncodeResponse: upstream delivers flat JSON; adapter wraps for protojson
	// and emits typed proto. Decoding the proto back must expose the typed Cat
	// variant via the oneof.
	const upstream = `{"pet":{"petType":"cat","meow":"purr"},"pets":[{"petType":"dog","woof":"bark"}]}`
	protoOut, _, werr := a.EncodeResponse(bind, []byte(upstream))
	if werr != nil {
		t.Fatalf("EncodeResponse flat upstream: %v", werr)
	}
	env, err := b.Message("wavefront.gen.v2026_05_17.PetEnvelope")
	if err != nil {
		t.Fatalf("resolve PetEnvelope: %v", err)
	}
	msg := dynamicpb.NewMessage(env)
	if err := proto.Unmarshal(protoOut, msg); err != nil {
		t.Fatalf("adapter output is not valid protobuf: %v", err)
	}
	// pet is a wrapper message whose active oneof member exposes Cat.meow.
	pet := msg.Get(env.Fields().ByName("pet")).Message()
	variant := pet.Descriptor().Oneofs().ByName("variant")
	active := pet.WhichOneof(variant)
	if active == nil {
		t.Fatal("PetEnvelope.pet oneof has no active member after decoding flat upstream")
	}
	if string(active.Name()) != "cat" {
		t.Errorf("active oneof field = %q, want cat", active.Name())
	}
	catMsg := pet.Get(active).Message()
	if got := catMsg.Get(catMsg.Descriptor().Fields().ByName("meow")).String(); got != "purr" {
		t.Errorf("Cat.meow = %q, want purr", got)
	}

	// DecodeRequest: a proto with the typed oneof set must emit the flattened
	// upstream shape (discriminator + member fields at the top level, no "cat"
	// wrapping key).
	call, werr := a.DecodeRequest(bind, protoOut)
	if werr != nil {
		t.Fatalf("DecodeRequest proto: %v", werr)
	}
	var decoded map[string]any
	if err := json.Unmarshal(call.Body, &decoded); err != nil {
		t.Fatalf("adapter body is not JSON: %v (body=%s)", err, call.Body)
	}
	flatPet, ok := decoded["pet"].(map[string]any)
	if !ok {
		t.Fatalf("decoded.pet is not an object: %v", decoded["pet"])
	}
	if flatPet["petType"] != "cat" {
		t.Errorf("decoded.pet.petType = %v, want cat (adapter must restore the discriminator)", flatPet["petType"])
	}
	if flatPet["meow"] != "purr" {
		t.Errorf("decoded.pet.meow = %v, want purr", flatPet["meow"])
	}
	if _, wrapped := flatPet["cat"]; wrapped {
		t.Errorf("decoded.pet still carries the wrapped shape %v; adapter failed to flatten", flatPet)
	}
}

// TestAdapterPreservesLargeInt64AcrossBundleDiscriminatorCapability covers
// loaded bundles both without and with discriminator entries. Bundle always
// exposes the optional resolver capability, so neither path may decode JSON
// integers through float64 before protojson sees them.
func TestAdapterPreservesLargeInt64AcrossBundleDiscriminatorCapability(t *testing.T) {
	cases := []struct {
		name, openapi, message, body string
	}{
		{
			name:    "bundle without discriminator entries",
			openapi: sampleOpenAPI,
			message: "wavefront.gen.v2026_05_17.EchoRequest",
			body:    `{"count":9007199254740993}`,
		},
		{
			name:    "bundle with discriminator entries",
			openapi: discriminatedUnionOpenAPI,
			message: "wavefront.gen.v2026_05_17.PetEnvelope",
			body:    `{"pet":{"petType":"cat","meow":"purr","count":9007199254740993}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := writeOpenAPI(t, tc.openapi)
			out := t.TempDir()
			if err := bundlegen.Add(in, out, false); err != nil {
				t.Fatalf("Add: %v", err)
			}
			b, err := bundle.Load(out)
			if err != nil {
				t.Fatalf("generated bundle did not load: %v", err)
			}
			a := adapter.NewProtoJSON(b)
			bind := discBinding{method: "POST", route: "/round-trip", req: tc.message, resp: tc.message}
			protoOut, _, werr := a.EncodeResponse(bind, []byte(tc.body))
			if werr != nil {
				t.Fatalf("EncodeResponse: %v", werr)
			}
			call, werr := a.DecodeRequest(bind, protoOut)
			if werr != nil {
				t.Fatalf("DecodeRequest: %v", werr)
			}
			got, err := decodeRoundTripJSON(string(call.Body))
			if err != nil {
				t.Fatalf("decode round-trip body %s: %v", call.Body, err)
			}
			want, err := decodeRoundTripJSON(tc.body)
			if err != nil {
				t.Fatalf("decode expected body %s: %v", tc.body, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("round-trip body = %s, want %s", call.Body, tc.body)
			}
		})
	}
}

func decodeRoundTripJSON(body string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, err
	}
	switch err := dec.Decode(new(any)); err {
	case io.EOF:
		return value, nil
	case nil:
		return nil, errors.New("multiple top-level JSON values")
	default:
		return nil, err
	}
}

func TestDecodeRoundTripJSONRequiresSingleValue(t *testing.T) {
	const body = `{"count":9007199254740993}`
	for _, suffix := range []string{` {}`, ` invalid`} {
		if _, err := decodeRoundTripJSON(body + suffix); err == nil {
			t.Errorf("accepted trailing data %q", suffix)
		}
	}
	got, err := decodeRoundTripJSON(body + " \n\t")
	want := map[string]any{"count": json.Number("9007199254740993")}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("decoded value = %#v, error = %v, want %#v", got, err, want)
	}
}

type discBinding struct {
	method, route, req, resp string
}

func (d discBinding) Method() string                    { return d.method }
func (d discBinding) Route() string                     { return d.route }
func (d discBinding) RequestMessage() string            { return d.req }
func (d discBinding) ResponseMessage() string           { return d.resp }
func (d discBinding) ErrorMessage(_ int) (string, bool) { return "", false }

// nestedDiscriminatorOpenAPI exercises nested mapped discriminated unions: Zoo
// has a `pet` discriminator (cat|dog); the dog variant itself has a `toy`
// discriminator (ball|bone). The adapter must recurse through the chosen pet
// variant so the inner discriminator is flattened/wrapped too.
const nestedDiscriminatorOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/zoo": {
      "post": {
        "operationId": "zoo",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Zoo"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Zoo"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Zoo": {"type": "object", "properties": {
        "pet": {
          "anyOf": [{"$ref": "#/components/schemas/Cat"}, {"$ref": "#/components/schemas/Dog"}],
          "discriminator": {"propertyName": "petType", "mapping": {"cat": "#/components/schemas/Cat", "dog": "#/components/schemas/Dog"}}
        }
      }},
      "Cat": {"type": "object", "properties": {"petType": {"type": "string"}, "meow": {"type": "string"}}},
      "Dog": {"type": "object", "properties": {
        "petType": {"type": "string"},
        "bark": {"type": "string"},
        "toy": {
          "anyOf": [{"$ref": "#/components/schemas/Ball"}, {"$ref": "#/components/schemas/Bone"}],
          "discriminator": {"propertyName": "toyKind", "mapping": {"ball": "#/components/schemas/Ball", "bone": "#/components/schemas/Bone"}}
        }
      }},
      "Ball": {"type": "object", "properties": {"toyKind": {"type": "string"}, "bounce": {"type": "string"}}},
      "Bone": {"type": "object", "properties": {"toyKind": {"type": "string"}, "chew": {"type": "string"}}}
    }
  }
}`

// unmappedDiscriminatorOpenAPI: a discriminator present but with no explicit
// mapping. The typed-oneof path requires an explicit mapping (per #129's note
// on per-version package ambiguity), so this stays with the pre-#132 Struct
// lowering — a backward-compatibility guarantee for existing bundles.
const unmappedDiscriminatorOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/pet": {
      "post": {
        "operationId": "pet",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Env"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Env"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "Env": {"type": "object", "properties": {
        "pet": {
          "anyOf": [{"$ref": "#/components/schemas/Cat"}, {"$ref": "#/components/schemas/Dog"}],
          "discriminator": {"propertyName": "petType"}
        }
      }},
      "Cat": {"type": "object", "properties": {"petType": {"type": "string"}, "meow": {"type": "string"}}},
      "Dog": {"type": "object", "properties": {"petType": {"type": "string"}, "woof": {"type": "string"}}}
    }
  }
}`

// TestDiscriminatorWithoutMappingStaysAsStruct: a discriminator with no
// explicit mapping cannot be lowered to a typed oneof (the implicit
// name-based mapping is ambiguous across per-version proto packages), so it
// keeps the pre-#132 Struct lowering. No discriminators.yaml is written.
func TestDiscriminatorWithoutMappingStaysAsStruct(t *testing.T) {
	in := writeOpenAPI(t, unmappedDiscriminatorOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// No discriminators sidecar should exist on this layer.
	if _, err := os.Stat(filepath.Join(out, "2026-05-17", "discriminators.yaml")); !os.IsNotExist(err) {
		t.Fatalf("discriminators.yaml should not exist for an unmapped discriminator: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	env, err := b.Message("wavefront.gen.v2026_05_17.Env")
	if err != nil {
		t.Fatalf("resolve Env: %v", err)
	}
	pet := env.Fields().ByName("pet")
	if pet == nil || pet.Message() == nil || string(pet.Message().FullName()) != "google.protobuf.Struct" {
		t.Errorf("Env.pet should remain google.protobuf.Struct without a mapping, got %v", fullName(pet))
	}
}

// TestDiscriminatorMappingMustMatchUnionBranches keeps the Struct fallback
// when an explicit mapping is only partial or introduces a schema outside the
// union. A typed wrapper is safe only when both target sets are equal.
func TestDiscriminatorMappingMustMatchUnionBranches(t *testing.T) {
	const fullMapping = `{"cat": "#/components/schemas/Cat", "dog": "#/components/schemas/Dog"}`
	const dogSchema = `"Dog": {"type": "object", "properties": {"petType": {"type": "string"}, "woof": {"type": "string"}}}`
	cases := []struct {
		name, mapping, extraSchema string
	}{
		{
			name:    "partial mapping drops union branch",
			mapping: `{"cat": "#/components/schemas/Cat"}`,
		},
		{
			name:    "mapping adds target outside union",
			mapping: `{"cat": "#/components/schemas/Cat", "dog": "#/components/schemas/Dog", "bird": "#/components/schemas/Bird"}`,
			extraSchema: `,
      "Bird": {"type": "object", "properties": {"petType": {"type": "string"}, "chirp": {"type": "string"}}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := strings.ReplaceAll(discriminatedUnionOpenAPI, fullMapping, tc.mapping)
			doc = strings.Replace(doc, dogSchema, dogSchema+tc.extraSchema, 1)
			in := writeOpenAPI(t, doc)
			out := t.TempDir()
			if err := bundlegen.Add(in, out, false); err != nil {
				t.Fatalf("Add: %v", err)
			}
			if _, err := os.Stat(filepath.Join(out, "2026-05-17", "discriminators.yaml")); !os.IsNotExist(err) {
				t.Fatalf("discriminators.yaml should not exist for mismatched mapping: %v", err)
			}
			b, err := bundle.Load(out)
			if err != nil {
				t.Fatalf("generated bundle did not load: %v", err)
			}
			env, err := b.Message("wavefront.gen.v2026_05_17.PetEnvelope")
			if err != nil {
				t.Fatalf("resolve PetEnvelope: %v", err)
			}
			pet := env.Fields().ByName("pet")
			if pet == nil || pet.Message() == nil || string(pet.Message().FullName()) != "google.protobuf.Struct" {
				t.Fatalf("PetEnvelope.pet = %v, want google.protobuf.Struct fallback", fullName(pet))
			}
		})
	}
}

// TestNestedDiscriminatedUnionsRoundTripViaAdapter: a discriminated union
// whose variant itself contains another discriminated union round-trips
// through the adapter. The walker must recurse into the chosen variant so
// the inner wrapper's flatten/wrap transform fires too (#132).
func TestNestedDiscriminatedUnionsRoundTripViaAdapter(t *testing.T) {
	in := writeOpenAPI(t, nestedDiscriminatorOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	a := adapter.NewProtoJSON(b)
	bind := discBinding{
		method: "POST", route: "/v3/zoo",
		req:  "wavefront.gen.v2026_05_17.Zoo",
		resp: "wavefront.gen.v2026_05_17.Zoo",
	}

	const upstream = `{"pet":{"petType":"dog","bark":"woof","toy":{"toyKind":"ball","bounce":"high"}}}`
	protoOut, _, werr := a.EncodeResponse(bind, []byte(upstream))
	if werr != nil {
		t.Fatalf("EncodeResponse nested: %v", werr)
	}
	zooMD, err := b.Message("wavefront.gen.v2026_05_17.Zoo")
	if err != nil {
		t.Fatalf("resolve Zoo: %v", err)
	}
	zoo := dynamicpb.NewMessage(zooMD)
	if err := proto.Unmarshal(protoOut, zoo); err != nil {
		t.Fatalf("output is not valid protobuf: %v", err)
	}
	pet := zoo.Get(zooMD.Fields().ByName("pet")).Message()
	activePet := pet.WhichOneof(pet.Descriptor().Oneofs().ByName("variant"))
	if activePet == nil || string(activePet.Name()) != "dog" {
		t.Fatalf("outer oneof active = %v, want dog", activePet)
	}
	dog := pet.Get(activePet).Message()
	toy := dog.Get(dog.Descriptor().Fields().ByName("toy")).Message()
	activeToy := toy.WhichOneof(toy.Descriptor().Oneofs().ByName("variant"))
	if activeToy == nil || string(activeToy.Name()) != "ball" {
		t.Fatalf("inner oneof active = %v, want ball", activeToy)
	}
	ball := toy.Get(activeToy).Message()
	if got := ball.Get(ball.Descriptor().Fields().ByName("bounce")).String(); got != "high" {
		t.Errorf("inner Ball.bounce = %q, want high", got)
	}

	// Round-trip back out: the inner discriminator property must be restored.
	call, werr := a.DecodeRequest(bind, protoOut)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	var decoded map[string]any
	if err := json.Unmarshal(call.Body, &decoded); err != nil {
		t.Fatalf("adapter body is not JSON: %v (body=%s)", err, call.Body)
	}
	flatPet := decoded["pet"].(map[string]any)
	flatToy, ok := flatPet["toy"].(map[string]any)
	if !ok {
		t.Fatalf("decoded.pet.toy is not an object: %v", flatPet["toy"])
	}
	if flatToy["toyKind"] != "ball" {
		t.Errorf("decoded.pet.toy.toyKind = %v, want ball (inner discriminator must be flattened)", flatToy["toyKind"])
	}
	if _, wrapped := flatToy["ball"]; wrapped {
		t.Errorf("decoded.pet.toy still wrapped: %v", flatToy)
	}
}

// validationErrorOpenAPI is the FastAPI auto-emitted 422 surface: an operation
// whose 422 binds HTTPValidationError, whose detail is a list of ValidationError
// whose loc is an untagged anyOf of string|integer. This is the reference
// consumer's blocker — the shape #121 exists to type.
const validationErrorOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/items": {
      "post": {
        "operationId": "createItem",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Item"}}}},
        "responses": {
          "200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Item"}}}},
          "422": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/HTTPValidationError"}}}}
        }
      }
    }
  },
  "components": {
    "schemas": {
      "Item": {"type": "object", "properties": {"name": {"type": "string"}}},
      "HTTPValidationError": {"type": "object", "properties": {
        "detail": {"type": "array", "items": {"$ref": "#/components/schemas/ValidationError"}}
      }},
      "ValidationError": {"type": "object", "properties": {
        "loc": {"type": "array", "items": {"anyOf": [{"type": "string"}, {"type": "integer"}]}},
        "msg": {"type": "string"},
        "type": {"type": "string"}
      }}
    }
  }
}`

// TestGeneratedValidationErrorBundleDecodesRealistic422 is the end-to-end proof
// for #121: a generated bundle whose loc field is repeated google.protobuf.Value
// actually decodes a realistic FastAPI 422 body through the same dynamicpb +
// protojson machinery the adapter uses. Before #121 the untagged union lowered
// to a proto3 oneof and this Unmarshal failed (the transform_failed/502 the
// consumer hit). The mixed string/integer loc array is the crux. (#121)
func TestGeneratedValidationErrorBundleDecodesRealistic422(t *testing.T) {
	in := writeOpenAPI(t, validationErrorOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	md, err := b.Message("wavefront.gen.v2026_05_17.HTTPValidationError")
	if err != nil {
		t.Fatalf("resolve HTTPValidationError: %v", err)
	}

	const body = `{"detail":[{"loc":["body","items",0],"msg":"field required","type":"missing"}]}`
	msg := dynamicpb.NewMessage(md)
	if err := protojson.Unmarshal([]byte(body), msg); err != nil {
		t.Fatalf("decode realistic 422 body: %v", err)
	}

	detailFD := md.Fields().ByName("detail")
	detail := msg.Get(detailFD).List()
	if detail.Len() != 1 {
		t.Fatalf("detail length = %d, want 1", detail.Len())
	}
	ve := detail.Get(0).Message()
	locFD := detailFD.Message().Fields().ByName("loc")
	loc := ve.Get(locFD).List()
	if loc.Len() != 3 {
		t.Fatalf("loc length = %d, want 3 (mixed string/integer)", loc.Len())
	}

	// Re-encode and confirm the mixed scalars survived the round-trip.
	reEncoded, err := protojson.Marshal(msg)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	for _, want := range []string{`"body"`, `"items"`, `0`} {
		if !strings.Contains(string(reEncoded), want) {
			t.Errorf("re-encoded body %s missing %q", reEncoded, want)
		}
	}
}

// emptyObjectOpenAPI carries a component that is an explicitly-empty object —
// {"type":"object","properties":{}} — the shape FastAPI emits for a model with
// no fields (a bare acknowledgement). It must bundle as a zero-field proto
// message rather than being rejected. (#118)
const emptyObjectOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/ack": {
      "post": {
        "operationId": "doAck",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/AckRequest"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Ack"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "AckRequest": {"type": "object", "properties": {"id": {"type": "string"}}},
      "Ack": {"type": "object", "properties": {}}
    }
  }
}`

// TestAddAcceptsEmptyObjectSchema: an explicitly-empty object schema
// ({"type":"object","properties":{}}) bundles as a zero-field proto message; a
// bare {"type":"object"} with no properties key stays a hard error — the
// open/untyped-object boundary. (#118)
func TestAddAcceptsEmptyObjectSchema(t *testing.T) {
	in := writeOpenAPI(t, emptyObjectOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add explicit-empty object: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	ack, err := b.Message("wavefront.gen.v2026_05_17.Ack")
	if err != nil {
		t.Fatalf("resolve Ack: %v", err)
	}
	if n := ack.Fields().Len(); n != 0 {
		t.Errorf("Ack should be a zero-field message, has %d field(s)", n)
	}

	// A bare {"type":"object"} with no properties key is an open/untyped object.
	// #134 lowers that shape to Struct; when it is body-bound, the contract names
	// Struct directly rather than confusing it with the zero-field model above.
	const noPropsKeyOpenAPI = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/ack": {
      "post": {
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}}}
      }
    }
  },
  "components": {"schemas": {"Open": {"type": "object"}}}
}`
	openOut := t.TempDir()
	if err := bundlegen.Add(writeOpenAPI(t, noPropsKeyOpenAPI), openOut, false); err != nil {
		t.Fatalf("Add bare open object: %v", err)
	}
	openBundle, err := bundle.Load(openOut)
	if err != nil {
		t.Fatalf("load bare open-object bundle: %v", err)
	}
	openContract, ok := openBundle.Lookup("/v3/ack", "POST", "2026-05-17")
	if !ok {
		t.Fatal("bare open-object contract not found")
	}
	if got := openContract.RequestMessage(); got != "google.protobuf.Struct" {
		t.Errorf("bare open-object request_message = %q, want google.protobuf.Struct", got)
	}
}

// addLayer writes a minimal valid layer <bundleDir>/<version>/ by hand —
// Remove only inspects the directory layout, not the layer contents.
func addLayer(t *testing.T, bundleDir, version string) {
	t.Helper()
	ld := filepath.Join(bundleDir, version)
	if err := os.MkdirAll(ld, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", ld, err)
	}
	if err := os.WriteFile(filepath.Join(ld, "versions.yaml"), []byte("version: 1\n"), 0o600); err != nil {
		t.Fatalf("write versions.yaml: %v", err)
	}
}

func TestRemoveDeletesTheOldestLayer(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-11")
	addLayer(t, bundleDir, "2026-05")
	if err := bundlegen.Remove(bundleDir, "2024-11"); err != nil {
		t.Fatalf("Remove oldest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2024-11")); !os.IsNotExist(err) {
		t.Fatal("layer 2024-11 still present after Remove")
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05")); err != nil {
		t.Fatalf("layer 2026-05 should remain: %v", err)
	}
}

func TestRemoveRefusesANonOldestLayer(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-11")
	addLayer(t, bundleDir, "2026-05")
	if err := bundlegen.Remove(bundleDir, "2026-05"); err == nil {
		t.Fatal("Remove of a non-oldest layer: expected a hard error, got nil")
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05")); err != nil {
		t.Fatalf("layer 2026-05 must remain after a refused Remove: %v", err)
	}
}

func TestRemoveRefusesTheOnlyLayer(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-11")
	if err := bundlegen.Remove(bundleDir, "2024-11"); err == nil {
		t.Fatal("Remove of the only/current layer: expected a hard error, got nil")
	}
}

func TestRemoveRefusesAnUnknownVersion(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-11")
	addLayer(t, bundleDir, "2026-05")
	if err := bundlegen.Remove(bundleDir, "2030-01"); err == nil {
		t.Fatal("Remove of an absent version: expected a hard error, got nil")
	}
}

func TestAddRefusesToOverwriteAnExistingVersion(t *testing.T) {
	in := writeOpenAPI(t, sampleOpenAPI)
	bundleDir := t.TempDir()
	if err := bundlegen.Add(in, bundleDir, false); err != nil {
		t.Fatalf("first Add: %v", err)
	}
	if err := bundlegen.Add(in, bundleDir, false); err == nil {
		t.Fatal("second Add of the same version: expected a hard error, got nil")
	}
}

// twoRouteOpenAPI is a one-route variant of the multi-route fixture; the
// force-overwrite tests need a second OpenAPI shape that resolves to the
// same info.version so a re-add with --force visibly replaces the layer
// contents.
const sampleOpenAPIExtraRoute = `{
  "openapi": "3.0.0",
  "info": {"title": "acme", "version": "2026-05-17"},
  "paths": {
    "/v3/echo": {
      "post": {
        "operationId": "echo",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoRequest"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoReply"}}}}}
      }
    },
    "/v3/ping": {
      "post": {
        "operationId": "ping",
        "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoRequest"}}}},
        "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/EchoReply"}}}}}
      }
    }
  },
  "components": {
    "schemas": {
      "EchoRequest": {"type": "object", "properties": {
        "text": {"type": "string"}
      }},
      "EchoReply": {"type": "object", "properties": {
        "text": {"type": "string"}
      }}
    }
  }
}`

// TestAddForceOverwritesExistingVersion is the inverse of
// TestAddRefusesToOverwriteAnExistingVersion: with force=true, a second
// Add against the same info.version replaces the existing layer dir,
// and the new content is what's on disk.
func TestAddForceOverwritesExistingVersion(t *testing.T) {
	in1 := writeOpenAPI(t, sampleOpenAPI)
	in2 := writeOpenAPI(t, sampleOpenAPIExtraRoute)
	bundleDir := t.TempDir()
	if err := bundlegen.Add(in1, bundleDir, false); err != nil {
		t.Fatalf("first Add: %v", err)
	}
	// Pre-condition: the single-route version is on disk.
	versionsPath := filepath.Join(bundleDir, "2026-05-17", "versions.yaml")
	pre, err := os.ReadFile(versionsPath)
	if err != nil {
		t.Fatalf("read versions.yaml after first add: %v", err)
	}
	if strings.Contains(string(pre), "/v3/ping") {
		t.Fatalf("pre-condition violated: first add already contains /v3/ping:\n%s", pre)
	}

	// Force-overwrite with the two-route OpenAPI.
	if err := bundlegen.Add(in2, bundleDir, true); err != nil {
		t.Fatalf("second Add with force=true: %v", err)
	}
	post, err := os.ReadFile(versionsPath)
	if err != nil {
		t.Fatalf("read versions.yaml after force re-add: %v", err)
	}
	if !strings.Contains(string(post), "/v3/ping") {
		t.Errorf("force re-add did not replace the layer; /v3/ping missing from versions.yaml:\n%s", post)
	}
	if !strings.Contains(string(post), "/v3/echo") {
		t.Errorf("force re-add lost the original route /v3/echo:\n%s", post)
	}

	// The bundle must still load cleanly after a force overwrite.
	if _, err := bundle.Load(bundleDir); err != nil {
		t.Errorf("bundle did not load after force re-add: %v", err)
	}
}

// TestAddForceIsANoOpWhenLayerAbsent confirms force=true on a fresh
// bundle (no existing layer) behaves like a regular add: the force is
// a no-op when there's nothing to overwrite.
func TestAddForceIsANoOpWhenLayerAbsent(t *testing.T) {
	in := writeOpenAPI(t, sampleOpenAPI)
	bundleDir := t.TempDir()
	if err := bundlegen.Add(in, bundleDir, true); err != nil {
		t.Fatalf("Add with force=true on a fresh bundle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bundleDir, "2026-05-17", "versions.yaml")); err != nil {
		t.Fatalf("force-add on a fresh bundle did not produce a layer: %v", err)
	}
}

// --- Retire tests ---

// resolutionOverrideCount parses resolution.yaml in bundleDir and returns the
// number of overrides present.
func resolutionOverrideCount(t *testing.T, bundleDir string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(bundleDir, "resolution.yaml"))
	if err != nil {
		t.Fatalf("read resolution.yaml: %v", err)
	}
	var rf struct {
		Overrides []struct {
			ContractVersion string `yaml:"contract_version"`
			Transform       *struct {
				Target   string `yaml:"target"`
				Request  any    `yaml:"request"`
				Response any    `yaml:"response"`
			} `yaml:"transform"`
		} `yaml:"overrides"`
	}
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("parse resolution.yaml: %v", err)
	}
	return len(rf.Overrides)
}

// resolutionTransformFor returns the transform block for a given version in
// resolution.yaml, or fails the test if none is found.
func resolutionTransformFor(t *testing.T, bundleDir, version string) struct {
	Target   string `yaml:"target"`
	Request  any    `yaml:"request"`
	Response any    `yaml:"response"`
} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(bundleDir, "resolution.yaml"))
	if err != nil {
		t.Fatalf("read resolution.yaml: %v", err)
	}
	var rf struct {
		Overrides []struct {
			ContractVersion string `yaml:"contract_version"`
			Transform       *struct {
				Target   string `yaml:"target"`
				Request  any    `yaml:"request"`
				Response any    `yaml:"response"`
			} `yaml:"transform"`
		} `yaml:"overrides"`
	}
	if err := yaml.Unmarshal(raw, &rf); err != nil {
		t.Fatalf("parse resolution.yaml: %v", err)
	}
	for _, ov := range rf.Overrides {
		if ov.ContractVersion == version && ov.Transform != nil {
			return *ov.Transform
		}
	}
	t.Fatalf("no transform override found for %q in resolution.yaml", version)
	return struct {
		Target   string `yaml:"target"`
		Request  any    `yaml:"request"`
		Response any    `yaml:"response"`
	}{}
}

func TestRetireScaffoldsAnOverride(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-01")
	addLayer(t, bundleDir, "2025-06")
	addLayer(t, bundleDir, "2026-11")

	if err := bundlegen.Retire(bundleDir, "2024-01"); err != nil {
		t.Fatalf("Retire: %v", err)
	}

	// resolution.yaml must exist with one override.
	if count := resolutionOverrideCount(t, bundleDir); count != 1 {
		t.Fatalf("override count = %d, want 1", count)
	}

	tr := resolutionTransformFor(t, bundleDir, "2024-01")
	if tr.Target != "2025-06" {
		t.Errorf("transform target = %q, want %q", tr.Target, "2025-06")
	}
	// Request and response must be present as empty sequences.
	if tr.Request == nil {
		t.Error("transform.request must be present (empty sequence)")
	}
	if tr.Response == nil {
		t.Error("transform.response must be present (empty sequence)")
	}
}

func TestRetireRefusesTheCurrentVersion(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-01")
	addLayer(t, bundleDir, "2026-11")

	if err := bundlegen.Retire(bundleDir, "2026-11"); err == nil {
		t.Fatal("Retire of the newest/current version: expected a hard error, got nil")
	}
}

func TestRetireRefusesAnUnknownVersion(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-01")
	addLayer(t, bundleDir, "2026-11")

	if err := bundlegen.Retire(bundleDir, "2020-01"); err == nil {
		t.Fatal("Retire of an absent version: expected a hard error, got nil")
	}
}

func TestRetireRefusesAnAlreadyOverriddenVersion(t *testing.T) {
	bundleDir := t.TempDir()
	addLayer(t, bundleDir, "2024-01")
	addLayer(t, bundleDir, "2026-11")

	// First retire succeeds.
	if err := bundlegen.Retire(bundleDir, "2024-01"); err != nil {
		t.Fatalf("first Retire: %v", err)
	}
	// Second retire of the same version must fail.
	if err := bundlegen.Retire(bundleDir, "2024-01"); err == nil {
		t.Fatal("second Retire of the same version: expected a hard error, got nil")
	}
}

func TestRetirePreservesExistingOverrides(t *testing.T) {
	// Use a real bundle so we can call bundle.Load at the end.
	fds := bundletest.FDSBytes(t)
	openapi := bundletest.ValidOpenAPI
	const versionsA = `version: 1
contracts:
  - contract_version: "2024-01"
    route: /v3/echo
    method: POST
    request_message: acme.v1.Ping
    response_message: acme.v1.Pong
`
	const versionsB = `version: 1
contracts:
  - contract_version: "2025-06"
    route: /v3/echo
    method: POST
    request_message: acme.v1.Ping
    response_message: acme.v1.Pong
`
	const versionsC = `version: 1
contracts:
  - contract_version: "2026-11"
    route: /v3/echo
    method: POST
    request_message: acme.v1.Ping
    response_message: acme.v1.Pong
`
	bundleDir := bundletest.MultiDir(t,
		bundletest.Layer{Name: "2024-01", Descriptors: fds, OpenAPI: openapi, Versions: versionsA},
		bundletest.Layer{Name: "2025-06", Descriptors: fds, OpenAPI: openapi, Versions: versionsB},
		bundletest.Layer{Name: "2026-11", Descriptors: fds, OpenAPI: openapi, Versions: versionsC},
	)

	// Seed a pre-existing override for 2025-06 (a route override).
	bundletest.WriteResolution(t, bundleDir, `version: 1
overrides:
  - contract_version: "2025-06"
    transform:
      target: "2026-11"
      request: []
      response: []
`)

	// Retire 2024-01 — must preserve the 2025-06 override.
	if err := bundlegen.Retire(bundleDir, "2024-01"); err != nil {
		t.Fatalf("Retire: %v", err)
	}

	// Both overrides must be present.
	if count := resolutionOverrideCount(t, bundleDir); count != 2 {
		t.Fatalf("override count = %d after retire, want 2", count)
	}

	// The new override for 2024-01 must have the right target.
	tr := resolutionTransformFor(t, bundleDir, "2024-01")
	if tr.Target != "2025-06" {
		t.Errorf("transform target for 2024-01 = %q, want %q", tr.Target, "2025-06")
	}

	// The whole bundle must still load cleanly (chains are valid).
	if _, err := bundle.Load(bundleDir); err != nil {
		t.Fatalf("bundle.Load after retire: %v", err)
	}
}

// --- Verify tests ---

func TestVerifyAcceptsAGoodBundle(t *testing.T) {
	// bundletest.Dir builds a single-layer bundle that Load accepts.
	bundleDir := bundletest.Dir(t, "")
	if err := bundlegen.Verify(bundleDir); err != nil {
		t.Fatalf("Verify on a good bundle: %v", err)
	}
}

func TestVerifyRejectsABrokenBundle(t *testing.T) {
	// Start with a valid bundle, then attach a resolution.yaml override that
	// names a version not present in the bundle — Load will reject it.
	bundleDir := bundletest.Dir(t, "")
	bundletest.WriteResolution(t, bundleDir, `version: 1
overrides:
  - contract_version: "9999-99"
    transform:
      target: "2024-11"
      request: []
      response: []
`)
	if err := bundlegen.Verify(bundleDir); err == nil {
		t.Fatal("Verify on a bundle with an unknown override version: expected a non-nil error, got nil")
	}
}

// sanitizeNamesOpenAPI carries names that are illegal proto identifiers: a
// dotted field key (a Pydantic alias to a namespaced wire key) and a hyphenated
// component name (Pydantic v2's -Input/-Output split). Both abort descriptor
// validation on v0.7.0; the generator must sanitize the proto identifier while
// preserving the original wire key via json_name. (#135)
const sanitizeNamesOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {"description": "ok",
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Out"}}}}}}}},
  "components": {"schemas": {
    "Out": {"type": "object", "properties": {
      "a.b": {"type": "string"},
      "child": {"$ref": "#/components/schemas/My-Model"}
    }},
    "My-Model": {"type": "object", "properties": {"id": {"type": "string"}}}
  }}
}`

// TestAddSanitizesIllegalFieldAndMessageNames: a dotted field key sanitizes to a
// legal proto name with the original key preserved as json_name; a hyphenated
// component sanitizes to a legal message name, the $ref field is rewritten to
// point at it, and the binding resolves (the bundle loads). (#135)
func TestAddSanitizesIllegalFieldAndMessageNames(t *testing.T) {
	in := writeOpenAPI(t, sanitizeNamesOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	outMsg, err := b.Message("wavefront.gen.v0.Out")
	if err != nil {
		t.Fatalf("resolve Out: %v", err)
	}

	// Dotted field key: proto Name sanitized, JSON (wire) key preserved.
	ab := outMsg.Fields().ByJSONName("a.b")
	if ab == nil {
		t.Fatal(`Out has no field with json_name "a.b"`)
	}
	if got := string(ab.Name()); got != "a_b" {
		t.Errorf(`dotted field proto name = %q, want "a_b"`, got)
	}
	if got := ab.JSONName(); got != "a.b" {
		t.Errorf(`dotted field json_name = %q, want "a.b" (wire key must be preserved)`, got)
	}

	// Hyphenated message: sanitized, resolvable, and the $ref field points at it.
	if _, err := b.Message("wavefront.gen.v0.My_Model"); err != nil {
		t.Errorf("sanitized message My_Model not resolvable: %v", err)
	}
	child := outMsg.Fields().ByName(protoName("child"))
	if child == nil || child.Message() == nil || string(child.Message().FullName()) != "wavefront.gen.v0.My_Model" {
		t.Errorf("child field should reference wavefront.gen.v0.My_Model, got %v", fullName(child))
	}

	// Wire round-trip: the original dotted key survives through protojson.
	const body = `{"a.b":"hi","child":{"id":"x"}}`
	msg := dynamicpb.NewMessage(outMsg)
	if err := protojson.Unmarshal([]byte(body), msg); err != nil {
		t.Fatalf("decode body with dotted key: %v", err)
	}
	re, err := protojson.Marshal(msg)
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !strings.Contains(string(re), `"a.b"`) {
		t.Errorf(`re-encoded body %s lost the dotted wire key "a.b"`, re)
	}
}

// sanitizeCollisionOpenAPI: two distinct keys ("a.b", "a-b") both sanitize to
// "a_b". They must get distinct proto field names (disambiguation) while keeping
// their distinct wire keys, never silently fused. (#135)
const sanitizeCollisionOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {"description": "ok",
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Out"}}}}}}}},
  "components": {"schemas": {
    "Out": {"type": "object", "properties": {
      "a.b": {"type": "string"},
      "a-b": {"type": "integer"}
    }}
  }}
}`

// TestAddDisambiguatesSanitizedFieldNameCollisions: colliding sanitized names
// are disambiguated, not fused — both wire keys survive. (#135)
func TestAddDisambiguatesSanitizedFieldNameCollisions(t *testing.T) {
	in := writeOpenAPI(t, sanitizeCollisionOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	outMsg, err := b.Message("wavefront.gen.v0.Out")
	if err != nil {
		t.Fatalf("resolve Out: %v", err)
	}
	dot := outMsg.Fields().ByJSONName("a.b")
	hyphen := outMsg.Fields().ByJSONName("a-b")
	if dot == nil || hyphen == nil {
		t.Fatal(`both "a.b" and "a-b" fields must be present by json_name`)
	}
	if dot.Name() == hyphen.Name() {
		t.Errorf("colliding fields share proto name %q; must be disambiguated", dot.Name())
	}
	for _, f := range []protoreflect.FieldDescriptor{dot, hyphen} {
		if name := string(f.Name()); strings.ContainsAny(name, ".-") {
			t.Errorf("proto field name %q still contains illegal characters", name)
		}
	}
	const body = `{"a.b":"hi","a-b":7}`
	msg := dynamicpb.NewMessage(outMsg)
	if err := protojson.Unmarshal([]byte(body), msg); err != nil {
		t.Fatalf("decode: %v", err)
	}
	re, _ := protojson.Marshal(msg)
	for _, want := range []string{`"a.b"`, `"a-b"`} {
		if !strings.Contains(string(re), want) {
			t.Errorf("re-encoded %s missing wire key %s", re, want)
		}
	}
}

// sanitizeMessageCollisionOpenAPI: two distinct components ("My-Model",
// "My_Model") both sanitize to "My_Model". They must remain two distinct
// messages, each $ref resolving to the right one. (#135)
const sanitizeMessageCollisionOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {"description": "ok",
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Out"}}}}}}}},
  "components": {"schemas": {
    "Out": {"type": "object", "properties": {
      "a": {"$ref": "#/components/schemas/My-Model"},
      "b": {"$ref": "#/components/schemas/My_Model"}
    }},
    "My-Model": {"type": "object", "properties": {"x": {"type": "string"}}},
    "My_Model": {"type": "object", "properties": {"y": {"type": "string"}}}
  }}
}`

// TestAddDisambiguatesSanitizedMessageNameCollisions: colliding component names
// stay two distinct messages, and each $ref resolves to the correct one. (#135)
func TestAddDisambiguatesSanitizedMessageNameCollisions(t *testing.T) {
	in := writeOpenAPI(t, sanitizeMessageCollisionOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	outMsg, err := b.Message("wavefront.gen.v0.Out")
	if err != nil {
		t.Fatalf("resolve Out: %v", err)
	}
	a := outMsg.Fields().ByName(protoName("a"))
	bb := outMsg.Fields().ByName(protoName("b"))
	if a == nil || a.Message() == nil || bb == nil || bb.Message() == nil {
		t.Fatal("both a and b should be message fields")
	}
	if a.Message().FullName() == bb.Message().FullName() {
		t.Fatalf("colliding components fused to one message %q", a.Message().FullName())
	}
	// My-Model carries x, My_Model carries y; each $ref must reach its own.
	if a.Message().Fields().ByName(protoName("x")) == nil {
		t.Errorf("field a ($ref My-Model) resolved to %q, which lacks field x", a.Message().FullName())
	}
	if bb.Message().Fields().ByName(protoName("y")) == nil {
		t.Errorf("field b ($ref My_Model) resolved to %q, which lacks field y", bb.Message().FullName())
	}
}

// bareObjectOpenAPI carries a bare {"type":"object"} — type present, no
// properties, no additionalProperties — as a singular property (ctx) and an
// array item (extras). It is semantically identical to additionalProperties:
// true ("an object with arbitrary fields") and is the exact shape FastAPI emits
// for ValidationError.ctx. v0.7.0 rejected it; it must lower to
// google.protobuf.Struct like any open object. (#134)
const bareObjectOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {"description": "ok",
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Out"}}}}}}}},
  "components": {"schemas": {
    "Out": {"type": "object", "properties": {
      "ctx": {"type": "object"},
      "extras": {"type": "array", "items": {"type": "object"}}
    }}
  }}
}`

// TestAddBareObjectLowersToStruct: a bare {"type":"object"} lowers to
// google.protobuf.Struct — singular as a property, repeated as an array item —
// exactly like additionalProperties:true. (#134)
func TestAddBareObjectLowersToStruct(t *testing.T) {
	in := writeOpenAPI(t, bareObjectOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	outMsg, err := b.Message("wavefront.gen.v0.Out")
	if err != nil {
		t.Fatalf("resolve Out: %v", err)
	}

	ctx := outMsg.Fields().ByName(protoName("ctx"))
	if ctx == nil || ctx.IsList() || ctx.IsMap() {
		t.Fatal(`Out.ctx (bare {"type":"object"}) should be a singular message field`)
	}
	if ctx.Message() == nil || string(ctx.Message().FullName()) != "google.protobuf.Struct" {
		t.Errorf("Out.ctx type = %v, want google.protobuf.Struct", fullName(ctx))
	}

	extras := outMsg.Fields().ByName(protoName("extras"))
	if extras == nil || !extras.IsList() {
		t.Fatal("Out.extras (array of bare objects) should be a repeated field")
	}
	if extras.Message() == nil || string(extras.Message().FullName()) != "google.protobuf.Struct" {
		t.Errorf("Out.extras element type = %v, want google.protobuf.Struct", fullName(extras))
	}

	// A Struct decodes an arbitrary object verbatim, like additionalProperties:true.
	const body = `{"ctx":{"limit":5,"why":"too big"},"extras":[{"k":"v"}]}`
	msg := dynamicpb.NewMessage(outMsg)
	if err := protojson.Unmarshal([]byte(body), msg); err != nil {
		t.Fatalf("decode bare-object body: %v", err)
	}
}

// kindOf reports a field's proto kind, nil-safe, for failure messages.
func kindOf(f protoreflect.FieldDescriptor) string {
	if f == nil {
		return "<nil>"
	}
	return f.Kind().String()
}

// nonObjectComponentsOpenAPI: the shapes that already lower inline (enum,
// typed-dict, union, open-object) but appear as named top-level components and
// are $ref'd by properties — exactly how FastAPI emits a `str, Enum` (Mode) or a
// dict alias. v0.7.0 hard-rejects these components at the collection gate
// ("must be an object with properties"); they must lower the same as inline. (#133)
const nonObjectComponentsOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {"description": "ok",
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Out"}}}}}}}},
  "components": {"schemas": {
    "Mode": {"type": "string", "enum": ["a", "b"]},
    "Count": {"type": "integer", "enum": [1, 2]},
    "Bag": {"type": "object", "additionalProperties": true},
    "Poly": {"anyOf": [{"type": "string"}, {"type": "integer"}]},
    "Labels": {"type": "object", "additionalProperties": {"type": "string"}},
    "Out": {"type": "object", "properties": {
      "mode": {"$ref": "#/components/schemas/Mode"},
      "modes": {"type": "array", "items": {"$ref": "#/components/schemas/Mode"}},
      "count": {"$ref": "#/components/schemas/Count"},
      "bag": {"$ref": "#/components/schemas/Bag"},
      "poly": {"$ref": "#/components/schemas/Poly"},
      "labels": {"$ref": "#/components/schemas/Labels"}
    }}
  }}
}`

// TestAddLowersNonObjectComponentsLikeInline: a component that is an enum,
// typed-dict, union, or open-object lowers at each $ref site exactly as the
// inline form would — scalar (enum → underlying scalar), map, Value, Struct —
// rather than a dangling message reference. The non-object components are
// absorbed, not built as messages. (#133)
func TestAddLowersNonObjectComponentsLikeInline(t *testing.T) {
	in := writeOpenAPI(t, nonObjectComponentsOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	outMsg, err := b.Message("wavefront.gen.v0.Out")
	if err != nil {
		t.Fatalf("resolve Out: %v", err)
	}

	// enum component → underlying scalar (NOT a proto enum; protojson rejects
	// unknown enum names, which would re-introduce version skew). singular + array.
	if f := outMsg.Fields().ByName(protoName("mode")); f == nil || f.Kind().String() != "string" {
		t.Errorf("mode (enum component) kind = %v, want string", kindOf(f))
	}
	if f := outMsg.Fields().ByName(protoName("modes")); f == nil || !f.IsList() || f.Kind().String() != "string" {
		t.Errorf("modes (array of enum component) should be repeated string, got %v", kindOf(f))
	}
	if f := outMsg.Fields().ByName(protoName("count")); f == nil || f.Kind().String() != "int32" {
		t.Errorf("count (integer-enum component) kind = %v, want int32", kindOf(f))
	}

	// open-object component → Struct; untagged-union component → Value.
	if f := outMsg.Fields().ByName(protoName("bag")); f == nil || f.Message() == nil || string(f.Message().FullName()) != "google.protobuf.Struct" {
		t.Errorf("bag (open-object component) = %v, want google.protobuf.Struct", fullName(f))
	}
	if f := outMsg.Fields().ByName(protoName("poly")); f == nil || f.Message() == nil || string(f.Message().FullName()) != "google.protobuf.Value" {
		t.Errorf("poly (union component) = %v, want google.protobuf.Value", fullName(f))
	}

	// typed-dict component → proto3 map.
	if f := outMsg.Fields().ByName(protoName("labels")); f == nil || !f.IsMap() {
		t.Error("labels (typed-dict component) should be a map field")
	}

	// The non-object components are absorbed, not built as standalone messages.
	for _, name := range []string{"Mode", "Count", "Bag", "Poly", "Labels"} {
		if _, err := b.Message("wavefront.gen.v0." + name); err == nil {
			t.Errorf("non-object component %s should not be built as a message", name)
		}
	}
}

// TestAddBindsWKTComponentsAsBodies covers #121's body-direct surface: an open
// object binds to Struct, while an unconstrained schema or untagged union binds
// to Value. The WKT descriptor is embedded even though no generated message has
// a field that references it.
func TestAddBindsWKTComponentsAsBodies(t *testing.T) {
	const bodyDirectOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {
    "/open": {"post": {"operationId": "open",
      "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}},
      "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}}}}},
    "/anything": {"post": {"operationId": "anything",
      "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Anything"}}}},
      "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Anything"}}}}}}},
    "/choice": {"post": {"operationId": "choice",
      "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Choice"}}}},
      "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Choice"}}}}}}}
  },
  "components": {"schemas": {
    "Open": {"type": "object", "additionalProperties": true},
    "Anything": {},
    "Choice": {"oneOf": [{"type": "string"}, {"type": "integer"}]}
  }}
}`
	in := writeOpenAPI(t, bodyDirectOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	for _, tc := range []struct {
		path string
		want string
	}{
		{path: "/open", want: "google.protobuf.Struct"},
		{path: "/anything", want: "google.protobuf.Value"},
		{path: "/choice", want: "google.protobuf.Value"},
	} {
		c, ok := b.Lookup(tc.path, "POST", "0")
		if !ok {
			t.Errorf("contract for %s not found", tc.path)
			continue
		}
		if got := c.RequestMessage(); got != tc.want {
			t.Errorf("%s request_message = %q, want %q", tc.path, got, tc.want)
		}
		if got := c.ResponseMessage(); got != tc.want {
			t.Errorf("%s response_message = %q, want %q", tc.path, got, tc.want)
		}
		if _, err := b.Message(tc.want); err != nil {
			t.Errorf("resolve %s: %v", tc.want, err)
		}
	}
}

// TestAddBindsExplicitlyEmptyOpenObjectsAsStructBodies keeps the #118
// zero-field-message boundary only for an explicitly-empty closed object. An
// otherwise empty object that explicitly enables additional properties is an
// open JSON object, so a body reference must bind to Struct. (#121)
func TestAddBindsExplicitlyEmptyOpenObjectsAsStructBodies(t *testing.T) {
	const template = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/open": {"post": {"operationId": "open",
    "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}},
    "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Open"}}}}}
  }}},
  "components": {"schemas": {
    "Open": {"type": "object", "properties": {}, "additionalProperties": OPEN}
  }}
}`
	for name, open := range map[string]string{
		"true":         "true",
		"empty schema": "{}",
	} {
		t.Run(name, func(t *testing.T) {
			in := writeOpenAPI(t, strings.Replace(template, "OPEN", open, 1))
			out := t.TempDir()
			if err := bundlegen.Add(in, out, false); err != nil {
				t.Fatalf("Add: %v", err)
			}
			b, err := bundle.Load(out)
			if err != nil {
				t.Fatalf("generated bundle did not load: %v", err)
			}
			c, ok := b.Lookup("/open", "POST", "0")
			if !ok {
				t.Fatal("contract for /open not found")
			}
			for side, got := range map[string]string{
				"request_message":  c.RequestMessage(),
				"response_message": c.ResponseMessage(),
			} {
				if got != "google.protobuf.Struct" {
					t.Errorf("%s = %q, want google.protobuf.Struct", side, got)
				}
			}
		})
	}
}

// TestAddLowersExplicitlyEmptyOpenObjectComponentsInNestedFields pins the
// nested lowering for a $ref'd object with an empty properties map that
// explicitly remains open. Both a field and an array item lower to Struct.
func TestAddLowersExplicitlyEmptyOpenObjectComponentsInNestedFields(t *testing.T) {
	const template = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Envelope"}}}}}}}},
  "components": {"schemas": {
    "Envelope": {"type": "object", "properties": {
      "single": {"$ref": "#/components/schemas/Open"},
      "many": {"type": "array", "items": {"$ref": "#/components/schemas/Open"}}
    }},
    "Open": {"type": "object", "properties": {}, "additionalProperties": OPEN}
  }}
}`
	for name, open := range map[string]string{
		"true":         "true",
		"empty schema": "{}",
	} {
		t.Run(name, func(t *testing.T) {
			out := t.TempDir()
			in := writeOpenAPI(t, strings.Replace(template, "OPEN", open, 1))
			if err := bundlegen.Add(in, out, false); err != nil {
				t.Fatalf("Add: %v", err)
			}
			b, err := bundle.Load(out)
			if err != nil {
				t.Fatalf("generated bundle did not load: %v", err)
			}
			envelope, err := b.Message("wavefront.gen.v0.Envelope")
			if err != nil {
				t.Fatalf("resolve Envelope: %v", err)
			}
			single := envelope.Fields().ByName(protoName("single"))
			if single == nil || single.Message() == nil || string(single.Message().FullName()) != "google.protobuf.Struct" {
				t.Errorf("single field = %v, want google.protobuf.Struct", fullName(single))
			}
			many := envelope.Fields().ByName(protoName("many"))
			if many == nil || !many.IsList() || many.Message() == nil || string(many.Message().FullName()) != "google.protobuf.Struct" {
				t.Errorf("many item = %v, want repeated google.protobuf.Struct", fullName(many))
			}
		})
	}
}

// TestAddRejectsExplicitlyEmptyOpenObjectComponentAsMapValue pins the current
// map boundary: a $ref'd open object is not a supported proto map value.
func TestAddRejectsExplicitlyEmptyOpenObjectComponentAsMapValue(t *testing.T) {
	const template = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Envelope"}}}}}}}},
  "components": {"schemas": {
    "Envelope": {"type": "object", "properties": {
      "values": {"type": "object", "additionalProperties": {"$ref": "#/components/schemas/Open"}}
    }},
    "Open": {"type": "object", "properties": {}, "additionalProperties": OPEN}
  }}
}`
	for name, open := range map[string]string{
		"true":         "true",
		"empty schema": "{}",
	} {
		t.Run(name, func(t *testing.T) {
			in := writeOpenAPI(t, strings.Replace(template, "OPEN", open, 1))
			err := bundlegen.Add(in, t.TempDir(), false)
			if err == nil {
				t.Fatal("expected a hard error, got nil")
			}
			if !strings.Contains(err.Error(), `map value type "object" is unsupported`) {
				t.Errorf("map value rejection = %q, want unsupported object value", err)
			}
		})
	}
}

// TestAddBindsWKTComponentsAsErrorBodies covers #121's error-body surface: an
// open object or untagged union referenced as a 4xx/5xx response binds to
// google.protobuf.Struct or google.protobuf.Value respectively, and
// google/protobuf/struct.proto is embedded even when the request and response
// messages are ordinary generated messages with no WKT fields.
func TestAddBindsWKTComponentsAsErrorBodies(t *testing.T) {
	const openAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"post": {"operationId": "x",
    "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Req"}}}},
    "responses": {
      "200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Resp"}}}},
      "422": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/ErrStruct"}}}},
      "500": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/ErrValue"}}}}
    }}}},
  "components": {"schemas": {
    "Req":       {"type": "object", "properties": {"id": {"type": "string"}}},
    "Resp":      {"type": "object", "properties": {"id": {"type": "string"}}},
    "ErrStruct": {"type": "object", "additionalProperties": true},
    "ErrValue":  {"oneOf": [{"type": "string"}, {"type": "integer"}]}
  }}
}`
	in := writeOpenAPI(t, openAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	c, ok := b.Lookup("/x", "POST", "0")
	if !ok {
		t.Fatal("contract for /x not found")
	}
	if got, ok := c.ErrorMessage(422); !ok || got != "google.protobuf.Struct" {
		t.Errorf("error_messages[422] = %q (ok=%v), want google.protobuf.Struct", got, ok)
	}
	if got, ok := c.ErrorMessage(500); !ok || got != "google.protobuf.Value" {
		t.Errorf("error_messages[500] = %q (ok=%v), want google.protobuf.Value", got, ok)
	}
	for _, wkt := range []string{"google.protobuf.Struct", "google.protobuf.Value"} {
		if _, err := b.Message(wkt); err != nil {
			t.Errorf("resolve %s: %v", wkt, err)
		}
	}
}

// TestAddRejectsNonMessageComponentAsBody keeps the body boundary narrow:
// scalar, typed-map, tagged-union, and nullable-anyOf components do not gain a
// direct binding merely because the Struct/Value cases above do.
func TestAddRejectsNonMessageComponentAsBody(t *testing.T) {
	const template = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"get": {"operationId": "x", "responses": {"200": {
    "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Body"}}}}}}}},
  "components": {"schemas": {"Body": SCHEMA}}
}`
	cases := map[string]string{
		"scalar":         `{"type":"string"}`,
		"typed map":      `{"type":"object","additionalProperties":{"type":"string"}}`,
		"tagged union":   `{"oneOf":[{"type":"string"},{"type":"integer"}],"discriminator":{"propertyName":"kind"}}`,
		"nullable anyOf": `{"anyOf":[{"type":"string"},{"type":"null"}]}`,
	}
	for name, schema := range cases {
		t.Run(name, func(t *testing.T) {
			in := writeOpenAPI(t, strings.Replace(template, "SCHEMA", schema, 1))
			err := bundlegen.Add(in, t.TempDir(), false)
			if err == nil {
				t.Fatal("expected a hard error, got nil")
			}
			const want = "must be an object with properties, an open object, an unconstrained {} schema, or an untagged union"
			if !strings.Contains(err.Error(), want) {
				t.Errorf("body-direct rejection = %q, want it to mention %q", err.Error(), want)
			}
		})
	}
}

// success2xxOpenAPI declares its success under 202 — the way FastAPI emits a
// route with status_code=202 (an async / saga-kickoff endpoint). v0.7.1 only
// looked at the literal "200" key, silently dropped the declared schema, and
// bound the synthetic Empty. The success must bind from the declared 2xx. (#143)
const success2xxOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"post": {"operationId": "x", "responses": {
    "202": {"description": "accepted",
      "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Accepted"}}}},
    "422": {"description": "invalid",
      "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Err"}}}}
  }}}},
  "components": {"schemas": {
    "Accepted": {"type": "object", "properties": {"id": {"type": "string"}}},
    "Err": {"type": "object", "properties": {"msg": {"type": "string"}}}
  }}
}`

// TestAddBindsSuccessFromDeclared2xx: a route whose only success is a non-200
// 2xx binds that response's declared schema, not the synthetic Empty; the
// non-2xx statuses still bind as error_messages. (#143)
func TestAddBindsSuccessFromDeclared2xx(t *testing.T) {
	in := writeOpenAPI(t, success2xxOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	c, ok := b.Contract("0")
	if !ok {
		t.Fatal(`Contract("0") not found`)
	}
	if !strings.HasSuffix(c.ResponseMessage(), ".Accepted") {
		t.Errorf("response_message = %q, want it to bind .Accepted (the declared 202 schema)", c.ResponseMessage())
	}
	if _, err := b.Message("wavefront.gen.v0.Accepted"); err != nil {
		t.Errorf("Accepted not collected into the descriptor set: %v", err)
	}
	if name, ok := c.ErrorMessage(422); !ok || !strings.HasSuffix(name, ".Err") {
		t.Errorf("error_messages[422] = %q (ok=%v), want .Err", name, ok)
	}
}

// TestAddBindsLowestDeclared2xx: when a hand-authored spec declares several 2xx
// for one operation (FastAPI never does), the numerically-lowest 2xx is the
// success — deterministically, so re-bundles are byte-identical. (#143)
func TestAddBindsLowestDeclared2xx(t *testing.T) {
	const multi2xxOpenAPI = `{
  "openapi": "3.1.0",
  "info": {"title": "t", "version": "0"},
  "paths": {"/x": {"post": {"operationId": "x", "responses": {
    "202": {"description": "accepted",
      "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Later"}}}},
    "201": {"description": "created",
      "content": {"application/json": {"schema": {"$ref": "#/components/schemas/Created"}}}}
  }}}},
  "components": {"schemas": {
    "Created": {"type": "object", "properties": {"id": {"type": "string"}}},
    "Later": {"type": "object", "properties": {"id": {"type": "string"}}}
  }}
}`
	in := writeOpenAPI(t, multi2xxOpenAPI)
	out := t.TempDir()
	if err := bundlegen.Add(in, out, false); err != nil {
		t.Fatalf("Add: %v", err)
	}
	b, err := bundle.Load(out)
	if err != nil {
		t.Fatalf("generated bundle did not load: %v", err)
	}
	c, ok := b.Contract("0")
	if !ok {
		t.Fatal(`Contract("0") not found`)
	}
	if !strings.HasSuffix(c.ResponseMessage(), ".Created") {
		t.Errorf("response_message = %q, want .Created (201 is the numerically-lowest declared 2xx)", c.ResponseMessage())
	}
}
