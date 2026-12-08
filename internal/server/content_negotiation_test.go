package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundletest"
	"github.com/alternet-dev/wavefront/internal/server"
)

const pongJSON = `{"text":"pong","at":"2026-10-13T00:00:00Z"}`

func TestBodyDependentGETCodecPreventsCacheReuse(t *testing.T) {
	versions := strings.Replace(bundletest.ValidVersions, "method: POST", "method: GET", 1)
	b, err := bundle.Load(bundletest.Dir(t, versions))
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Vary", "Origin")
		_, _ = io.WriteString(w, pongJSON)
	}))
	defer upstream.Close()
	s := server.New(baseCfg(upstream.URL))
	s.SetBundle(b)
	data := s.DataHandler()
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Header.Get("Content-Length") != "" || len(r.TransferEncoding) != 0 {
			t.Errorf("want HTTP/2 without Content-Length or Transfer-Encoding, got %s, headers %v", r.Proto, r.Header)
		}
		data.ServeHTTP(w, r)
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	defer front.Close()

	for _, tc := range []struct {
		name, wantType string
		body           io.Reader
	}{
		{name: "bodyless", wantType: "application/protobuf"},
		{name: "unknown-length body", wantType: "application/json", body: io.NopCloser(strings.NewReader(`{}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, front.URL+"/v3/echo", tc.body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Contract-Version", "2024-11")
			resp, err := front.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if got := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || got != tc.wantType {
				t.Fatalf("status = %d, Content-Type = %q, want 200 and %s", resp.StatusCode, got, tc.wantType)
			}
			if got := resp.Header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store for requests that differ only by body presence", got)
			}
			if !headerValuesContainToken(resp.Header.Values("Vary"), "Origin") {
				t.Errorf("Vary = %q, want upstream Origin", resp.Header.Values("Vary"))
			}
		})
	}
}

func TestJSONRequestDefaultsToJSONResponse(t *testing.T) {
	b := loadBundle(t)
	var upstreamContentType, upstreamAccept string
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamContentType = r.Header.Get("Content-Type")
		upstreamAccept = r.Header.Get("Accept")
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Vary", "Origin")
		_, _ = io.WriteString(w, pongJSON)
	}))
	defer upstream.Close()

	cfg := baseCfg(upstream.URL)
	cfg.ContractVersionHeader = "X-Client-Version"
	cfg.ProfileHeader = "X-Client-Profile"
	cfg.TenantHeader = "X-Client-Tenant"
	cfg.CohortHeader = "X-Client-Cohort"
	s := server.New(cfg)
	s.SetBundle(b)
	front := httptest.NewServer(s.DataHandler())
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/v3/echo", strings.NewReader(`{ "n": 7, "text": "ping" }`))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set(cfg.ContractVersionHeader, "2024-11")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("response Content-Type = %q, want application/json", got)
	}
	vary := resp.Header.Values("Vary")
	for _, name := range []string{"Origin", "Accept", "Content-Type", cfg.ContractVersionHeader, cfg.ProfileHeader, cfg.TenantHeader, cfg.CohortHeader} {
		if !headerValuesContainToken(vary, name) {
			t.Errorf("Vary = %q, missing %s", vary, name)
		}
	}
	if upstreamContentType != "application/json" {
		t.Errorf("upstream Content-Type = %q, want application/json", upstreamContentType)
	}
	if upstreamAccept != "application/json" {
		t.Errorf("upstream Accept = %q, want application/json", upstreamAccept)
	}
	var requestBody map[string]any
	if err := json.Unmarshal(upstreamBody, &requestBody); err != nil {
		t.Fatalf("upstream body is not JSON: %v", err)
	}
	if got := requestBody["text"]; got != "ping" {
		t.Errorf("upstream text = %v, want ping", got)
	}
	var responseBody map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&responseBody); err != nil {
		t.Fatalf("response body is not JSON: %v", err)
	}
	if got := responseBody["text"]; got != "pong" {
		t.Errorf("response text = %v, want pong", got)
	}
}

func TestRequestAndResponseCodecsNegotiateIndependently(t *testing.T) {
	b := loadBundle(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Values("Accept"); len(got) != 1 || got[0] != "application/json" {
			t.Errorf("upstream Accept = %q, want a single application/json", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pongJSON)
	}))
	defer upstream.Close()
	s := server.New(baseCfg(upstream.URL))
	s.SetBundle(b)
	front := httptest.NewServer(s.DataHandler())
	defer front.Close()

	t.Run("protobuf request json response", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/v3/echo", strings.NewReader(string(pingBytes(t, b, "ping", 7))))
		req.Header.Set("Content-Type", "application/protobuf")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-Api-Contract-Version", "2024-11")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		if got := resp.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", got)
		}
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("response body is not JSON: %v", err)
		}
	})

	t.Run("json request protobuf response", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, front.URL+"/v3/echo", strings.NewReader(`{"text":"ping","n":7}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/protobuf")
		req.Header.Set("X-Api-Contract-Version", "2024-11")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != "application/protobuf" {
			t.Fatalf("Content-Type = %q, want application/protobuf", got)
		}
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		md, err := b.Message("acme.v1.Pong")
		if err != nil {
			t.Fatalf("resolve Pong: %v", err)
		}
		message := dynamicpb.NewMessage(md)
		if err := proto.Unmarshal(out, message); err != nil {
			t.Fatalf("response body is not protobuf Pong: %v", err)
		}
		if got := message.Get(md.Fields().ByName("text")).String(); got != "pong" {
			t.Errorf("response text = %q, want pong", got)
		}
	})
}

func TestContentNegotiationFailuresPreserveGateOrdering(t *testing.T) {
	b := loadBundle(t)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, pongJSON)
	}))
	defer upstream.Close()
	s := server.New(baseCfg(upstream.URL))
	s.SetBundle(b)
	front := httptest.NewServer(s.DataHandler())
	defer front.Close()

	cases := []struct {
		name        string
		path        string
		contentType []string
		accept      string
		wantStatus  int
		wantCode    string
	}{
		{name: "unsupported accept", path: "/v3/echo", contentType: []string{"application/json"}, accept: "text/plain", wantStatus: 406, wantCode: "not_acceptable"},
		{name: "explicitly empty accept", path: "/v3/echo", contentType: []string{"application/json"}, accept: "", wantStatus: 406, wantCode: "not_acceptable"},
		{name: "content type wins before accept", path: "/v3/echo", contentType: []string{"text/plain"}, accept: "text/plain", wantStatus: 415, wantCode: "unsupported_media_type"},
		{name: "route gate wins first", path: "/missing", contentType: []string{"text/plain"}, accept: "text/plain", wantStatus: 404, wantCode: "unknown_route"},
		{name: "repeated content type json first", path: "/v3/echo", contentType: []string{"application/json", "application/protobuf"}, accept: "application/json", wantStatus: 415, wantCode: "unsupported_media_type"},
		{name: "repeated content type protobuf first", path: "/v3/echo", contentType: []string{"application/protobuf", "application/json"}, accept: "application/json", wantStatus: 415, wantCode: "unsupported_media_type"},
		{name: "repeated identical content type", path: "/v3/echo", contentType: []string{"application/json", "application/json"}, accept: "application/json", wantStatus: 415, wantCode: "unsupported_media_type"},
		{name: "combined content types", path: "/v3/echo", contentType: []string{"application/json, application/protobuf"}, accept: "application/json", wantStatus: 415, wantCode: "unsupported_media_type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, front.URL+tc.path, strings.NewReader(`{"text":"ping","n":7}`))
			for _, value := range tc.contentType {
				req.Header.Add("Content-Type", value)
			}
			req.Header.Set("Accept", tc.accept)
			req.Header.Set("X-Api-Contract-Version", "2024-11")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if got := resp.Header.Get("X-Wavefront-Error"); got != tc.wantCode {
				t.Errorf("X-Wavefront-Error = %q, want %q", got, tc.wantCode)
			}
			if got := resp.Header.Get("Content-Type"); got != "application/protobuf" {
				t.Errorf("Content-Type = %q, want fixed protobuf error envelope", got)
			}
			if tc.wantCode == "not_acceptable" && !headerValuesContainToken(resp.Header.Values("Vary"), "Accept") {
				t.Errorf("Vary = %q, want Accept", resp.Header.Values("Vary"))
			}
			if tc.wantCode == "unsupported_media_type" {
				if got := resp.Header.Values("Vary"); !headerValuesContainToken(got, "Accept") {
					t.Errorf("Vary = %q, want Accept", got)
				}
				if got := resp.Header.Values("Vary"); !headerValuesContainToken(got, "Content-Type") {
					t.Errorf("Vary = %q, want Content-Type", got)
				}
			}
		})
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Errorf("upstream calls = %d, want 0 for pre-upstream negotiation failures", got)
	}
}

func headerValuesContainToken(values []string, want string) bool {
	for _, value := range values {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), want) {
				return true
			}
		}
	}
	return false
}
