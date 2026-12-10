// Package transform applies four mechanical verbs to JSON object fields in
// the listed order. Field paths can address top-level fields, nested fields,
// and fields inside array elements. The runtime depends only on wireerror
// and the standard library. It receives operations and bytes and has no
// transport or codec knowledge.
package transform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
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

// coerce converts a JSON scalar to string, number, or bool and preserves null.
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
			number, _ := exactDecimal(x.String()) // JSON decoding already validated the token.
			return number, nil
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
			if number, ok := exactDecimal(x); ok {
				return json.Number(number), nil
			}
			if number, ok := exactHex(x); ok {
				return number, nil
			}
			return nil, errors.New("string is not numeric")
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

// exactDecimal converts decimal notation to an exact JSON number token. The
// token is in plain form without trailing fraction zeros, so a double written
// with its shortest digits gets the text strconv.FormatFloat gives it. A
// nonzero value written with an exponent keeps it if rounding to a double
// overflows or yields zero, which also bounds the zeros that plain form adds.
func exactDecimal(s string) (string, bool) {
	if strings.ContainsRune(s, '_') {
		// Check separator placement with the legacy parser. The conversion
		// below uses the decimal digits directly, even outside double range.
		if _, err := strconv.ParseFloat(s, 64); errors.Is(err, strconv.ErrSyntax) {
			return "", false
		}
		s = strings.ReplaceAll(s, "_", "")
	}
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	} else {
		s = strings.TrimPrefix(s, "+")
	}
	mantissa, exponent := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, exponent = s[:i], s[i+1:]
		digits := exponent
		if strings.HasPrefix(digits, "+") || strings.HasPrefix(digits, "-") {
			digits = digits[1:]
		}
		if digits == "" || strings.Trim(digits, "0123456789") != "" {
			return "", false
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := whole + fraction
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return "", false
	}
	significant := strings.TrimLeft(digits, "0")
	if significant == "" {
		return sign + "0", true
	}
	// The value is 0.<significant> times ten to the power of point.
	point := len(whole) - (len(digits) - len(significant))
	if exponent != "" {
		shift, err := strconv.Atoi(exponent)
		if err != nil || !doubleRange(significant, point, shift) {
			return sign + plainDecimal(whole, fraction) + "e" + exponent, true
		}
		point += shift
	}
	if point < 0 {
		significant, point = strings.Repeat("0", -point)+significant, 0
	} else if point > len(significant) {
		significant += strings.Repeat("0", point-len(significant))
	}
	return sign + plainDecimal(significant[:point], strings.TrimRight(significant[point:], "0")), true
}

// exactHex converts a hexadecimal floating-point string to an exact JSON
// number token. It rejects a value that a double would round.
func exactHex(s string) (json.Number, bool) {
	if !strings.ContainsAny(s, "xX") {
		return "", false
	}
	number, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return "", false
	}
	const doublePrecision = 53
	exact, _, err := big.ParseFloat(s, 0, doublePrecision, big.ToNearestEven)
	if err != nil || exact.Acc() != big.Exact || exact.Cmp(big.NewFloat(number)) != 0 {
		return "", false
	}
	if exact.Sign() == 0 && exact.Signbit() {
		return "-0", true
	}
	// A reduced denominator of 2^n needs exactly n decimal places.
	rational, _ := exact.Rat(nil)
	return json.Number(rational.FloatString(rational.Denom().BitLen() - 1)), true
}

// doubleRange reports whether 0.<significant> times ten to the power of
// point+shift rounds to a finite, nonzero double. It bounds the power before it
// calls ParseFloat, which does not read a long exponent to the end.
func doubleRange(significant string, point, shift int) bool {
	const limit = 400 // Doubles need powers from -323 to 309.
	if shift < -limit-point || shift > limit-point {
		return false
	}
	f, err := strconv.ParseFloat("0."+significant+"e"+strconv.Itoa(point+shift), 64)
	return err == nil && f != 0
}

// plainDecimal joins the digits around a decimal point as a JSON number.
func plainDecimal(whole, fraction string) string {
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	if fraction != "" {
		whole += "." + fraction
	}
	return whole
}
