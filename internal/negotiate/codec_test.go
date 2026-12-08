package negotiate

import (
	"strings"
	"testing"

	"github.com/alternet-dev/wavefront/internal/adapter"
)

func TestRequestCodecUsesContentTypeOnlyWhenBodyIsPresent(t *testing.T) {
	r := NewResolver(nil)
	cases := []struct {
		name        string
		contentType []string
		hasBody     bool
		want        string
		ok          bool
	}{
		{name: "protobuf", contentType: []string{"application/protobuf"}, hasBody: true, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "protobuf parameters", contentType: []string{"APPLICATION/PROTOBUF; charset=binary"}, hasBody: true, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "json", contentType: []string{"application/json; charset=utf-8"}, hasBody: true, want: adapter.MediaTypeJSON, ok: true},
		{name: "missing with body", hasBody: true, ok: false},
		{name: "unsupported with body", contentType: []string{"text/plain"}, hasBody: true, ok: false},
		{name: "bodyless defaults protobuf", contentType: []string{"text/plain"}, hasBody: false, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "bodyless with duplicate fields", contentType: []string{"application/json", "application/protobuf"}, want: adapter.MediaTypeProtobuf, ok: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := r.RequestCodec(tc.contentType, tc.hasBody)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Errorf("media type = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResponseCodecHonorsAcceptWeightsSpecificityAndFallback(t *testing.T) {
	r := NewResolver(nil)
	protoCodec := adapter.MediaTypeProtobuf
	jsonCodec := adapter.MediaTypeJSON
	cases := []struct {
		name     string
		accept   []string
		fallback string
		want     string
		ok       bool
	}{
		{name: "absent follows protobuf request", fallback: protoCodec, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "absent follows json request", fallback: jsonCodec, want: adapter.MediaTypeJSON, ok: true},
		{name: "present but empty", accept: []string{""}, fallback: jsonCodec},
		{name: "empty elements around valid range", accept: []string{"", ", \t, application/json, ,"}, fallback: protoCodec, want: jsonCodec, ok: true},
		{name: "exact json", accept: []string{"application/json"}, fallback: protoCodec, want: adapter.MediaTypeJSON, ok: true},
		{name: "exact protobuf", accept: []string{"application/protobuf"}, fallback: jsonCodec, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "quality prefers json", accept: []string{"application/protobuf;q=0.2, application/json;q=0.8"}, fallback: protoCodec, want: adapter.MediaTypeJSON, ok: true},
		{name: "multiple header lines", accept: []string{"application/json;q=0.4", "application/protobuf;q=0.9"}, fallback: jsonCodec, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "wildcard tie follows request", accept: []string{"*/*"}, fallback: jsonCodec, want: adapter.MediaTypeJSON, ok: true},
		{name: "type wildcard tie follows request", accept: []string{"application/*"}, fallback: protoCodec, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "specific exclusion overrides wildcard", accept: []string{"application/json;q=0, */*;q=1"}, fallback: jsonCodec, want: adapter.MediaTypeProtobuf, ok: true},
		{name: "highest weight at same specificity", accept: []string{"application/json;q=0.8,application/protobuf;q=0.7", "application/json;q=0.1"}, fallback: protoCodec, want: jsonCodec, ok: true},
		{name: "comma inside parameter", accept: []string{`text/plain;note="a,application/json,b"`}, fallback: protoCodec},
		{name: "escaped quote followed by comma", accept: []string{`text/plain;note="a\",application/json,b", application/protobuf`}, fallback: jsonCodec, want: protoCodec, ok: true},
		{name: "escaped backslash before closing quote", accept: []string{`text/plain;note="a\\", application/json`}, fallback: protoCodec, want: jsonCodec, ok: true},
		{name: "quoted parameter across field lines", accept: []string{`text/plain;note="a`, "application/json", `b", application/protobuf`}, fallback: jsonCodec, want: protoCodec, ok: true},
		{name: "unsupported", accept: []string{"text/plain"}, fallback: protoCodec, ok: false},
		{name: "all supported excluded", accept: []string{"application/json;q=0, application/protobuf;q=0"}, fallback: protoCodec, ok: false},
		{name: "invalid nan quality", accept: []string{"application/json;q=NaN"}, fallback: protoCodec, ok: false},
		{name: "malformed", accept: []string{"not a media range"}, fallback: protoCodec, ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := r.ResponseCodec(tc.accept, tc.fallback)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if ok && got != tc.want {
				t.Errorf("media type = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResponseCodecQualityValues(t *testing.T) {
	r := NewResolver(nil)
	for _, q := range []string{"0.001", "0.01", "0.1", "1", "1.", "1.000"} {
		t.Run("positive/"+q, func(t *testing.T) {
			got, ok := r.ResponseCodec([]string{"application/json; Q=" + q}, adapter.MediaTypeProtobuf)
			if !ok || got != adapter.MediaTypeJSON {
				t.Errorf("quality %q selected %q, want JSON", q, got)
			}
		})
	}
	for _, q := range []string{"0", "0.", "0.000", "1e0", "0.9999", "1.0000", ".9", "+1", "1.001", `"1"`} {
		t.Run("zero or invalid/"+q, func(t *testing.T) {
			got, ok := r.ResponseCodec([]string{"application/json;q=" + q + ", application/protobuf;q=0.001"}, adapter.MediaTypeJSON)
			if !ok || got != adapter.MediaTypeProtobuf {
				t.Errorf("quality %q selected %q, want protobuf", q, got)
			}
		})
	}
}

func BenchmarkResponseCodec(b *testing.B) {
	r := NewResolver(nil)
	for _, tc := range []struct{ name, value string }{
		{"one range", "application/json"},
		{"empty elements", strings.Repeat(",", 128) + "application/json"},
		{"repeated ranges", strings.Repeat("application/json,", 128) + "application/json"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			values := []string{tc.value}
			b.ReportAllocs()
			for b.Loop() {
				r.ResponseCodec(values, adapter.MediaTypeProtobuf)
			}
		})
	}
}
