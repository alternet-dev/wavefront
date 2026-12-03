package bundlegen_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alternet-dev/wavefront/internal/bundle"
	"github.com/alternet-dev/wavefront/internal/bundlegen"
	"github.com/alternet-dev/wavefront/internal/bundletest"
	"github.com/alternet-dev/wavefront/internal/config"
	"github.com/alternet-dev/wavefront/internal/server"
)

func TestNegotiatedJSONUsesBundleDiscriminatorsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	if err := bundlegen.Add(writeOpenAPI(t, discriminatedUnionOpenAPI), dir, false); err != nil {
		t.Fatal(err)
	}
	b, err := bundle.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	replacement, err := bundle.Load(bundletest.Dir(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	var proxy *server.Server
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Pet map[string]string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Pet["petType"] != "dog" || request.Pet["woof"] != "bark" {
			t.Errorf("upstream pet = %v, want flat dog (JSON error %v)", request.Pet, err)
		}
		proxy.SetBundle(replacement)
		_, _ = io.WriteString(w, `{"pet":{"petType":"cat","meow":"purr"}}`)
	}))
	defer upstream.Close()
	proxy = server.New(&config.Config{
		UpstreamBaseURL: upstream.URL, ContractVersionHeader: "X-Api-Contract-Version",
		MaxBodyBytes: 1024, RequestTimeout: 2 * time.Second,
	})
	proxy.SetBundle(b)
	req := httptest.NewRequest(http.MethodPost, "/v3/pet", strings.NewReader(`{"pet":{"dog":{"woof":"bark"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Contract-Version", "2026-05-17")
	w := httptest.NewRecorder()
	proxy.DataHandler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d (%s), want 200", w.Code, w.Header().Get("X-Wavefront-Error"))
	}
	var response struct {
		Pet struct{ Cat map[string]string }
	}
	if err := json.NewDecoder(w.Body).Decode(&response); err != nil || response.Pet.Cat["meow"] != "purr" {
		t.Fatalf("response pet = %v, want wrapped cat (JSON error %v)", response.Pet, err)
	}
}
