// Package adapter is the codec boundary. It is interaction-model-agnostic: the
// core passes a Binding (never positional proto names) and the adapter never
// sees the inbound transport — DecodeRequest's product is the upstream intent.
// The server negotiates ProtoJSON and JSONJSON for descriptor-backed
// exchanges with an HTTP/JSON backend. GRPCJSON adds strict unary gRPC
// message framing around the descriptor-driven protobuf conversion.
// GraphQL maps GraphQL-over-HTTP envelopes to its single endpoint while
// preserving the request-defined response shape.
package adapter

import (
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/alternet-dev/wavefront/internal/wireerror"
)

// Binding is what the adapter needs to express upstream intent. bundle.Contract
// satisfies it structurally (no import cycle).
type Binding interface {
	Method() string
	Route() string
	RequestMessage() string
	ResponseMessage() string
	ErrorMessage(status int) (string, bool)
}

// UpstreamCall is the adapter's product: the intent of one upstream call. The
// adapter sets Method/Path/Body/ContentType from the binding + codec; it does
// not set RawQuery — the verbatim inbound query is transport the server owns.
type UpstreamCall struct {
	Method      string
	Path        string
	RawQuery    string
	Body        []byte
	ContentType string
}

// Adapter converts between an external codec and the internal JSON backend.
type Adapter interface {
	DecodeRequest(b Binding, in []byte) (UpstreamCall, *wireerror.Error)
	EncodeResponse(b Binding, upstreamJSON []byte) (out []byte, contentType string, err *wireerror.Error)
	EncodeError(b Binding, status int, upstreamJSON []byte) (out []byte, contentType string, err *wireerror.Error)
}

const (
	// MediaTypeProtobuf is the external protobuf representation. It aliases the
	// wire-error media type because wavefront-originated errors always use the
	// fixed protobuf envelope, regardless of negotiated response codec.
	MediaTypeProtobuf = wireerror.MediaTypeProtobuf
	// MediaTypeJSON is the descriptor-validated external JSON representation and
	// the representation used for every upstream request and response.
	MediaTypeJSON = "application/json"
)

// MessageResolver resolves a fully-qualified proto name to its descriptor.
// bundle.Bundle satisfies it structurally.
type MessageResolver interface {
	Message(fullName string) (protoreflect.MessageDescriptor, error)
}

// ProtoJSON converts binary protobuf to and from the backend's JSON shape.
type ProtoJSON struct{ descriptorAdapter }

// JSONJSON uses protobuf's JSON mapping for the external descriptor.
type JSONJSON struct{ descriptorAdapter }

func NewProtoJSON(r MessageResolver) *ProtoJSON {
	// The default protojson options resolve Any through the runtime registry.
	return &ProtoJSON{descriptorAdapter{resolver: r, mediaType: MediaTypeProtobuf}}
}

func NewJSONJSON(r MessageResolver) *JSONJSON {
	types := jsonTypeResolver{messages: r, Types: protoregistry.GlobalTypes}
	return &JSONJSON{descriptorAdapter{
		resolver:      r,
		mediaType:     MediaTypeJSON,
		jsonUnmarshal: protojson.UnmarshalOptions{Resolver: types},
	}}
}

// Both external representations use the same message descriptors and OpenAPI
// discriminator mappings. Only the external serialization differs.
type descriptorAdapter struct {
	resolver      MessageResolver
	mediaType     string
	jsonUnmarshal protojson.UnmarshalOptions
}

// jsonTypeResolver resolves Any payloads against the binding's bundle snapshot
// first, with the protobuf runtime registry as the fallback.
type jsonTypeResolver struct {
	*protoregistry.Types
	messages MessageResolver
}

func (r jsonTypeResolver) FindMessageByURL(url string) (protoreflect.MessageType, error) {
	return r.FindMessageByName(protoreflect.FullName(url[strings.LastIndexByte(url, '/')+1:]))
}

func (r jsonTypeResolver) FindMessageByName(name protoreflect.FullName) (protoreflect.MessageType, error) {
	md, err := r.messages.Message(string(name))
	if err != nil {
		return r.Types.FindMessageByName(name)
	}
	return dynamicpb.NewMessageType(md), nil
}

func (a *descriptorAdapter) MediaType() string { return a.mediaType }

func (a *descriptorAdapter) DecodeRequest(b Binding, in []byte) (UpstreamCall, *wireerror.Error) {
	md, err := a.resolver.Message(b.RequestMessage())
	if err != nil {
		return UpstreamCall{}, wireerror.DecodeFailed("request_message " + b.RequestMessage() + " is not resolvable")
	}
	call := UpstreamCall{Method: b.Method(), Path: b.Route()}
	// Synthetic Empty denotes a bodyless operation. Protobuf historically
	// ignores its bytes. JSON validates any supplied document before dropping it.
	empty := md.Fields().Len() == 0
	if empty && (len(in) == 0 || a.mediaType == MediaTypeProtobuf) {
		return call, nil
	}
	unmarshal, format := proto.Unmarshal, "protobuf"
	if a.mediaType == MediaTypeJSON {
		unmarshal, format = a.jsonUnmarshal.Unmarshal, "JSON"
	}
	msg := dynamicpb.NewMessage(md)
	if err := unmarshal(in, msg); err != nil {
		return UpstreamCall{}, wireerror.DecodeFailed("request body is not valid " + format + " for " + b.RequestMessage())
	}
	if empty {
		return call, nil
	}
	canonical, err := a.marshalJSON(msg)
	if err != nil {
		return UpstreamCall{}, wireerror.DecodeFailed("could not re-encode request as JSON")
	}
	if a.mediaType == MediaTypeProtobuf {
		in = nil
	}
	call.Body, err = transformWrappedToFlat(md, a.resolver, a.jsonUnmarshal.Resolver, in, canonical)
	if err != nil {
		return UpstreamCall{}, wireerror.DecodeFailed("could not convert request to upstream JSON: " + err.Error())
	}
	call.ContentType = MediaTypeJSON
	return call, nil
}

func (a *descriptorAdapter) EncodeResponse(b Binding, upstreamJSON []byte) ([]byte, string, *wireerror.Error) {
	return a.encodeMessage(b.ResponseMessage(), upstreamJSON)
}

func (a *descriptorAdapter) EncodeError(b Binding, status int, upstreamJSON []byte) ([]byte, string, *wireerror.Error) {
	name, ok := b.ErrorMessage(status)
	if !ok {
		return nil, "", wireerror.UpstreamError("no declared error message for status " + strconv.Itoa(status))
	}
	return a.encodeMessage(name, upstreamJSON)
}

func (a *descriptorAdapter) encodeMessage(name string, upstreamJSON []byte) ([]byte, string, *wireerror.Error) {
	md, err := a.resolver.Message(name)
	if err != nil {
		return nil, "", wireerror.UpstreamError("message " + name + " is not resolvable")
	}
	empty := md.Fields().Len() == 0
	if empty && (len(upstreamJSON) == 0 || a.mediaType == MediaTypeProtobuf) {
		return nil, a.mediaType, nil
	}
	if !empty {
		upstreamJSON, err = transformFlatToWrapped(md, a.resolver, upstreamJSON)
		if err != nil {
			return nil, "", wireerror.UpstreamError("could not wrap discriminated union: " + err.Error())
		}
	}
	msg := dynamicpb.NewMessage(md)
	if err := a.jsonUnmarshal.Unmarshal(upstreamJSON, msg); err != nil {
		return nil, "", wireerror.UpstreamError("upstream body did not match " + name)
	}
	if empty {
		return nil, a.mediaType, nil
	}
	var out []byte
	if a.mediaType == MediaTypeJSON {
		var canonical []byte
		canonical, err = a.marshalJSON(msg)
		if err == nil {
			out, err = jsonWalk{dir: dirCanonical, types: a.jsonUnmarshal.Resolver}.rewrite(md, upstreamJSON, canonical)
		}
	} else {
		out, err = proto.Marshal(msg)
	}
	if err != nil {
		return nil, "", wireerror.UpstreamError("could not encode upstream response")
	}
	return out, a.mediaType, nil
}

func (a *descriptorAdapter) marshalJSON(msg proto.Message) ([]byte, error) {
	return (protojson.MarshalOptions{Resolver: a.jsonUnmarshal.Resolver}).Marshal(msg)
}
