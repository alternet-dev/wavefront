package adapter

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/alternet-dev/wavefront/internal/wireerror"
)

// testFiles builds a self-contained registry for scalars, Timestamp, and Any
// with payload types defined by the same descriptor set.
func testFiles(t *testing.T) *protoregistry.Files {
	t.Helper()
	tsFDP := protodesc.ToFileDescriptorProto(timestamppb.File_google_protobuf_timestamp_proto)
	anyFDP := protodesc.ToFileDescriptorProto(anypb.File_google_protobuf_any_proto)

	str := func(name string, n int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(n),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			JsonName: proto.String(name),
		}
	}
	i32 := func(name string, n int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(n),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:     descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(),
			JsonName: proto.String(name),
		}
	}
	tsField := &descriptorpb.FieldDescriptorProto{
		Name: proto.String("at"), Number: proto.Int32(2),
		Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
		Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
		TypeName: proto.String(".google.protobuf.Timestamp"),
		JsonName: proto.String("at"),
	}
	anyField := &descriptorpb.FieldDescriptorProto{
		Name:     proto.String("payload"),
		Number:   proto.Int32(1),
		Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
		TypeName: proto.String(".google.protobuf.Any"),
	}
	totalsEntry := &descriptorpb.DescriptorProto{
		Name:    proto.String("TotalsEntry"),
		Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
		Field: []*descriptorpb.FieldDescriptorProto{
			i32("key", 1),
			{Name: proto.String("value"), Number: proto.Int32(2), Type: descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum()},
		},
	}

	acme := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("acme/v1/types.proto"),
		Package:    proto.String("acme.v1"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{tsFDP.GetName(), anyFDP.GetName()},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Ping"), Field: []*descriptorpb.FieldDescriptorProto{str("text", 1), i32("n", 2)}},
			{Name: proto.String("Pong"), Field: []*descriptorpb.FieldDescriptorProto{str("text", 1), tsField}},
			{Name: proto.String("Envelope"), Field: []*descriptorpb.FieldDescriptorProto{anyField}},
			{Name: proto.String("Scalars"), Field: []*descriptorpb.FieldDescriptorProto{
				i32("n", 1), tsField,
				{Name: proto.String("ratio"), Number: proto.Int32(3), Type: descriptorpb.FieldDescriptorProto_TYPE_FLOAT.Enum()},
				{Name: proto.String("data"), Number: proto.Int32(4), Type: descriptorpb.FieldDescriptorProto_TYPE_BYTES.Enum()},
				{Name: proto.String("state"), Number: proto.Int32(5), Type: descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(), TypeName: proto.String(".acme.v1.State")},
				{Name: proto.String("counts"), Number: proto.Int32(6), Type: descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()},
				{Name: proto.String("totals"), Number: proto.Int32(7), Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: proto.String(".acme.v1.Scalars.TotalsEntry"), Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()},
			}, NestedType: []*descriptorpb.DescriptorProto{totalsEntry}},
			// Empty mirrors the generator's synthetic zero-field message bound
			// to bodyless operations: no fields, used to detect the bodyless case.
			{Name: proto.String("Empty")},
		},
		EnumType: []*descriptorpb.EnumDescriptorProto{{Name: proto.String("State"), Value: []*descriptorpb.EnumValueDescriptorProto{
			{Name: proto.String("STATE_UNSPECIFIED"), Number: proto.Int32(0)},
			{Name: proto.String("STATE_READY"), Number: proto.Int32(1)},
		}}},
	}
	fds := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{tsFDP, anyFDP, acme}}
	files, err := protodesc.NewFiles(fds)
	if err != nil {
		t.Fatalf("build files: %v", err)
	}
	return files
}

type testResolver struct{ files *protoregistry.Files }

func (r testResolver) Message(name string) (protoreflect.MessageDescriptor, error) {
	d, err := r.files.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return nil, err
	}
	return d.(protoreflect.MessageDescriptor), nil
}

type tb struct {
	method, route, req, resp string
	errs                     map[int]string
}

func (b tb) Method() string          { return b.method }
func (b tb) Route() string           { return b.route }
func (b tb) RequestMessage() string  { return b.req }
func (b tb) ResponseMessage() string { return b.resp }
func (b tb) ErrorMessage(status int) (string, bool) {
	name, ok := b.errs[status]
	return name, ok
}

func msgOf(t *testing.T, files *protoregistry.Files, name string) protoreflect.MessageDescriptor {
	t.Helper()
	d, err := files.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		t.Fatalf("find %s: %v", name, err)
	}
	return d.(protoreflect.MessageDescriptor)
}

var _ Adapter = (*ProtoJSON)(nil)
var _ Adapter = (*JSONJSON)(nil)

func TestAdapterMediaTypesAreDistinct(t *testing.T) {
	resolver := testResolver{testFiles(t)}
	if got := NewProtoJSON(resolver).MediaType(); got != MediaTypeProtobuf {
		t.Errorf("ProtoJSON.MediaType() = %q, want %q", got, MediaTypeProtobuf)
	}
	if got := NewJSONJSON(resolver).MediaType(); got != MediaTypeJSON {
		t.Errorf("JSONJSON.MediaType() = %q, want %q", got, MediaTypeJSON)
	}
}

func TestAdaptersResolveAny(t *testing.T) {
	t.Run("bundle-local payload", func(t *testing.T) {
		testAnyPayload(t, `{"payload":{"@type":"https://example.test/types/acme.v1.Ping","text":"ping","n":7}}`, false)
	})
	t.Run("runtime-registered payload", func(t *testing.T) {
		testAnyPayload(t, `{"payload":{"@type":"type.googleapis.com/google.protobuf.Timestamp","value":"2026-10-13T00:00:00Z"}}`, true)
	})
}

// equalJSON compares JSON values and number tokens, ignoring member order.
func equalJSON(t *testing.T, body []byte, expected string) bool {
	t.Helper()
	want, err := readJSON([]byte(expected))
	if err != nil {
		t.Fatalf("invalid expected JSON: %v", err)
	}
	got, err := readJSON(body)
	if err != nil {
		t.Fatalf("invalid body %q: %v", body, err)
	}
	return reflect.DeepEqual(got, want)
}

func TestJSONPreservesProtobufScalarMapping(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	const message = "acme.v1.Scalars"
	b := tb{req: message, resp: message, errs: map[int]string{409: message}}
	const in = `{"n":"0","counts":["0","7"],"ratio":"1.25","state":1,"data":"-_8","at":"2026-10-13T01:00:00+01:00","totals":{"01":"9007199254740993","-01":0}}`
	const expected = `{"n":0,"at":"2026-10-13T00:00:00Z","counts":[0,7],"data":"+/8=","ratio":1.25,"state":"STATE_READY","totals":{"1":9007199254740993,"-1":0}}`
	assertBody := func(t *testing.T, body []byte) {
		t.Helper()
		if !equalJSON(t, body, expected) {
			t.Errorf("body = %s, want %s", body, expected)
		}
	}
	t.Run("request", func(t *testing.T) {
		call, werr := a.DecodeRequest(b, []byte(in))
		if werr != nil {
			t.Fatal(werr)
		}
		assertBody(t, call.Body)
	})
	t.Run("success", func(t *testing.T) {
		body, _, werr := a.EncodeResponse(b, []byte(in))
		if werr != nil {
			t.Fatal(werr)
		}
		assertBody(t, body)
	})
	t.Run("declared error", func(t *testing.T) {
		body, _, werr := a.EncodeError(b, 409, []byte(in))
		if werr != nil {
			t.Fatal(werr)
		}
		assertBody(t, body)
	})
}

func TestJSONInt64ExtensionWritesNumber(t *testing.T) {
	const message = "acme.ext.Extendable"
	file := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("acme/ext/types.proto"),
		Package: proto.String("acme.ext"),
		Syntax:  proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Extendable"),
			Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("text"), Number: proto.Int32(1), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			}},
			ExtensionRange: []*descriptorpb.DescriptorProto_ExtensionRange{{Start: proto.Int32(100), End: proto.Int32(101)}},
		}},
		Extension: []*descriptorpb.FieldDescriptorProto{{
			Name: proto.String("total"), Number: proto.Int32(100), Type: descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum(),
			Extendee: proto.String("." + message),
		}},
	}
	files, err := protodesc.NewFiles(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{file}})
	if err != nil {
		t.Fatal(err)
	}
	a := NewJSONJSON(testResolver{files})
	a.jsonUnmarshal.Resolver = dynamicpb.NewTypes(files)
	b := tb{req: message, resp: message, errs: map[int]string{409: message}}
	const quoted = `{"[acme.ext.total]":"9007199254740993"}`
	const want = `{"[acme.ext.total]":9007199254740993}`
	call, werr := a.DecodeRequest(b, []byte(quoted))
	if werr != nil || !equalJSON(t, call.Body, want) {
		t.Errorf("upstream body = %s, error = %v, want %s", call.Body, werr, want)
	}
	body, _, werr := a.EncodeResponse(b, []byte(quoted))
	if werr != nil || !equalJSON(t, body, want) {
		t.Errorf("response body = %s, error = %v, want %s", body, werr, want)
	}
	body, _, werr = a.EncodeError(b, 409, []byte(quoted))
	if werr != nil || !equalJSON(t, body, want) {
		t.Errorf("error body = %s, error = %v, want %s", body, werr, want)
	}
}

func TestJSONAnyWritesUint64AsNumber(t *testing.T) {
	files := testFiles(t)
	resolver := testResolver{files}
	const message = "acme.v1.Envelope"
	b := tb{req: message, resp: message}
	const quoted = `{"payload":{"@type":"type.googleapis.com/google.protobuf.UInt64Value","value":"18446744073709551615"}}`
	const number = `{"payload":{"@type":"type.googleapis.com/google.protobuf.UInt64Value","value":18446744073709551615}}`
	payload, err := anypb.New(wrapperspb.UInt64(18446744073709551615))
	if err != nil {
		t.Fatal(err)
	}
	msg := dynamicpb.NewMessage(msgOf(t, files, message))
	msg.Set(msg.Descriptor().Fields().ByName("payload"), protoreflect.ValueOfMessage(payload.ProtoReflect()))
	binary, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	a := NewJSONJSON(resolver)
	t.Run("JSON request", func(t *testing.T) {
		call, werr := a.DecodeRequest(b, []byte(quoted))
		if werr != nil || !equalJSON(t, call.Body, number) {
			t.Fatalf("body = %s, error = %v, want %s", call.Body, werr, number)
		}
	})
	t.Run("protobuf request", func(t *testing.T) {
		call, werr := NewProtoJSON(resolver).DecodeRequest(b, binary)
		if werr != nil || !equalJSON(t, call.Body, number) {
			t.Fatalf("body = %s, error = %v, want %s", call.Body, werr, number)
		}
	})
	t.Run("response", func(t *testing.T) {
		body, _, werr := a.EncodeResponse(b, []byte(quoted))
		if werr != nil || !equalJSON(t, body, number) {
			t.Fatalf("body = %s, error = %v, want %s", body, werr, number)
		}
	})
}

func testAnyPayload(t *testing.T, payload string, protobufAllowed bool) {
	t.Helper()
	files := testFiles(t)
	resolver := testResolver{files}
	const envelope = "acme.v1.Envelope"
	b := tb{method: "POST", route: "/x", req: envelope, resp: envelope, errs: map[int]string{409: envelope}}
	input := []byte(payload)
	md := msgOf(t, files, envelope)
	jsonOptions := protojson.UnmarshalOptions{Resolver: dynamicpb.NewTypes(files)}
	want := dynamicpb.NewMessage(md)
	if err := jsonOptions.Unmarshal(input, want); err != nil {
		t.Fatal(err)
	}
	binary, err := proto.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mediaType string
		adapter   Adapter
		request   []byte
		unmarshal func([]byte, proto.Message) error
	}{
		{MediaTypeJSON, NewJSONJSON(resolver), input, jsonOptions.Unmarshal},
		{MediaTypeProtobuf, NewProtoJSON(resolver), binary, proto.Unmarshal},
	} {
		t.Run(tc.mediaType, func(t *testing.T) {
			wantFailure := tc.mediaType == MediaTypeProtobuf && !protobufAllowed
			checkPayload := func(t *testing.T, body []byte, unmarshal func([]byte, proto.Message) error) {
				t.Helper()
				msg := dynamicpb.NewMessage(md)
				if err := unmarshal(body, msg); err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(msg, want) {
					t.Errorf("envelope = %v, want %v", msg, want)
				}
			}
			t.Run("request", func(t *testing.T) {
				call, werr := tc.adapter.DecodeRequest(b, tc.request)
				if wantFailure {
					if werr == nil || werr.Code() != "decode_failed" {
						t.Fatalf("DecodeRequest error = %v, want decode_failed", werr)
					}
					return
				}
				if werr != nil {
					t.Fatal(werr)
				}
				checkPayload(t, call.Body, jsonOptions.Unmarshal)
			})
			t.Run("response", func(t *testing.T) {
				out, ct, werr := tc.adapter.EncodeResponse(b, input)
				if wantFailure {
					if werr == nil || werr.Code() != "upstream_error" {
						t.Fatalf("EncodeResponse error = %v, want upstream_error", werr)
					}
					return
				}
				if werr != nil || ct != tc.mediaType {
					t.Fatalf("EncodeResponse content type = %q, error = %v", ct, werr)
				}
				checkPayload(t, out, tc.unmarshal)
			})
			t.Run("declared error", func(t *testing.T) {
				out, ct, werr := tc.adapter.EncodeError(b, 409, input)
				if wantFailure {
					if werr == nil || werr.Code() != "upstream_error" {
						t.Fatalf("EncodeError error = %v, want upstream_error", werr)
					}
					return
				}
				if werr != nil || ct != tc.mediaType {
					t.Fatalf("EncodeError content type = %q, error = %v", ct, werr)
				}
				checkPayload(t, out, tc.unmarshal)
			})
		})
	}
}

func TestDecodeRequestProtoToJSON(t *testing.T) {
	files := testFiles(t)
	a := NewProtoJSON(testResolver{files})

	ping := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Ping"))
	ping.Set(ping.Descriptor().Fields().ByName("text"), protoreflect.ValueOfString("hi"))
	ping.Set(ping.Descriptor().Fields().ByName("n"), protoreflect.ValueOfInt32(7))
	in, err := proto.Marshal(ping)
	if err != nil {
		t.Fatalf("marshal ping: %v", err)
	}

	call, werr := a.DecodeRequest(tb{method: "POST", route: "/v3/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}, in)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if call.Method != "POST" || call.Path != "/v3/x" {
		t.Errorf("method/path = %q %q", call.Method, call.Path)
	}
	if call.ContentType != "application/json" {
		t.Errorf("ContentType = %q", call.ContentType)
	}
	back := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Ping"))
	if err := protojson.Unmarshal(call.Body, back); err != nil {
		t.Fatalf("body not valid json for Ping: %v (body=%s)", err, call.Body)
	}
	if got := back.Get(back.Descriptor().Fields().ByName("text")).String(); got != "hi" {
		t.Errorf("decoded text = %q", got)
	}
	if got := back.Get(back.Descriptor().Fields().ByName("n")).Int(); got != 7 {
		t.Errorf("decoded n = %d", got)
	}
}

func TestDecodeRequestInvalidProtobuf(t *testing.T) {
	a := NewProtoJSON(testResolver{testFiles(t)})
	_, werr := a.DecodeRequest(tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}, []byte("\xde\xad\xbe\xef not proto"))
	if werr == nil || werr.Code() != "decode_failed" {
		t.Fatalf("want decode_failed, got %v", werr)
	}
}

func TestDecodeRequestJSONToCanonicalJSON(t *testing.T) {
	files := testFiles(t)
	a := NewJSONJSON(testResolver{files})

	call, werr := a.DecodeRequest(
		tb{method: "POST", route: "/v3/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"},
		[]byte(`{ "n": 7, "text": "hi" }`),
	)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if call.Method != "POST" || call.Path != "/v3/x" {
		t.Errorf("method/path = %q %q", call.Method, call.Path)
	}
	if call.ContentType != MediaTypeJSON {
		t.Errorf("ContentType = %q, want %q", call.ContentType, MediaTypeJSON)
	}
	msg := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Ping"))
	if err := protojson.Unmarshal(call.Body, msg); err != nil {
		t.Fatalf("upstream body is not descriptor-valid JSON: %v (body=%s)", err, call.Body)
	}
	if got := msg.Get(msg.Descriptor().Fields().ByName("text")).String(); got != "hi" {
		t.Errorf("decoded text = %q", got)
	}
	if got := msg.Get(msg.Descriptor().Fields().ByName("n")).Int(); got != 7 {
		t.Errorf("decoded n = %d", got)
	}
}

func TestDecodeRequestJSONRejectsMalformedAndUnknownFields(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	binding := tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}
	for _, in := range [][]byte{
		[]byte(`{"text":`),
		[]byte(`{"text":"hi","unknown":true}`),
	} {
		if _, werr := a.DecodeRequest(binding, in); werr == nil || werr.Code() != "decode_failed" {
			t.Errorf("DecodeRequest(%q) error = %v, want decode_failed", in, werr)
		}
	}
}

// TestDecodeRequestEmptyMessageSendsNoBody: a zero-field request_message is
// the generator's synthetic Empty bound to a bodyless operation. The upstream
// call must carry no body and no Content-Type — the inbound bytes are not
// decoded, so the upstream GET/path-only POST is clean (never `{}`).
func TestDecodeRequestEmptyMessageSendsNoBody(t *testing.T) {
	a := NewProtoJSON(testResolver{testFiles(t)})

	call, werr := a.DecodeRequest(tb{method: "GET", route: "/v3/items/{id}", req: "acme.v1.Empty", resp: "acme.v1.Pong"}, nil)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if call.Method != "GET" || call.Path != "/v3/items/{id}" {
		t.Errorf("method/path = %q %q", call.Method, call.Path)
	}
	if len(call.Body) != 0 {
		t.Errorf("Body = %q, want empty (bodyless upstream call must not send {})", call.Body)
	}
	if call.ContentType != "" {
		t.Errorf("ContentType = %q, want empty (no body declares no envelope)", call.ContentType)
	}
}

// TestEncodeResponseEmptyMessageReturnsNoBody: a zero-field response_message is
// the synthetic Empty (e.g. an operation whose only declared response is 204).
// EncodeResponse must not attempt to unmarshal the absent upstream body; it
// returns no body.
func TestEncodeResponseEmptyMessageReturnsNoBody(t *testing.T) {
	a := NewProtoJSON(testResolver{testFiles(t)})

	out, ct, werr := a.EncodeResponse(tb{method: "DELETE", route: "/v3/items/{id}", req: "acme.v1.Empty", resp: "acme.v1.Empty"}, nil)
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if len(out) != 0 {
		t.Errorf("out = %q, want empty", out)
	}
	if ct != "application/protobuf" {
		t.Errorf("contentType = %q, want application/protobuf", ct)
	}
}

func TestEncodeJSONEmptyMessageValidatesUpstreamBody(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	b := tb{resp: "acme.v1.Empty", errs: map[int]string{409: "acme.v1.Empty"}}
	for _, tc := range []struct {
		name string
		body string
		ok   bool
	}{
		{name: "absent", ok: true},
		{name: "empty object", body: `{}`, ok: true},
		{name: "malformed", body: `{`},
		{name: "unknown field", body: `{"extra":1}`},
		{name: "non-object", body: `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(path string, out []byte, ct string, werr *wireerror.Error) {
				if !tc.ok {
					if werr == nil || werr.Code() != "upstream_error" {
						t.Errorf("%s: error = %v, want upstream_error", path, werr)
					}
					return
				}
				if werr != nil || len(out) != 0 || ct != MediaTypeJSON {
					t.Errorf("%s: body = %q, content type = %q, error = %v, want empty JSON response", path, out, ct, werr)
				}
			}
			out, ct, werr := a.EncodeResponse(b, []byte(tc.body))
			check("success", out, ct, werr)
			out, ct, werr = a.EncodeError(b, 409, []byte(tc.body))
			check("declared error", out, ct, werr)
		})
	}
}

func TestEncodeResponseJSONToProtoWithWKT(t *testing.T) {
	files := testFiles(t)
	a := NewProtoJSON(testResolver{files})

	upstream := []byte(`{"text":"ok","at":"2026-05-17T00:00:00Z"}`)
	out, ct, werr := a.EncodeResponse(tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}, upstream)
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if ct != "application/protobuf" {
		t.Errorf("contentType = %q", ct)
	}
	pong := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Pong"))
	if err := proto.Unmarshal(out, pong); err != nil {
		t.Fatalf("out not valid protobuf for Pong: %v", err)
	}
	checkPongWithTimestamp(t, pong)
}

func TestEncodeResponseInvalidJSON(t *testing.T) {
	a := NewProtoJSON(testResolver{testFiles(t)})
	_, _, werr := a.EncodeResponse(tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}, []byte("definitely not json"))
	if werr == nil || werr.Code() != "upstream_error" {
		t.Fatalf("want upstream_error, got %v", werr)
	}
}

func TestEncodeResponseJSONToJSONWithWKT(t *testing.T) {
	files := testFiles(t)
	a := NewJSONJSON(testResolver{files})

	out, ct, werr := a.EncodeResponse(
		tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"},
		[]byte(`{"text":"ok","at":"2026-05-17T00:00:00Z"}`),
	)
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	if ct != MediaTypeJSON {
		t.Errorf("contentType = %q, want %q", ct, MediaTypeJSON)
	}
	pong := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Pong"))
	if err := protojson.Unmarshal(out, pong); err != nil {
		t.Fatalf("out not valid JSON for Pong: %v (out=%s)", err, out)
	}
	checkPongWithTimestamp(t, pong)
}

func checkPongWithTimestamp(t *testing.T, pong *dynamicpb.Message) {
	t.Helper()
	fields := pong.Descriptor().Fields()
	if got := pong.Get(fields.ByName("text")).String(); got != "ok" {
		t.Errorf("decoded text = %q", got)
	}
	at := fields.ByName("at")
	if !pong.Has(at) {
		t.Fatal("decoded Pong is missing its timestamp")
	}
	ts := pong.Get(at).Message()
	seconds := ts.Get(ts.Descriptor().Fields().ByName("seconds")).Int()
	nanos := ts.Get(ts.Descriptor().Fields().ByName("nanos")).Int()
	got := time.Unix(seconds, nanos)
	want := time.Date(2026, time.May, 17, 0, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("decoded timestamp = %s, want %s", got.UTC(), want)
	}
}

func TestEncodeErrorJSONTypesDeclaredStatus(t *testing.T) {
	files := testFiles(t)
	a := NewJSONJSON(testResolver{files})
	b := tb{method: "POST", route: "/v3/echo", req: "acme.v1.Ping", resp: "acme.v1.Pong",
		errs: map[int]string{409: "acme.v1.Ping"}}

	out, ct, werr := a.EncodeError(b, 409, []byte(`{"n":42,"text":"conflict"}`))
	if werr != nil {
		t.Fatalf("EncodeError: %v", werr)
	}
	if ct != MediaTypeJSON {
		t.Errorf("content-type = %q, want %q", ct, MediaTypeJSON)
	}
	msg := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Ping"))
	if err := protojson.Unmarshal(out, msg); err != nil {
		t.Fatalf("output is not JSON acme.v1.Ping: %v", err)
	}
	if got := msg.Get(msg.Descriptor().Fields().ByName("n")).Int(); got != 42 {
		t.Errorf("decoded n = %d, want 42", got)
	}
}

func TestUnresolvableBindingIsTypedError(t *testing.T) {
	resolver := testResolver{testFiles(t)}
	binding := tb{method: "POST", route: "/x", req: "acme.v1.Ghost", resp: "acme.v1.Pong"}
	for _, tc := range []struct {
		name string
		a    Adapter
		body []byte
	}{
		{"protobuf", NewProtoJSON(resolver), nil},
		{"json", NewJSONJSON(resolver), []byte(`{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, werr := tc.a.DecodeRequest(binding, tc.body); werr == nil || werr.Code() != "decode_failed" {
				t.Fatalf("want decode_failed for unknown request message, got %v", werr)
			}
		})
	}
}

func TestEncodeErrorTypesDeclaredStatus(t *testing.T) {
	files := testFiles(t)
	a := NewProtoJSON(testResolver{files})
	// Use acme.v1.Ping (int32 n=2) as the declared error message type.
	b := tb{method: "POST", route: "/v3/echo", req: "acme.v1.Ping", resp: "acme.v1.Pong",
		errs: map[int]string{409: "acme.v1.Ping"}}

	out, ct, werr := a.EncodeError(b, 409, []byte(`{"n":42,"text":"conflict"}`))
	if werr != nil {
		t.Fatalf("EncodeError: %v", werr)
	}
	if ct != "application/protobuf" {
		t.Errorf("content-type = %q, want application/protobuf", ct)
	}
	msg := dynamicpb.NewMessage(msgOf(t, files, "acme.v1.Ping"))
	if err := proto.Unmarshal(out, msg); err != nil {
		t.Fatalf("output is not acme.v1.Ping: %v", err)
	}
	if got := msg.Get(msgOf(t, files, "acme.v1.Ping").Fields().ByName("n")).Int(); got != 42 {
		t.Errorf("decoded n = %d, want 42", got)
	}
}

func TestEncodeErrorUnboundStatusIsUpstreamError(t *testing.T) {
	files := testFiles(t)
	a := NewProtoJSON(testResolver{files})
	b := tb{method: "POST", route: "/v3/echo", resp: "acme.v1.Pong", errs: nil}
	if _, _, werr := a.EncodeError(b, 409, []byte(`{}`)); werr == nil {
		t.Fatal("EncodeError on an unbound status returned nil error; want upstream_error")
	}
}

// TestEncodeErrorJSONUnboundStatusIsUpstreamError pins the JSONJSON side of the
// unbound-status rule: a status with no declared error message is a bundle-
// level programmer error on either adapter and must surface as upstream_error.
func TestEncodeErrorJSONUnboundStatusIsUpstreamError(t *testing.T) {
	files := testFiles(t)
	a := NewJSONJSON(testResolver{files})
	b := tb{method: "POST", route: "/v3/echo", resp: "acme.v1.Pong", errs: nil}
	_, _, werr := a.EncodeError(b, 409, []byte(`{}`))
	if werr == nil {
		t.Fatal("EncodeError on an unbound status returned nil error; want upstream_error")
	}
	if werr.Code() != "upstream_error" {
		t.Errorf("code = %q, want upstream_error", werr.Code())
	}
}

// TestDecodeRequestEmptyMessageSendsNoBodyJSON: a zero-field request_message
// through the JSON adapter must also send no body and no Content-Type — the
// bodyless path is codec-independent and must hold for JSONJSON as it does for
// ProtoJSON.
func TestDecodeRequestEmptyMessageSendsNoBodyJSON(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})

	call, werr := a.DecodeRequest(tb{method: "GET", route: "/v3/items/{id}", req: "acme.v1.Empty", resp: "acme.v1.Pong"}, nil)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if call.Method != "GET" || call.Path != "/v3/items/{id}" {
		t.Errorf("method/path = %q %q", call.Method, call.Path)
	}
	if len(call.Body) != 0 {
		t.Errorf("Body = %q, want empty (bodyless upstream call must not send {})", call.Body)
	}
	if call.ContentType != "" {
		t.Errorf("ContentType = %q, want empty (no body declares no envelope)", call.ContentType)
	}
}

// TestEncodeResponseInvalidJSONForJSONJSON: invalid upstream JSON through the
// JSON adapter must surface as upstream_error, not a panic or nil error — the
// same invariant that ProtoJSON holds for descriptor-invalid upstream bodies.
func TestEncodeResponseInvalidJSONForJSONJSON(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	_, _, werr := a.EncodeResponse(tb{method: "POST", route: "/x", req: "acme.v1.Ping", resp: "acme.v1.Pong"}, []byte("definitely not json"))
	if werr == nil || werr.Code() != "upstream_error" {
		t.Fatalf("want upstream_error, got %v", werr)
	}
}

// TestJSONJSONBodylessRejectsMalformedBody: bytes supplied against a
// zero-field request_message must be descriptor-validated. Malformed JSON
// surfaces as decode_failed instead of being silently discarded; the JSON
// adapter advertises descriptor validation on every body.
func TestJSONJSONBodylessRejectsMalformedBody(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	_, werr := a.DecodeRequest(
		tb{method: "POST", route: "/v3/items", req: "acme.v1.Empty", resp: "acme.v1.Pong"},
		[]byte("not json"),
	)
	if werr == nil {
		t.Fatal("DecodeRequest accepted malformed JSON against Empty; want decode_failed")
	}
	if werr.Code() != "decode_failed" {
		t.Errorf("code = %q, want decode_failed", werr.Code())
	}
}

// TestJSONJSONBodylessRejectsUnknownFields: a body with fields the
// zero-field request_message does not declare must fail validation. The
// adapter contract is that unknown fields are a client contract breach, not
// a silently accepted payload — the bodyless path is no exception.
func TestJSONJSONBodylessRejectsUnknownFields(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	_, werr := a.DecodeRequest(
		tb{method: "POST", route: "/v3/items", req: "acme.v1.Empty", resp: "acme.v1.Pong"},
		[]byte(`{"unexpected":1}`),
	)
	if werr == nil {
		t.Fatal("DecodeRequest accepted unknown fields against Empty; want decode_failed")
	}
	if werr.Code() != "decode_failed" {
		t.Errorf("code = %q, want decode_failed", werr.Code())
	}
}

// TestJSONJSONBodylessAcceptsEmptyObject: a syntactically valid body carrying
// no declared fields is still a bodyless binding. The descriptor validates
// (no unknown fields), and the upstream call stays bodyless rather than
// forwarding `{}` to the backend.
func TestJSONJSONBodylessAcceptsEmptyObject(t *testing.T) {
	a := NewJSONJSON(testResolver{testFiles(t)})
	call, werr := a.DecodeRequest(
		tb{method: "POST", route: "/v3/items", req: "acme.v1.Empty", resp: "acme.v1.Pong"},
		[]byte(`{}`),
	)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	if len(call.Body) != 0 {
		t.Errorf("Body = %q, want empty", call.Body)
	}
	if call.ContentType != "" {
		t.Errorf("ContentType = %q, want empty", call.ContentType)
	}
}

// discFiles builds a self-contained registry with a nested discriminator
// wrapper: Env{PetVariant pet = 1} and Env.PetVariant{oneof variant {Cat cat; Dog dog}},
// where Cat has fields petType + meow and Dog has only woof. The omitted
// discriminator field on Dog covers valid member schemas that rely on the
// wrapper transform to restore the property on the flattened wire (#132).
func discFiles(t *testing.T) *protoregistry.Files {
	t.Helper()
	str := func(name string, n int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(n),
			Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:     descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
			JsonName: proto.String(name),
		}
	}
	member := func(name string, n int32, typeName string) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{
			Name: proto.String(name), Number: proto.Int32(n),
			Label:      descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
			Type:       descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
			TypeName:   proto.String(typeName),
			JsonName:   proto.String(name),
			OneofIndex: proto.Int32(0),
		}
	}
	cat := &descriptorpb.DescriptorProto{Name: proto.String("Cat"), Field: []*descriptorpb.FieldDescriptorProto{
		str("petType", 1), str("meow", 2),
		{Name: proto.String("enabled"), Number: proto.Int32(3), Type: descriptorpb.FieldDescriptorProto_TYPE_BOOL.Enum()},
		{Name: proto.String("toys"), Number: proto.Int32(4), Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()},
		{Name: proto.String("age"), Number: proto.Int32(5), Type: descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum()},
		{Name: proto.String("details"), Number: proto.Int32(6), Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: proto.String(".google.protobuf.ListValue")},
	}}
	dog := &descriptorpb.DescriptorProto{Name: proto.String("Dog"), Field: []*descriptorpb.FieldDescriptorProto{str("woof", 1)}}
	petVariant := &descriptorpb.DescriptorProto{
		Name:      proto.String("PetVariant"),
		OneofDecl: []*descriptorpb.OneofDescriptorProto{{Name: proto.String("variant")}},
		Field: []*descriptorpb.FieldDescriptorProto{
			member("cat", 1, ".acme.v1.Cat"),
			member("dog", 2, ".acme.v1.Dog"),
		},
	}
	env := &descriptorpb.DescriptorProto{
		Name: proto.String("Env"),
		Field: []*descriptorpb.FieldDescriptorProto{
			{
				Name:     proto.String("pet"),
				Number:   proto.Int32(1),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: proto.String(".acme.v1.Env.PetVariant"),
				JsonName: proto.String("pet"),
			},
			{
				Name:     proto.String("pets"),
				Number:   proto.Int32(2),
				Label:    descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				Type:     descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(),
				TypeName: proto.String(".acme.v1.Env.PetVariant"),
				JsonName: proto.String("pets"),
			},
			{Name: proto.String("payload"), Number: proto.Int32(3), Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: proto.String(".google.protobuf.Any")},
		},
		NestedType: []*descriptorpb.DescriptorProto{petVariant},
	}
	anyFile := protodesc.ToFileDescriptorProto(anypb.File_google_protobuf_any_proto)
	structFile := protodesc.ToFileDescriptorProto(structpb.File_google_protobuf_struct_proto)
	acme := &descriptorpb.FileDescriptorProto{
		Name:        proto.String("acme/v1/pet.proto"),
		Package:     proto.String("acme.v1"),
		Syntax:      proto.String("proto3"),
		Dependency:  []string{anyFile.GetName(), structFile.GetName()},
		MessageType: []*descriptorpb.DescriptorProto{cat, dog, env},
	}
	fds := &descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{anyFile, structFile, acme}}
	files, err := protodesc.NewFiles(fds)
	if err != nil {
		t.Fatalf("build files: %v", err)
	}
	return files
}

type discResolver struct {
	files  *protoregistry.Files
	oneofs map[string]struct {
		prop    string
		mapping map[string]string
	}
}

func (r discResolver) Message(name string) (protoreflect.MessageDescriptor, error) {
	d, err := r.files.FindDescriptorByName(protoreflect.FullName(name))
	if err != nil {
		return nil, err
	}
	return d.(protoreflect.MessageDescriptor), nil
}

func (r discResolver) Discriminator(name string) (string, map[string]string, bool) {
	e, ok := r.oneofs[name]
	if !ok {
		return "", nil, false
	}
	return e.prop, e.mapping, true
}

func newDiscResolver(t *testing.T) discResolver {
	return discResolver{
		files: discFiles(t),
		oneofs: map[string]struct {
			prop    string
			mapping map[string]string
		}{
			"acme.v1.Env.PetVariant": {prop: "petType", mapping: map[string]string{"cat": "cat", "dog": "dog"}},
		},
	}
}

func TestListValueResponseRejectsDuplicateObjectMembers(t *testing.T) {
	var files protoregistry.Files
	if err := files.RegisterFile(structpb.File_google_protobuf_struct_proto); err != nil {
		t.Fatal(err)
	}
	resolver := discResolver{files: &files}
	const message = "google.protobuf.ListValue"
	b := tb{resp: message, errs: map[int]string{409: message}}
	const in = `[{"n":1,"n":2}]`
	for _, a := range []Adapter{NewJSONJSON(resolver), NewProtoJSON(resolver)} {
		if _, _, werr := a.EncodeResponse(b, []byte(in)); werr == nil || werr.Code() != "upstream_error" {
			t.Errorf("%T EncodeResponse error = %v, want upstream_error", a, werr)
		}
		if _, _, werr := a.EncodeError(b, 409, []byte(in)); werr == nil || werr.Code() != "upstream_error" {
			t.Errorf("%T EncodeError error = %v, want upstream_error", a, werr)
		}
	}
	const valid = `[{"n":9007199254740993}]`
	if out, _, werr := NewJSONJSON(resolver).EncodeResponse(b, []byte(valid)); werr != nil || !equalJSON(t, out, valid) {
		t.Errorf("ListValue response = %s, error = %v, want %s", out, werr, valid)
	}
}

func TestNestedListValueResponseRejectsDuplicateObjectMembers(t *testing.T) {
	resolver := newDiscResolver(t)
	const message = "acme.v1.Env"
	b := tb{resp: message, errs: map[int]string{409: message}}
	const invalid = `{"pet":{"petType":"cat","details":[{"n":1,"\u006e":2}]}}`
	for _, a := range []Adapter{NewJSONJSON(resolver), NewProtoJSON(resolver)} {
		if _, _, werr := a.EncodeResponse(b, []byte(invalid)); werr == nil || werr.Code() != "upstream_error" {
			t.Errorf("%T EncodeResponse error = %v, want upstream_error", a, werr)
		}
		if _, _, werr := a.EncodeError(b, 409, []byte(invalid)); werr == nil || werr.Code() != "upstream_error" {
			t.Errorf("%T EncodeError error = %v, want upstream_error", a, werr)
		}
	}
	const valid = `{"pet":{"petType":"cat","details":[{"n":9007199254740993},{"n":2}]}}`
	const want = `{"pet":{"cat":{"details":[{"n":9007199254740993},{"n":2}],"petType":"cat"}}}`
	if out, _, werr := NewJSONJSON(resolver).EncodeResponse(b, []byte(valid)); werr != nil || !equalJSON(t, out, want) {
		t.Errorf("response = %s, error = %v, want %s", out, werr, want)
	}
}

func TestJSONAnyPreservesMappedUnionShape(t *testing.T) {
	a := NewJSONJSON(newDiscResolver(t))
	const message = "acme.v1.Env"
	b := tb{req: message, resp: message, errs: map[int]string{409: message}}
	const payload = `"payload":{"@type":"type.googleapis.com/acme.v1.Env.PetVariant","cat":{"age":0,"meow":""}}`
	const wrapped = `{` + payload + `,"pet":{"dog":{"woof":"bark"}}}`
	const backend = `{` + payload + `,"pet":{"petType":"dog","woof":"bark"}}`
	t.Run("request", func(t *testing.T) {
		call, werr := a.DecodeRequest(b, []byte(wrapped))
		if werr != nil || !equalJSON(t, call.Body, backend) {
			t.Fatalf("upstream body = %s, error = %v, want %s", call.Body, werr, backend)
		}
	})
	t.Run("success", func(t *testing.T) {
		body, _, werr := a.EncodeResponse(b, []byte(backend))
		if werr != nil || !equalJSON(t, body, wrapped) {
			t.Fatalf("response body = %s, error = %v, want %s", body, werr, wrapped)
		}
	})
	t.Run("declared error", func(t *testing.T) {
		body, _, werr := a.EncodeError(b, 409, []byte(backend))
		if werr != nil || !equalJSON(t, body, wrapped) {
			t.Fatalf("error body = %s, error = %v, want %s", body, werr, wrapped)
		}
	})
}

func TestJSONDiscriminatorKeepsExplicitFields(t *testing.T) {
	a := NewJSONJSON(newDiscResolver(t))
	const message = "acme.v1.Env"
	b := tb{req: message, resp: message, errs: map[int]string{409: message}}
	const wrapped = `{"pet":{"cat":{"age":0,"enabled":false,"meow":"","petType":"cat","toys":[]}},"pets":[{"dog":{"woof":null}}]}`
	const flat = `{"pet":{"age":0,"enabled":false,"meow":"","petType":"cat","toys":[]},"pets":[{"petType":"dog","woof":null}]}`
	t.Run("request", func(t *testing.T) {
		call, werr := a.DecodeRequest(b, []byte(wrapped))
		if werr != nil || !equalJSON(t, call.Body, flat) {
			t.Fatalf("upstream body = %s, error = %v, want %s", call.Body, werr, flat)
		}
	})
	t.Run("success", func(t *testing.T) {
		body, _, werr := a.EncodeResponse(b, []byte(flat))
		if werr != nil || !equalJSON(t, body, wrapped) {
			t.Fatalf("response body = %s, error = %v, want %s", body, werr, wrapped)
		}
	})
	t.Run("declared error", func(t *testing.T) {
		body, _, werr := a.EncodeError(b, 409, []byte(flat))
		if werr != nil || !equalJSON(t, body, wrapped) {
			t.Fatalf("error body = %s, error = %v, want %s", body, werr, wrapped)
		}
	})
}

func TestJSONDiscriminatorAtBackendBoundary(t *testing.T) {
	a := NewJSONJSON(newDiscResolver(t))
	const message = "acme.v1.Env.PetVariant"
	b := tb{req: message, resp: message, errs: map[int]string{409: message}}
	flat := map[string]any{"petType": "dog", "woof": "bark"}
	wrapped := map[string]any{"dog": map[string]any{"woof": "bark"}}
	assertJSON := func(t *testing.T, body []byte, want map[string]any) {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("body = %s, want %v (JSON error %v)", body, want, err)
		}
	}

	t.Run("request", func(t *testing.T) {
		call, werr := a.DecodeRequest(b, []byte(`{"dog":{"woof":"bark"}}`))
		if werr != nil {
			t.Fatal(werr)
		}
		assertJSON(t, call.Body, flat)
	})
	checkReply := func(t *testing.T, body []byte, ct string, werr *wireerror.Error) {
		t.Helper()
		if werr != nil || ct != MediaTypeJSON {
			t.Fatalf("content type = %q, error = %v", ct, werr)
		}
		assertJSON(t, body, wrapped)
	}
	upstream := []byte(`{"petType":"dog","woof":"bark"}`)
	t.Run("success", func(t *testing.T) {
		body, ct, werr := a.EncodeResponse(b, upstream)
		checkReply(t, body, ct, werr)
	})
	t.Run("declared error", func(t *testing.T) {
		body, ct, werr := a.EncodeError(b, 409, upstream)
		checkReply(t, body, ct, werr)
	})
}

// TestEncodeResponseFlattensFlatUpstreamToTypedOneof: the adapter wraps the
// flattened upstream body under the matched oneof member key so protojson
// resolves it against the wrapper message's typed oneof (#132). The decoded
// proto exposes the typed variant via WhichOneof.
func TestEncodeResponseFlattensFlatUpstreamToTypedOneof(t *testing.T) {
	r := newDiscResolver(t)
	a := NewProtoJSON(r)

	const upstream = `{"pet":{"petType":"cat","meow":"purr"},"pets":[{"petType":"dog","woof":"bark"}]}`
	out, _, werr := a.EncodeResponse(tb{method: "POST", route: "/x", req: "acme.v1.Env", resp: "acme.v1.Env"}, []byte(upstream))
	if werr != nil {
		t.Fatalf("EncodeResponse: %v", werr)
	}
	env := msgOf(t, r.files, "acme.v1.Env")
	msg := dynamicpb.NewMessage(env)
	if err := proto.Unmarshal(out, msg); err != nil {
		t.Fatalf("output is not valid protobuf for Env: %v", err)
	}
	pet := msg.Get(env.Fields().ByName("pet")).Message()
	variant := pet.Descriptor().Oneofs().ByName("variant")
	active := pet.WhichOneof(variant)
	if active == nil || string(active.Name()) != "cat" {
		t.Fatalf("pet oneof active = %v, want cat", active)
	}
	cat := pet.Get(active).Message()
	if got := cat.Get(cat.Descriptor().Fields().ByName("meow")).String(); got != "purr" {
		t.Errorf("cat.meow = %q, want purr", got)
	}
	// The repeated field also went through the walker.
	pets := msg.Get(env.Fields().ByName("pets")).List()
	if pets.Len() != 1 {
		t.Fatalf("pets.len = %d, want 1", pets.Len())
	}
	elem := pets.Get(0).Message()
	activeElem := elem.WhichOneof(elem.Descriptor().Oneofs().ByName("variant"))
	if activeElem == nil || string(activeElem.Name()) != "dog" {
		t.Fatalf("pets[0] active = %v, want dog", activeElem)
	}
}

// TestDecodeRequestFlattensWrappedProtoToUpstream: a proto with the typed
// oneof set must emit the flattened OpenAPI shape (discriminator property +
// member fields at the top level) rather than the protojson "wrapped" shape.
func TestDecodeRequestFlattensWrappedProtoToUpstream(t *testing.T) {
	r := newDiscResolver(t)
	a := NewProtoJSON(r)

	// Build an Env with pet.cat set and pet.cat.{petType=cat, meow=purr}.
	envMD := msgOf(t, r.files, "acme.v1.Env")
	env := dynamicpb.NewMessage(envMD)
	petField := envMD.Fields().ByName("pet")
	petMsg := dynamicpb.NewMessage(petField.Message())
	catField := petField.Message().Fields().ByName("cat")
	catMsg := dynamicpb.NewMessage(catField.Message())
	catMsg.Set(catField.Message().Fields().ByName("petType"), protoreflect.ValueOfString("cat"))
	catMsg.Set(catField.Message().Fields().ByName("meow"), protoreflect.ValueOfString("purr"))
	petMsg.Set(catField, protoreflect.ValueOfMessage(catMsg))
	env.Set(petField, protoreflect.ValueOfMessage(petMsg))

	raw, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal env: %v", err)
	}
	call, werr := a.DecodeRequest(tb{method: "POST", route: "/x", req: "acme.v1.Env", resp: "acme.v1.Env"}, raw)
	if werr != nil {
		t.Fatalf("DecodeRequest: %v", werr)
	}
	var decoded map[string]any
	if err := json.Unmarshal(call.Body, &decoded); err != nil {
		t.Fatalf("adapter body is not JSON: %v (body=%s)", err, call.Body)
	}
	pet, ok := decoded["pet"].(map[string]any)
	if !ok {
		t.Fatalf("decoded.pet is not an object: %v", decoded["pet"])
	}
	if _, wrapped := pet["cat"]; wrapped {
		t.Fatalf("decoded.pet still carries the wrapped shape %v", pet)
	}
	if pet["petType"] != "cat" || pet["meow"] != "purr" {
		t.Errorf("decoded.pet = %v, want {petType:cat, meow:purr}", pet)
	}
}

// TestTransformFlatToWrappedOmitsUndeclaredDiscriminator verifies that a
// variant need not duplicate the union's discriminator property in its own
// message descriptor. Wrapping omits that property so protojson does not see
// an unknown member field; flattening still restores it on the wire.
func TestTransformFlatToWrappedOmitsUndeclaredDiscriminator(t *testing.T) {
	r := newDiscResolver(t)
	md := msgOf(t, r.files, "acme.v1.Env.PetVariant")

	wrapped, err := transformFlatToWrapped(md, r, []byte(`{"petType":"dog","woof":"bark"}`))
	if err != nil {
		t.Fatalf("transformFlatToWrapped: %v", err)
	}
	if got, want := string(wrapped), `{"dog":{"woof":"bark"}}`; got != want {
		t.Fatalf("wrapped = %s, want %s", got, want)
	}
	flat, err := transformWrappedToFlat(md, r, nil, nil, wrapped)
	if err != nil {
		t.Fatalf("transformWrappedToFlat: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(flat, &got); err != nil {
		t.Fatalf("unmarshal flattened JSON: %v", err)
	}
	if got["petType"] != "dog" || got["woof"] != "bark" {
		t.Fatalf("flattened = %v, want petType=dog and woof=bark", got)
	}
}

// TestTransformFlatToWrappedMissingDiscriminatorReturnsSpecificError proves
// the discriminator walker itself rejects a missing property. This cannot
// pass merely because ordinary protojson decoding rejected the same body.
func TestTransformFlatToWrappedMissingDiscriminatorReturnsSpecificError(t *testing.T) {
	r := newDiscResolver(t)
	md := msgOf(t, r.files, "acme.v1.Env.PetVariant")
	_, err := transformFlatToWrapped(md, r, []byte(`{"meow":"purr"}`))
	if err == nil || !strings.Contains(err.Error(), `missing discriminator property "petType"`) {
		t.Fatalf("want specific missing-discriminator error, got %v", err)
	}
}

// TestTransformFlatToWrappedUnknownDiscriminatorReturnsSpecificError proves
// the discriminator walker itself rejects a value absent from its mapping.
func TestTransformFlatToWrappedUnknownDiscriminatorReturnsSpecificError(t *testing.T) {
	r := newDiscResolver(t)
	md := msgOf(t, r.files, "acme.v1.Env.PetVariant")
	_, err := transformFlatToWrapped(md, r, []byte(`{"petType":"bird","chirp":"tweet"}`))
	if err == nil || !strings.Contains(err.Error(), `discriminator value "bird" is not in the mapping`) {
		t.Fatalf("want specific unknown-discriminator error, got %v", err)
	}
}
