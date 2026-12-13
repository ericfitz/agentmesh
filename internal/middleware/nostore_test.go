package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The header is set before the handler runs, so every kind of answer carries
// it: a normal one, an error written by the handler, and a handler that
// writes nothing.
func TestNoStore(t *testing.T) {
	seen := ""
	for name, inner := range map[string]http.HandlerFunc{
		"ok":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) },
		"error": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusTeapot) },
		"empty": func(http.ResponseWriter, *http.Request) {},
		"sees-it-set-already": func(w http.ResponseWriter, _ *http.Request) {
			seen = w.Header().Get("Cache-Control")
		},
	} {
		rec := httptest.NewRecorder()
		NoStore(inner).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		if got := rec.Result().Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", name, got)
		}
	}
	if seen != "no-store" {
		t.Errorf("the handler saw Cache-Control %q before it ran, want no-store", seen)
	}
}
