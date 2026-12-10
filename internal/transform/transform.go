// Package transform is the mechanical transform runtime. It is a pure,
// codec-agnostic unit: a closed set of four hardcoded verbs over the
// top-level fields of a JSON object, applied in listed order, strict. It
// depends only on wireerror and the standard library. The server passes ops
// and bytes, so the runtime has no transport or codec knowledge and a
// future GraphQL/gRPC adapter reuses it untouched.
package transform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/alternet-dev/wavefront/internal/wireerror"
)

// Kind is a mechanical transform verb. The set is closed and shared by the
// bundle loader and this interpreter as the single source of truth.
type Kind string

const (
	KindRename      Kind = "rename"
	KindDefault     Kind = "default"
	KindOptionalize Kind = "optionalize"
	KindCoerce      Kind = "coerce"
)

// DefaultValue is the literal a `default` verb injects when the target field
// is absent. Construct it via NewDefaultValue, which admits only JSON scalars
// and preserves the original value losslessly (notably, it does not narrow
// integers to float64). Non-scalar defaults are rejected at construction
// (bundle load), so an illegal default is unrepresentable rather than a
// runtime surprise.
type DefaultValue struct{ v any }

// NewDefaultValue wraps a bundle-authored scalar (string, bool, null, or a
// number as decoded by the YAML loader). A map/slice/other non-scalar is
// rejected; the caller surfaces that as a load-time ValidationError.
func NewDefaultValue(v any) (DefaultValue, error) {
	switch v.(type) {
	case nil, bool, string, int, int64, uint64, float64:
		return DefaultValue{v: v}, nil
	default:
		return DefaultValue{}, fmt.Errorf("default value must be a JSON scalar, got %T", v)
	}
}

// JSON returns the wrapped scalar for verbatim injection into the body.
func (d DefaultValue) JSON() any { return d.v }

// Op is one parsed, statically-validated transform stanza. Exactly one verb
// is represented by Kind; bundle.Load validates shape before constructing
// it, so the runtime only ever meets data-dependent failures.
type Op struct {
	Kind     Kind         // the verb
	From     Path         // rename
	To       Path         // rename
	Field    Path         // default | optionalize | coerce
	Value    DefaultValue // default: the scalar to inject
	CoerceTo string       // coerce: string | number | bool
}

// ApplyRequest runs request ops (external→internal); failures are 422.
func ApplyRequest(ops []Op, body []byte) ([]byte, *wireerror.Error) {
	return apply(ops, body, true)
}

// ApplyResponse runs response ops (internal→external); failures are 502.
func ApplyResponse(ops []Op, body []byte) ([]byte, *wireerror.Error) {
	return apply(ops, body, false)
}

func apply(ops []Op, body []byte, request bool) ([]byte, *wireerror.Error) {
	fail := func(reason string) *wireerror.Error {
		if request {
			return wireerror.TransformFailedRequest(reason)
		}
		return wireerror.TransformFailedResponse(reason)
	}
	if len(ops) == 0 {
		return body, nil // byte-identical passthrough; no parse
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil || obj == nil || dec.Decode(new(any)) != io.EOF {
		return nil, fail("transform target is not a JSON object")
	}
	opts := newOptionalizedSet()
	for _, op := range ops {
		switch op.Kind {
		case KindOptionalize:
			opts.add(op.Field)
		case KindRename:
			toLeaf := op.To[len(op.To)-1].Name
			if werr := walkLeaves(obj, op.From, opts, fail, func(parent map[string]any, fromLeaf string) *wireerror.Error {
				v, ok := parent[fromLeaf]
				if !ok {
					if opts.coversByName(op.From) {
						return nil
					}
					return fail("rename source field " + op.From.String() + " is absent")
				}
				if _, exists := parent[toLeaf]; exists {
					return fail("rename target field " + op.To.String() + " already present")
				}
				delete(parent, fromLeaf)
				parent[toLeaf] = v
				return nil
			}); werr != nil {
				return nil, werr
			}
		case KindDefault:
			if werr := walkLeavesEnsureObjects(obj, op.Field, fail, func(parent map[string]any, leaf string) *wireerror.Error {
				if cur, ok := parent[leaf]; !ok || cur == nil {
					parent[leaf] = op.Value.JSON()
				}
				return nil
			}); werr != nil {
				return nil, werr
			}
		case KindCoerce:
			if werr := walkLeaves(obj, op.Field, opts, fail, func(parent map[string]any, leaf string) *wireerror.Error {
				v, ok := parent[leaf]
				if !ok {
					if opts.coversByName(op.Field) {
						return nil
					}
					return fail("coerce field " + op.Field.String() + " is absent")
				}
				cv, cerr := coerce(v, op.CoerceTo)
				if cerr != nil {
					return fail("coerce field " + op.Field.String() + ": " + cerr.Error())
				}
				parent[leaf] = cv
				return nil
			}); werr != nil {
				return nil, werr
			}
		}
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, fail("could not re-encode transformed body")
	}
	return out, nil
}

// coerce converts a non-null JSON scalar to string, number, or bool.
func coerce(v any, to string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch to {
	case "string":
		switch x := v.(type) {
		case string:
			return x, nil
		case json.Number:
			if digits, ok := exactInteger(x.String()); ok {
				return digits, nil
			}
			n, err := x.Float64()
			if err != nil {
				return x.String(), nil
			}
			return strconv.FormatFloat(n, 'f', -1, 64), nil
		case float64:
			return strconv.FormatFloat(x, 'f', -1, 64), nil
		case bool:
			return strconv.FormatBool(x), nil
		}
		return nil, errors.New("value is not a scalar")
	case "number":
		switch x := v.(type) {
		case json.Number, float64:
			return x, nil
		case string:
			if digits, ok := exactInteger(x); ok {
				return json.Number(digits), nil
			}
			n, err := strconv.ParseFloat(x, 64)
			if err != nil {
				return nil, errors.New("string is not numeric")
			}
			return n, nil
		}
		return nil, errors.New("value cannot become a number")
	case "bool":
		switch x := v.(type) {
		case bool:
			return x, nil
		case string:
			if x == "true" {
				return true, nil
			}
			if x == "false" {
				return false, nil
			}
			return nil, errors.New("string is not true/false")
		}
		return nil, errors.New("value cannot become a bool")
	}
	return nil, errors.New("unknown coerce target " + to)
}

// exactInteger converts a decimal integer to an exact JSON number token.
// Large exponents stay compact so the output remains bounded by the input.
func exactInteger(s string) (string, bool) {
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	} else {
		s = strings.TrimPrefix(s, "+")
	}
	var exponent int
	var exponentText string
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exponentText = s[i+1:]
		digits := exponentText
		if strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
			digits = digits[1:]
		}
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return "", false
		}
		// ParseInt saturates on overflow. Either bound is enough to decide
		// whether the decimal point is past the end of the supplied digits.
		parsed, _ := strconv.ParseInt(exponentText, 10, strconv.IntSize)
		exponent = int(parsed)
		s = s[:i]
	}
	whole, fraction, _ := strings.Cut(s, ".")
	digits := whole + fraction
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return "", false
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return sign + "0", true
	}
	if exponent < len(fraction)-len(digits) {
		return "", false
	}
	shift := exponent - len(fraction)
	if shift > 308 {
		whole = strings.TrimLeft(whole, "0")
		if whole == "" {
			whole = "0"
		}
		if fraction != "" {
			whole += "." + fraction
		}
		return sign + whole + "e" + exponentText, true
	}
	if shift >= 0 {
		return sign + digits + strings.Repeat("0", shift), true
	}
	end := len(digits) + shift
	if end <= 0 || strings.TrimRight(digits[end:], "0") != "" {
		return "", false
	}
	return sign + digits[:end], true
}
