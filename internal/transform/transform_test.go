package transform

import (
	"bytes"
	"encoding/json"
	"math"
	"math/big"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/wireerror"
)

func mustDV(t *testing.T, v any) DefaultValue {
	t.Helper()
	d, err := NewDefaultValue(v)
	if err != nil {
		t.Fatalf("NewDefaultValue(%#v): %v", v, err)
	}
	return d
}

func mustPath(t *testing.T, s string) Path {
	t.Helper()
	p, err := ParsePath(s)
	if err != nil {
		t.Fatalf("ParsePath(%q): %v", s, err)
	}
	return p
}

func TestNewDefaultValueRejectsNonScalar(t *testing.T) {
	for _, v := range []any{map[string]any{"a": 1}, []any{1, 2}} {
		if _, err := NewDefaultValue(v); err == nil {
			t.Errorf("NewDefaultValue(%#v) should reject non-scalar", v)
		}
	}
	for _, v := range []any{"s", 7, int64(1 << 60), 3.5, true, nil} {
		if _, err := NewDefaultValue(v); err != nil {
			t.Errorf("NewDefaultValue(%#v) should accept scalar: %v", v, err)
		}
	}
}

func TestNoOpsIsByteIdenticalPassthrough(t *testing.T) {
	in := []byte(`{"a":1}` + "\n  trailing")
	out, e := ApplyRequest(nil, in)
	if e != nil {
		t.Fatalf("unexpected error: %v", e)
	}
	if !bytes.Equal(out, in) {
		t.Errorf("no-ops mutated body: got %q want %q", out, in)
	}
}

func TestRenameMovesKey(t *testing.T) {
	out, e := ApplyRequest([]Op{{Kind: "rename", From: mustPath(t, "displayName"), To: mustPath(t, "display_name")}},
		[]byte(`{"displayName":"Ada"}`))
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"display_name":"Ada"}` {
		t.Errorf("got %s", out)
	}
}

func TestRenameAbsentSourceFailsRequest422(t *testing.T) {
	_, e := ApplyRequest([]Op{{Kind: "rename", From: mustPath(t, "x"), To: mustPath(t, "y")}}, []byte(`{}`))
	if e == nil || e.HTTPStatus() != 422 || e.Code() != "transform_failed" {
		t.Fatalf("want 422 transform_failed, got %v", e)
	}
}

func TestRenameAbsentSourceFailsResponse502(t *testing.T) {
	_, e := ApplyResponse([]Op{{Kind: "rename", From: mustPath(t, "x"), To: mustPath(t, "y")}}, []byte(`{}`))
	if e == nil || e.HTTPStatus() != 502 {
		t.Fatalf("want 502, got %v", e)
	}
}

func TestRenameCollisionFails(t *testing.T) {
	_, e := ApplyRequest([]Op{{Kind: "rename", From: mustPath(t, "a"), To: mustPath(t, "b")}}, []byte(`{"a":1,"b":2}`))
	if e == nil {
		t.Fatal("want collision error")
	}
}

func TestOptionalizeBeforeRenameSkips(t *testing.T) {
	out, e := ApplyRequest([]Op{
		{Kind: "optionalize", Field: mustPath(t, "displayName")},
		{Kind: "rename", From: mustPath(t, "displayName"), To: mustPath(t, "display_name")},
	}, []byte(`{"keep":1}`))
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"keep":1}` {
		t.Errorf("got %s", out)
	}
}

func TestDefaultFillsWhenAbsentOrNull(t *testing.T) {
	out, e := ApplyRequest([]Op{{Kind: KindDefault, Field: mustPath(t, "locale"), Value: mustDV(t, "en-US")}},
		[]byte(`{"x":1}`))
	if e != nil || string(out) != `{"locale":"en-US","x":1}` {
		t.Fatalf("got %s err %v", out, e)
	}
	out, _ = ApplyRequest([]Op{{Kind: KindDefault, Field: mustPath(t, "locale"), Value: mustDV(t, "en-US")}},
		[]byte(`{"locale":"fr"}`))
	if string(out) != `{"locale":"fr"}` {
		t.Errorf("must not overwrite present value: %s", out)
	}
}

func TestCoerce(t *testing.T) {
	out, e := ApplyRequest([]Op{{Kind: "coerce", Field: mustPath(t, "id"), CoerceTo: "string"}},
		[]byte(`{"id":4291}`))
	if e != nil || string(out) != `{"id":"4291"}` {
		t.Fatalf("number->string: got %s err %v", out, e)
	}
	out, e = ApplyRequest([]Op{{Kind: "coerce", Field: mustPath(t, "n"), CoerceTo: "number"}},
		[]byte(`{"n":"12"}`))
	if e != nil || string(out) != `{"n":12}` {
		t.Fatalf("string->number: got %s err %v", out, e)
	}
	_, e = ApplyRequest([]Op{{Kind: "coerce", Field: mustPath(t, "n"), CoerceTo: "number"}},
		[]byte(`{"n":"abc"}`))
	if e == nil {
		t.Error("non-numeric string -> number must fail")
	}
	_, e = ApplyRequest([]Op{{Kind: "coerce", Field: mustPath(t, "o"), CoerceTo: "string"}},
		[]byte(`{"o":{"k":1}}`))
	if e == nil {
		t.Error("non-scalar coerce must fail")
	}
	out, e = ApplyRequest([]Op{{Kind: "coerce", Field: mustPath(t, "id"), CoerceTo: "string"}},
		[]byte(`{"id":1234567}`))
	if e != nil || string(out) != `{"id":"1234567"}` {
		t.Fatalf("large integer->string: got %s err %v", out, e)
	}
}

func TestTransformsKeepUntouchedNumberTokens(t *testing.T) {
	ops := []Op{{Kind: KindRename, From: mustPath(t, "from"), To: mustPath(t, "to")}}
	const in = `{"from":false,"data":[9007199254740993,-1.250e+02]}`
	const want = `{"data":[9007199254740993,-1.250e+02],"to":false}`
	t.Run("request", func(t *testing.T) {
		out, err := ApplyRequest(ops, []byte(in))
		if err != nil || string(out) != want {
			t.Fatalf("got %s, error %v, want %s", out, err, want)
		}
	})
	t.Run("response", func(t *testing.T) {
		out, err := ApplyResponse(ops, []byte(in))
		if err != nil || string(out) != want {
			t.Fatalf("got %s, error %v, want %s", out, err, want)
		}
	})
	for _, trailing := range []string{` {}`, ` invalid`} {
		if _, err := ApplyRequest(ops, []byte(in+trailing)); err == nil {
			t.Errorf("accepted trailing data %q", trailing)
		}
	}
}

func TestCoerceKeepsExactIntegersAndNull(t *testing.T) {
	path := mustPath(t, "id")
	for _, tc := range []struct{ name, target, in, want string }{
		{"integer to string", "string", `{"id":-9007199254740993}`, `{"id":"-9007199254740993"}`},
		{"string to integer", "number", `{"id":"18446744073709551615"}`, `{"id":18446744073709551615}`},
		{"signed padded integer", "number", `{"id":"+0009007199254740993"}`, `{"id":9007199254740993}`},
		{"integer with digit separators", "number", `{"id":"9_007_199_254_740_993"}`, `{"id":9007199254740993}`},
		{"decimal with digit separators", "number", `{"id":"1.234_567_890_123_456_789e-0_3"}`, `{"id":0.001234567890123456789}`},
		{"integer exponent to string", "string", `{"id":9.007199254740993e15}`, `{"id":"9007199254740993"}`},
		{"integer exponent to number", "number", `{"id":"9.007199254740993e15"}`, `{"id":9007199254740993}`},
		{"large exponent to number", "number", `{"id":"1e309"}`, `{"id":1e309}`},
		{"large exponent with fractional digits to number", "number", `{"id":"1.0e309"}`, `{"id":1.0e309}`},
		{"large exponent with fractional digits to string", "string", `{"id":1.0e309}`, `{"id":"1.0e309"}`},
		{"padded large exponent to number", "number", `{"id":"+.1E+310"}`, `{"id":0.1e+310}`},
		{"exponent beyond machine range to number", "number", `{"id":"1e999999999999999999999"}`, `{"id":1e999999999999999999999}`},
		{"small exponent to string", "string", `{"id":1e-400}`, `{"id":"1e-400"}`},
		{"small exponent to number", "number", `{"id":"1e-400"}`, `{"id":1e-400}`},
		{"padded fraction to number", "number", `{"id":"+.1234567890123456789"}`, `{"id":0.1234567890123456789}`},
		{"exact fraction to string", "string", `{"id":9007199254740993.25}`, `{"id":"9007199254740993.25"}`},
		{"null to string", "string", `{"id":null}`, `{"id":null}`},
		{"null to number", "number", `{"id":null}`, `{"id":null}`},
		{"null to bool", "bool", `{"id":null}`, `{"id":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coerce := Op{Kind: KindCoerce, Field: path, CoerceTo: tc.target}
			out, err := ApplyResponse([]Op{coerce}, []byte(tc.in))
			if err != nil || string(out) != tc.want {
				t.Errorf("got %s, error %v, want %s", out, err, tc.want)
			}
			out, err = ApplyRequest([]Op{coerce}, []byte(tc.in))
			if err != nil || string(out) != tc.want {
				t.Errorf("request got %s, error %v, want %s", out, err, tc.want)
			}
			out, err = ApplyRequest([]Op{{Kind: KindOptionalize, Field: path}, coerce}, []byte(tc.in))
			if err != nil || string(out) != tc.want {
				t.Errorf("with optionalize got %s, error %v, want %s", out, err, tc.want)
			}
		})
	}
}

func TestCoerceKeepsHexStringsADoubleHoldsExactly(t *testing.T) {
	ops := []Op{{Kind: KindCoerce, Field: mustPath(t, "v"), CoerceTo: "number"}}
	for in, want := range map[string]string{
		"0x1p0": "1", "0X1P4": "16", "-0x1.8p1": "-3", "+0x_1_0p-5": "0.5", "-0x0p0": "-0",
		"0x1p60": "1152921504606846976", "0x1.0000000000001p-1": "0.50000000000000011102230246251565404236316680908203125",
	} {
		out, err := ApplyRequest(ops, []byte(`{"v":"`+in+`"}`))
		if err != nil || string(out) != `{"v":`+want+`}` {
			t.Errorf("coercing %s returned %s, error %v, want %s", in, out, err, want)
		}
	}
	for in, want := range map[string]float64{
		"0x1p-1074": math.SmallestNonzeroFloat64, "0x1.fffffffffffffp1023": math.MaxFloat64,
	} {
		out, err := ApplyRequest(ops, []byte(`{"v":"`+in+`"}`))
		if err != nil {
			t.Fatalf("coercing %s: %v", in, err)
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(out, &obj); err != nil {
			t.Fatalf("coercing %s returned invalid JSON: %v", in, err)
		}
		got, ok := new(big.Rat).SetString(string(obj["v"]))
		if !ok || got.Cmp(new(big.Rat).SetFloat64(want)) != 0 {
			t.Errorf("coercing %s returned %s, want an exact JSON number", in, out)
		}
	}
}

func TestCoerceRejectsInvalidDecimalStrings(t *testing.T) {
	ops := []Op{{Kind: KindCoerce, Field: mustPath(t, "v"), CoerceTo: "number"}}
	for _, input := range []string{`"_12"`, `"12_"`, `"1__2"`, `"1_.2"`, `"1e_2"`,
		`"0x10"`, `"0x1__0p0"`, `"0x20000000000001p0"`, `"0x1p-1075"`, `"0x3p-1075"`, `"0x1p1024"`, `"NaN"`, `"Inf"`} {
		if out, err := ApplyRequest(ops, []byte(`{"v":`+input+`}`)); err == nil {
			t.Errorf("coercing %s returned %s, want an error", input, out)
		}
	}
}

func TestCoerceWritesDecimalsInPlainForm(t *testing.T) {
	path := mustPath(t, "v")
	for _, tc := range []struct{ name, target, in, want string }{
		{"trailing zero to string", "string", `{"v":1.50}`, `{"v":"1.5"}`},
		{"trailing zeros after an exponent to string", "string", `{"v":1.2500e1}`, `{"v":"12.5"}`},
		{"exponent within the digits to string", "string", `{"v":1.25e1}`, `{"v":"12.5"}`},
		{"negative exponent to string", "string", `{"v":1e-07}`, `{"v":"0.0000001"}`},
		{"negative exponent within the digits to string", "string", `{"v":-1234.5e-2}`, `{"v":"-12.345"}`},
		{"negative zero to string", "string", `{"v":-0.0}`, `{"v":"-0"}`},
		{"unrounded fraction to string", "string", `{"v":0.1234567890123456789}`, `{"v":"0.1234567890123456789"}`},
		{"unrounded exponent to string", "string", `{"v":1.234567890123456789e-3}`, `{"v":"0.001234567890123456789"}`},
		{"value above the double range to string", "string", `{"v":1.9e308}`, `{"v":"1.9e308"}`},
		{"trailing zero to number", "number", `{"v":"1.50"}`, `{"v":1.5}`},
		{"negative exponent to number", "number", `{"v":"1e-07"}`, `{"v":0.0000001}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := []Op{{Kind: KindCoerce, Field: path, CoerceTo: tc.target}}
			for side, apply := range map[string]func([]Op, []byte) ([]byte, *wireerror.Error){
				"request": ApplyRequest, "response": ApplyResponse,
			} {
				out, err := apply(ops, []byte(tc.in))
				if err != nil || string(out) != tc.want {
					t.Errorf("%s got %s, error %v, want %s", side, out, err, tc.want)
				}
			}
		})
	}
}

// strconv.ParseFloat stops reading an exponent after five digits, so leading
// fraction zeros can make it read a huge value as an ordinary one.
func TestCoerceDoesNotExpandHugeExponents(t *testing.T) {
	zeros := strings.Repeat("0", 20000)
	for _, token := range []string{
		"0." + zeros + "1e2000001",
		"1" + zeros + "e-2000001",
		"1e9223372036854775807",
		"1e-9223372036854775808",
	} {
		for target, body := range map[string]struct{ in, want string }{
			"string": {`{"v":` + token + `}`, `{"v":"` + token + `"}`},
			"number": {`{"v":"` + token + `"}`, `{"v":` + token + `}`},
		} {
			out, err := ApplyRequest([]Op{{Kind: KindCoerce, Field: mustPath(t, "v"), CoerceTo: target}}, []byte(body.in))
			if err != nil || string(out) != body.want {
				t.Errorf("to %s, exponent %s: got %d bytes, error %v, want the %d bytes it arrived as",
					target, token[strings.Index(token, "e")+1:], len(out), err, len(body.want))
			}
		}
	}
}

// A double that JSON can write in any notation becomes the text that
// strconv.FormatFloat gives it without an exponent.
func TestCoerceKeepsTheTextOfEveryDouble(t *testing.T) {
	ops := []Op{{Kind: KindCoerce, Field: mustPath(t, "v"), CoerceTo: "string"}}
	random := rand.New(rand.NewPCG(1, 2))
	values := []float64{math.MaxFloat64, math.SmallestNonzeroFloat64, 0.1, 1e21, 1e-7, 123456.789}
	for len(values) < 2000 {
		v := math.Float64frombits(random.Uint64())
		if !math.IsNaN(v) && !math.IsInf(v, 0) {
			values = append(values, v)
		}
	}
	for _, v := range values {
		want := `{"v":"` + strconv.FormatFloat(v, 'f', -1, 64) + `"}`
		for _, format := range []byte{'e', 'f', 'g'} {
			in := `{"v":` + strconv.FormatFloat(v, format, -1, 64) + `}`
			out, err := ApplyRequest(ops, []byte(in))
			if err != nil || string(out) != want {
				t.Fatalf("%s: got %s, error %v, want %s", in, out, err, want)
			}
		}
	}
}

func TestApplyResponseSuccess(t *testing.T) {
	out, e := ApplyResponse([]Op{{Kind: "rename", From: mustPath(t, "internalId"), To: mustPath(t, "id")}},
		[]byte(`{"internalId":1}`))
	if e != nil {
		t.Fatalf("unexpected error: %v", e)
	}
	if string(out) != `{"id":1}` {
		t.Errorf("got %s", out)
	}
}

func TestOptionalizeBeforeCoerceSkips(t *testing.T) {
	out, e := ApplyRequest([]Op{
		{Kind: "optionalize", Field: mustPath(t, "n")},
		{Kind: "coerce", Field: mustPath(t, "n"), CoerceTo: "string"},
	}, []byte(`{"keep":1}`))
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"keep":1}` {
		t.Errorf("got %s", out)
	}
}

func TestNonObjectBodyWithOpsFails(t *testing.T) {
	_, e := ApplyRequest([]Op{{Kind: KindDefault, Field: mustPath(t, "a"), Value: mustDV(t, 1)}}, []byte(`[1,2]`))
	if e == nil || e.HTTPStatus() != 422 {
		t.Fatalf("array body with ops must 422, got %v", e)
	}
}

func TestRenameInsideArrayElement(t *testing.T) {
	body := []byte(`{"items":[{"old":1},{"old":2}]}`)
	ops := []Op{{Kind: KindRename, From: mustPath(t, "items[].old"), To: mustPath(t, "items[].new")}}
	out, e := ApplyRequest(ops, body)
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"items":[{"new":1},{"new":2}]}` {
		t.Errorf("got %s", out)
	}
}

func TestDefaultAutoCreatesNestedObject(t *testing.T) {
	body := []byte(`{}`)
	ops := []Op{{Kind: KindDefault, Field: mustPath(t, "meta.locale"), Value: mustDV(t, "en-US")}}
	out, e := ApplyRequest(ops, body)
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"meta":{"locale":"en-US"}}` {
		t.Errorf("got %s", out)
	}
}

func TestDefaultFailsOnNonObjectIntermediate(t *testing.T) {
	body := []byte(`{"meta":"scalar"}`)
	ops := []Op{{Kind: KindDefault, Field: mustPath(t, "meta.locale"), Value: mustDV(t, "en-US")}}
	_, e := ApplyRequest(ops, body)
	if e == nil {
		t.Fatalf("non-object intermediate is a violation; must fail")
	}
}

func TestCoerceInsideArrayElement(t *testing.T) {
	body := []byte(`{"items":[{"id":1},{"id":2}]}`)
	ops := []Op{{Kind: KindCoerce, Field: mustPath(t, "items[].id"), CoerceTo: "string"}}
	out, e := ApplyRequest(ops, body)
	if e != nil {
		t.Fatalf("err: %v", e)
	}
	if string(out) != `{"items":[{"id":"1"},{"id":"2"}]}` {
		t.Errorf("got %s", out)
	}
}

func TestOptionalizePrefixCoversChildren(t *testing.T) {
	body := []byte(`{}`)
	ops := []Op{
		{Kind: KindOptionalize, Field: mustPath(t, "data")},
		{Kind: KindRename, From: mustPath(t, "data[].x"), To: mustPath(t, "data[].y")},
	}
	out, e := ApplyRequest(ops, body)
	if e != nil {
		t.Fatalf("prefix-optionalized missing 'data' should skip: %v", e)
	}
	if string(out) != `{}` {
		t.Errorf("got %s", out)
	}
}

func TestRenameMissingFromInsideArrayFailsUnlessOptionalized(t *testing.T) {
	body := []byte(`{"items":[{"x":1},{}]}`)
	ops := []Op{{Kind: KindRename, From: mustPath(t, "items[].x"), To: mustPath(t, "items[].y")}}
	_, e := ApplyRequest(ops, body)
	if e == nil {
		t.Fatalf("mixed-presence rename must fail per-element unless prefix-optionalized")
	}
	ops = []Op{
		{Kind: KindOptionalize, Field: mustPath(t, "items")},
		{Kind: KindRename, From: mustPath(t, "items[].x"), To: mustPath(t, "items[].y")},
	}
	out, e := ApplyRequest(ops, body)
	if e != nil {
		t.Fatalf("prefix-optionalized mixed-presence should skip: %v", e)
	}
	if string(out) != `{"items":[{"y":1},{}]}` {
		t.Errorf("got %s", out)
	}
}
