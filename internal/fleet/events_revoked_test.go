package fleet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The list of revoked laptops is read from the intake; a core from before
// the route (404, or 405 from the path it has) is told apart from a failure.
func TestEvents_RevokedReadsTheListOrSaysTheCoreHasNone(t *testing.T) {
	code, body := http.StatusOK, `{"revoked":["lap-1"]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/events/devices/revoked" || r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	e := &Events{URL: srv.URL + "/events/laptops/", Bearer: "tok", Client: srv.Client()}
	got, err := e.Revoked(context.Background())
	if err != nil || len(got) != 1 || got[0] != "lap-1" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, c := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		code = c
		if _, err := e.Revoked(context.Background()); !errors.Is(err, ErrNoRevokedList) {
			t.Fatalf("%d: %v, want ErrNoRevokedList", c, err)
		}
	}
	code = http.StatusServiceUnavailable
	if _, err := e.Revoked(context.Background()); err == nil || errors.Is(err, ErrNoRevokedList) {
		t.Fatalf("a failing core was read as a core with no list: %v", err)
	}
	code, body = http.StatusOK, `{}`
	if _, err := e.Revoked(context.Background()); err == nil {
		t.Fatal("an answer with no list was read as an empty list")
	}
}
