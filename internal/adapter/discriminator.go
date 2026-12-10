package adapter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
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
// flattens mapped discriminator wrappers outside google.protobuf.Any payloads.
func transformWrappedToFlat(md protoreflect.MessageDescriptor, resolver MessageResolver, types jsonResolver, in, canonical []byte) ([]byte, error) {
	disc, _ := resolver.(DiscriminatorResolver)
	if types == nil {
		types = protoregistry.GlobalTypes
	}
	return jsonWalk{dir: dirToFlat, disc: disc, types: types}.rewrite(md, in, canonical)
}

// transformFlatToWrapped rewrites an upstream JSON body for md so each mapped
// discriminator position is wrapped under the matched oneof member key, which
// is what protojson will accept against the generated schema.
func transformFlatToWrapped(md protoreflect.MessageDescriptor, resolver MessageResolver, in []byte) ([]byte, error) {
	disc, ok := resolver.(DiscriminatorResolver)
	// Custom protobuf JSON shapes can go directly to protojson for validation.
	if !ok || customMessageJSON(md.FullName()) {
		return in, nil
	}
	return jsonWalk{dir: dirToWrapped, disc: disc}.rewrite(md, in, nil)
}

type transformDir int

const (
	dirToFlat    transformDir = iota // normalize validated JSON and flatten for the backend
	dirToWrapped                     // wrap backend JSON before descriptor validation
	dirCanonical                     // normalize validated JSON for a JSON client
)

type jsonResolver interface {
	protoregistry.MessageTypeResolver
	protoregistry.ExtensionTypeResolver
}

type jsonWalk struct {
	dir   transformDir
	disc  DiscriminatorResolver
	types jsonResolver
}

// rewrite uses the original JSON for presence, nulls, and untyped values. The
// protojson encoding supplies the normalized representation of typed values.
// With only one document, both views refer to that document.
func (w jsonWalk) rewrite(md protoreflect.MessageDescriptor, in, canonical []byte) ([]byte, error) {
	if len(in) == 0 && len(canonical) == 0 {
		return nil, nil
	}
	if len(in) == 0 {
		in, canonical = canonical, nil
	}
	// Upstream wrapping runs before protojson validation. Reject duplicate
	// object members here so conversion to maps cannot hide them from it.
	v, err := decodeJSON(in, w.dir == dirToWrapped)
	if err != nil {
		return nil, err
	}
	normalized := v
	if len(canonical) != 0 {
		normalized, err = readJSON(canonical)
		if err != nil {
			return nil, err
		}
	}
	out, err := w.message(md, v, normalized)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

func readJSON(in []byte) (any, error) {
	return decodeJSON(in, false)
}

func decodeJSON(in []byte, rejectDuplicates bool) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(in))
	dec.UseNumber()
	var v any
	var err error
	if rejectDuplicates {
		v, err = readUniqueJSONValue(dec, 0)
	} else {
		err = dec.Decode(&v)
	}
	if err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("invalid JSON: multiple top-level values")
		}
		return nil, err
	}
	return v, nil
}

func readUniqueJSONValue(dec *json.Decoder, depth int) (any, error) {
	token, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return token, nil
	}
	// Match encoding/json's limit for decoding nested objects and arrays.
	if depth >= 10000 {
		return nil, fmt.Errorf("invalid JSON: nesting depth exceeded")
	}
	if token == json.Delim('{') {
		obj := make(map[string]any)
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, exists := obj[name]; exists {
				return nil, fmt.Errorf("invalid JSON: duplicate object member %q", name)
			}
			value, err := readUniqueJSONValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			obj[name] = value
		}
		_, err := dec.Token()
		return obj, err
	}
	items := make([]any, 0)
	for dec.More() {
		value, err := readUniqueJSONValue(dec, depth+1)
		if err != nil {
			return nil, err
		}
		items = append(items, value)
	}
	_, err = dec.Token()
	return items, err
}

func (w jsonWalk) message(md protoreflect.MessageDescriptor, v, normalized any) (any, error) {
	if v == nil {
		return nil, nil
	}
	if customMessageJSON(md.FullName()) {
		if w.dir == dirToWrapped {
			return v, nil
		}
		switch md.FullName() {
		case "google.protobuf.Struct", "google.protobuf.Value", "google.protobuf.ListValue":
			return v, nil
		case "google.protobuf.Int64Value", "google.protobuf.UInt64Value":
			return json.Number(normalized.(string)), nil
		case "google.protobuf.Any":
			return w.anyMessage(v, normalized)
		default:
			return normalized, nil
		}
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return v, nil
	}
	canonical, _ := normalized.(map[string]any)
	if w.disc != nil {
		if propName, mapping, ok := w.disc.Discriminator(string(md.FullName())); ok {
			info := discInfo{propertyName: propName, mapping: mapping}
			if w.dir == dirToFlat {
				return w.flattenWrapper(md, obj, canonical, info)
			}
			return w.wrapFlat(md, obj, info)
		}
	}
	return w.fields(md, obj, canonical)
}

func (w jsonWalk) fields(md protoreflect.MessageDescriptor, obj, canonical map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		field := lookupField(md, k)
		if field == nil {
			field = w.extensionField(md, k)
		}
		if field == nil {
			if normalized, ok := canonical[k]; ok {
				v = normalized
			}
			out[k] = v
			continue
		}
		if w.dir != dirToWrapped {
			k = field.JSONName()
		}
		normalized, present := canonical[k]
		if w.dir != dirToWrapped && !present && v != nil && !field.IsList() && !field.IsMap() {
			normalized = implicitScalarDefault(field)
		}
		transformed, err := w.field(field, v, normalized)
		if err != nil {
			return nil, err
		}
		out[k] = transformed
	}
	return out, nil
}

func (w jsonWalk) extensionField(md protoreflect.MessageDescriptor, key string) protoreflect.FieldDescriptor {
	if w.types == nil || !strings.HasPrefix(key, "[") || !strings.HasSuffix(key, "]") {
		return nil
	}
	ext, err := w.types.FindExtensionByName(protoreflect.FullName(key[1 : len(key)-1]))
	if err != nil {
		return nil
	}
	field := ext.TypeDescriptor()
	if field.ContainingMessage().FullName() == md.FullName() && md.ExtensionRanges().Has(field.Number()) {
		return field
	}
	return nil
}

func (w jsonWalk) field(field protoreflect.FieldDescriptor, v, normalized any) (any, error) {
	switch {
	case field.IsMap():
		items, ok := v.(map[string]any)
		if !ok {
			return v, nil
		}
		canonical, _ := normalized.(map[string]any)
		out := make(map[string]any, len(items))
		for k, item := range items {
			if w.dir != dirToWrapped {
				k = canonicalMapKey(field.MapKey().Kind(), k)
			}
			updated, err := w.element(field.MapValue(), item, canonical[k])
			if err != nil {
				return nil, err
			}
			out[k] = updated
		}
		return out, nil
	case field.IsList():
		items, ok := v.([]any)
		if !ok {
			return v, nil
		}
		canonical, _ := normalized.([]any)
		out := make([]any, len(items))
		for i, item := range items {
			updated, err := w.element(field, item, canonical[i])
			if err != nil {
				return nil, err
			}
			out[i] = updated
		}
		return out, nil
	default:
		return w.element(field, v, normalized)
	}
}

func (w jsonWalk) element(field protoreflect.FieldDescriptor, v, normalized any) (any, error) {
	if v == nil {
		return nil, nil
	}
	if md := field.Message(); md != nil {
		return w.message(md, v, normalized)
	}
	if w.dir == dirToWrapped {
		return v, nil
	}
	switch field.Kind() {
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return json.Number(normalized.(string)), nil
	default:
		return normalized, nil
	}
}

// implicitScalarDefault restores a supplied scalar that protojson omitted
// because the descriptor gives it implicit presence.
func implicitScalarDefault(field protoreflect.FieldDescriptor) any {
	switch field.Kind() {
	case protoreflect.StringKind, protoreflect.BytesKind:
		return ""
	case protoreflect.BoolKind:
		return false
	case protoreflect.EnumKind:
		if field.Enum().FullName() == "google.protobuf.NullValue" {
			return nil
		}
		return string(field.Enum().Values().ByNumber(field.Default().Enum()).Name())
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return "0"
	default:
		return json.Number("0")
	}
}

func canonicalMapKey(kind protoreflect.Kind, key string) string {
	// Map keys were already validated against the descriptor by protojson.
	switch kind {
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		n, _ := strconv.ParseInt(key, 10, 64)
		return strconv.FormatInt(n, 10)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		n, _ := strconv.ParseUint(key, 10, 64)
		return strconv.FormatUint(n, 10)
	default:
		return key
	}
}

func (w jsonWalk) anyMessage(v, normalized any) (any, error) {
	obj, _ := v.(map[string]any)
	typeURL, _ := obj["@type"].(string)
	if typeURL == "" || w.types == nil {
		return v, nil
	}
	mt, err := w.types.FindMessageByURL(typeURL)
	if err != nil {
		return nil, err
	}
	// Keep the protobuf JSON wrapper shape for discriminated unions inside Any.
	w.dir, w.disc = dirCanonical, nil
	md := mt.Descriptor()
	canonical, _ := normalized.(map[string]any)
	if customMessageJSON(md.FullName()) {
		raw, present := obj["value"]
		if !present {
			return obj, nil // Any permits an omitted value for google.protobuf.Empty.
		}
		value, err := w.message(md, raw, canonical["value"])
		return map[string]any{"@type": typeURL, "value": value}, err
	}
	return w.fields(md, obj, canonical)
}

func customMessageJSON(name protoreflect.FullName) bool {
	switch name {
	case "google.protobuf.Any", "google.protobuf.Duration", "google.protobuf.Timestamp",
		"google.protobuf.FieldMask", "google.protobuf.Empty", "google.protobuf.Struct",
		"google.protobuf.Value", "google.protobuf.ListValue", "google.protobuf.BoolValue",
		"google.protobuf.BytesValue", "google.protobuf.DoubleValue", "google.protobuf.FloatValue",
		"google.protobuf.Int32Value", "google.protobuf.Int64Value", "google.protobuf.StringValue",
		"google.protobuf.UInt32Value", "google.protobuf.UInt64Value":
		return true
	default:
		return false
	}
}

// flattenWrapper lowers one wrapper object from the protojson wrapped shape
// ({"<member_field>": {...}}) to the flattened OpenAPI shape (member fields
// at the top level, discriminator property restored). An unset oneof is
// forwarded as an empty JSON object.
func (w jsonWalk) flattenWrapper(md protoreflect.MessageDescriptor, obj, canonical map[string]any, info discInfo) (map[string]any, error) {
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
		recursed, err := w.message(activeField.Message(), member, canonical[activeField.JSONName()])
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
		recursed, err := w.message(memberDesc, member, member)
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
