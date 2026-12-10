package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// DiscriminatorResolver is the optional capability the adapter type-asserts the
// resolver against. For a mapped-discriminator wrapper message it returns the
// discriminator property name (the OpenAPI "propertyName" — the JSON key that
// names the active member on the flattened wire) and the on-wire value →
// oneof-field-name mapping (#132). It is defined with scalar returns rather
// than a struct type so bundle.Bundle satisfies it structurally, the same
// convention bundle.Contract uses for Binding.
type DiscriminatorResolver interface {
	Discriminator(messageFullName string) (propertyName string, mapping map[string]string, ok bool)
}

// discInfo is the adapter's internal view of what DiscriminatorResolver
// returns. Keeping it local avoids coupling the adapter package to the
// bundle's public type and keeps the walker's call sites tidy.
type discInfo struct {
	propertyName string
	mapping      map[string]string
}

// transformWrappedToFlat writes validated JSON in the upstream shape and
// flattens any mapped discriminator wrappers.
func transformWrappedToFlat(md protoreflect.MessageDescriptor, resolver MessageResolver, types messageURLResolver, in []byte) ([]byte, error) {
	disc, _ := resolver.(DiscriminatorResolver)
	if types == nil {
		types = protoregistry.GlobalTypes
	}
	return jsonWalk{dir: dirToFlat, disc: disc, types: types}.rewrite(md, in)
}

// transformFlatToWrapped rewrites an upstream JSON body for md so each mapped
// discriminator position is wrapped under the matched oneof member key, which
// is what protojson will accept against the generated schema. It returns the
// original bytes only when resolver does not implement DiscriminatorResolver.
func transformFlatToWrapped(md protoreflect.MessageDescriptor, resolver MessageResolver, in []byte) ([]byte, error) {
	disc, ok := resolver.(DiscriminatorResolver)
	if !ok {
		return in, nil
	}
	return jsonWalk{dir: dirToWrapped, disc: disc}.rewrite(md, in)
}

type transformDir int

const (
	dirToFlat    transformDir = iota // normalize validated JSON and flatten for the backend
	dirToWrapped                     // wrap backend JSON before descriptor validation
	dirCanonical                     // normalize validated JSON for a JSON client
)

type messageURLResolver interface {
	FindMessageByURL(string) (protoreflect.MessageType, error)
}

type jsonWalk struct {
	dir   transformDir
	disc  DiscriminatorResolver
	types messageURLResolver
}

func (w jsonWalk) rewrite(md protoreflect.MessageDescriptor, in []byte) ([]byte, error) {
	if len(in) == 0 {
		return in, nil
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("invalid JSON: multiple top-level values")
		}
		return nil, err
	}
	out, err := w.message(md, v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func (w jsonWalk) message(md protoreflect.MessageDescriptor, v any) (any, error) {
	switch md.FullName() {
	case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue":
		return v, nil // Schemaless JSON keys and numbers belong to the document.
	case "google.protobuf.Int64Value", "google.protobuf.UInt64Value":
		if w.dir != dirToWrapped {
			return int64JSON(v, md.FullName() == "google.protobuf.UInt64Value")
		}
		return v, nil
	case "google.protobuf.Any":
		return w.anyMessage(v)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return v, nil
	}
	if w.disc != nil {
		if propName, mapping, ok := w.disc.Discriminator(string(md.FullName())); ok {
			info := discInfo{propertyName: propName, mapping: mapping}
			if w.dir == dirToFlat {
				return w.flattenWrapper(md, obj, info)
			}
			return w.wrapFlat(md, obj, info)
		}
	}
	return w.fields(md, obj)
}

func (w jsonWalk) fields(md protoreflect.MessageDescriptor, obj map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		field := lookupField(md, k)
		if field == nil {
			out[k] = v
			continue
		}
		transformed, err := w.field(field, v)
		if err != nil {
			return nil, err
		}
		if w.dir != dirToWrapped {
			k = field.JSONName()
		}
		out[k] = transformed
	}
	return out, nil
}

func (w jsonWalk) field(field protoreflect.FieldDescriptor, v any) (any, error) {
	switch {
	case field.IsMap():
		items, _ := v.(map[string]any)
		for k, item := range items {
			updated, err := w.element(field.MapValue(), item)
			if err != nil {
				return nil, err
			}
			items[k] = updated
		}
	case field.IsList():
		items, _ := v.([]any)
		for i, item := range items {
			updated, err := w.element(field, item)
			if err != nil {
				return nil, err
			}
			items[i] = updated
		}
	default:
		return w.element(field, v)
	}
	return v, nil
}

func (w jsonWalk) element(field protoreflect.FieldDescriptor, v any) (any, error) {
	if md := field.Message(); md != nil {
		return w.message(md, v)
	}
	if w.dir != dirToWrapped {
		switch field.Kind() {
		case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
			return int64JSON(v, false)
		case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
			return int64JSON(v, true)
		}
	}
	return v, nil
}

func (w jsonWalk) anyMessage(v any) (any, error) {
	obj, _ := v.(map[string]any)
	typeURL, _ := obj["@type"].(string)
	if typeURL == "" || w.types == nil {
		return v, nil
	}
	mt, err := w.types.FindMessageByURL(typeURL)
	if err != nil {
		return nil, err
	}
	// Any's payload uses its own protobuf JSON representation.
	w.dir, w.disc = dirCanonical, nil
	md := mt.Descriptor()
	switch md.FullName() {
	case "google.protobuf.Any", "google.protobuf.Int64Value", "google.protobuf.UInt64Value":
		obj["value"], err = w.message(md, obj["value"])
		return obj, err
	case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue":
		return v, nil
	default:
		return w.fields(md, obj)
	}
}

func int64JSON(v any, unsigned bool) (any, error) {
	var digits string
	switch x := v.(type) {
	case string:
		digits = x
	case json.Number:
		digits = x.String()
	default:
		return v, nil // An explicit null stays null.
	}
	// The descriptor already validated this value. Reuse protobuf's integer
	// parser for its exponent and fractional syntax without a float conversion.
	if unsigned {
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil {
			msg := new(wrapperspb.UInt64Value)
			if err := protojson.Unmarshal([]byte(strconv.Quote(digits)), msg); err != nil {
				return nil, err
			}
			n = msg.Value
		}
		return json.Number(strconv.FormatUint(n, 10)), nil
	}
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		msg := new(wrapperspb.Int64Value)
		if err := protojson.Unmarshal([]byte(strconv.Quote(digits)), msg); err != nil {
			return nil, err
		}
		n = msg.Value
	}
	return json.Number(strconv.FormatInt(n, 10)), nil
}

// flattenWrapper lowers one wrapper object from the protojson wrapped shape
// ({"<member_field>": {...}}) to the flattened OpenAPI shape (member fields
// at the top level, discriminator property restored). An unset oneof is
// forwarded as an empty JSON object.
func (w jsonWalk) flattenWrapper(md protoreflect.MessageDescriptor, obj map[string]any, info discInfo) (map[string]any, error) {
	// field-name -> discriminator value, built once from info.mapping.
	fieldToValue := make(map[string]string, len(info.mapping))
	for value, fieldName := range info.mapping {
		fieldToValue[fieldName] = value
	}
	// Validation allows null on an inactive oneof field.
	var fieldName string
	var activeValue any
	for k, v := range obj {
		if v != nil {
			fieldName, activeValue = k, v
			break
		}
	}
	if activeValue == nil {
		return map[string]any{}, nil
	}
	activeField := lookupField(md, fieldName)
	if activeField != nil {
		fieldName = string(activeField.Name())
	}
	discValue, ok := fieldToValue[fieldName]
	if !ok {
		return nil, fmt.Errorf("discriminator wrapper %s: unexpected field %q (not a mapped member)", md.FullName(), fieldName)
	}
	member, ok := activeValue.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("discriminator wrapper %s: member %q value is not an object", md.FullName(), fieldName)
	}
	// Recurse into the member's own fields so nested discriminators within the
	// variant message are flattened too.
	if activeField != nil && activeField.Message() != nil {
		recursed, err := w.message(activeField.Message(), member)
		if err != nil {
			return nil, err
		}
		member = recursed.(map[string]any)
	}
	out := make(map[string]any, len(member)+1)
	for k, v := range member {
		out[k] = v
	}
	// Restore the discriminator property. The member's own schema includes it
	// (FastAPI emits it on every variant), but the user may have omitted it in
	// a hand-authored message; writing it unconditionally keeps the upstream
	// contract honored.
	out[info.propertyName] = discValue
	return out, nil
}

// wrapFlat rewrites one flattened upstream object ({"petType": "cat", ...})
// into protojson's wrapped shape ({"cat": {...}}), looking up the active
// member via info.mapping. An object with no discriminator property is a
// contract violation and is reported.
func (w jsonWalk) wrapFlat(md protoreflect.MessageDescriptor, obj map[string]any, info discInfo) (map[string]any, error) {
	rawValue, ok := obj[info.propertyName]
	if !ok {
		return nil, fmt.Errorf("discriminator wrapper %s: missing discriminator property %q on upstream object", md.FullName(), info.propertyName)
	}
	discValue, ok := rawValue.(string)
	if !ok {
		return nil, fmt.Errorf("discriminator wrapper %s: discriminator property %q is not a string", md.FullName(), info.propertyName)
	}
	fieldName, ok := info.mapping[discValue]
	if !ok {
		return nil, fmt.Errorf("discriminator wrapper %s: discriminator value %q is not in the mapping", md.FullName(), discValue)
	}
	memberField := memberFieldDescriptor(md, fieldName)
	var memberDesc protoreflect.MessageDescriptor
	if memberField != nil {
		memberDesc = memberField.Message()
	}
	memberDeclaresDiscriminator := memberDesc != nil && lookupField(memberDesc, info.propertyName) != nil
	// Build the member object. Keep the discriminator only when the selected
	// member declares it; otherwise protojson would reject it as unknown.
	member := make(map[string]any, len(obj))
	for k, v := range obj {
		if k == info.propertyName && !memberDeclaresDiscriminator {
			continue
		}
		member[k] = v
	}
	// Recurse into the member's descriptor so nested discriminators inside
	// the variant message are wrapped too.
	if memberDesc != nil {
		recursed, err := w.message(memberDesc, member)
		if err != nil {
			return nil, err
		}
		member = recursed.(map[string]any)
	}
	return map[string]any{fieldName: member}, nil
}

// lookupField resolves one JSON key to its FieldDescriptor against md. Both
// the JSON name (what protojson writes) and the proto field name are checked —
// the generator always sets json_name to the original OpenAPI property, so
// upstream JSON keys hit by json_name while proto field names are the fallback.
func lookupField(md protoreflect.MessageDescriptor, key string) protoreflect.FieldDescriptor {
	if f := md.Fields().ByJSONName(key); f != nil {
		return f
	}
	return md.Fields().ByTextName(key)
}

// memberFieldDescriptor returns the descriptor for the oneof member named by
// fieldName within a wrapper message. The wrapper's fields are the oneof's
// members by construction.
func memberFieldDescriptor(md protoreflect.MessageDescriptor, fieldName string) protoreflect.FieldDescriptor {
	return md.Fields().ByName(protoreflect.Name(fieldName))
}
