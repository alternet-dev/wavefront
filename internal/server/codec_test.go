package server

import (
	"net/http"
	"testing"
)

func TestAddVaryMergesTokensAndHonorsWildcard(t *testing.T) {
	h := http.Header{"Vary": {"Origin, Accept-Encoding"}}
	addVary(h, "Accept", "origin")
	if got := h.Get("Vary"); got != "Origin, Accept-Encoding, Accept" {
		t.Errorf("Vary = %q, want merged and deduplicated tokens", got)
	}
	addVary(h, "*")
	if got := h.Get("Vary"); got != "*" {
		t.Errorf("Vary = %q after wildcard, want *", got)
	}
}
