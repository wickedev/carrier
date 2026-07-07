package webui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// The suite runs against whatever dist is embedded — the committed
// placeholder or a real SPA build — so it asserts on the SPA-fallback
// contract, not on specific bundle contents.
func TestHandlerServesIndexAtRoot(t *testing.T) {
	rec := get(t, Handler(), "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("GET / content-type = %q, want text/html", ct)
	}
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("index.html Cache-Control = %q, want no-cache", rec.Header().Get("Cache-Control"))
	}
}

func TestHandlerFallsBackToIndexForSPARoutes(t *testing.T) {
	h := Handler()
	index := get(t, h, "/").Body.String()
	for _, p := range []string{"/login", "/projects/proj_1/sessions/sess_1", "/nope.js"} {
		rec := get(t, h, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200 (SPA fallback)", p, rec.Code)
		}
		if rec.Body.String() != index {
			t.Fatalf("GET %s did not serve index.html", p)
		}
	}
}

func TestHandlerRejectsNonGET(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader("x")))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST / = %d, want 405", rec.Code)
	}
}
