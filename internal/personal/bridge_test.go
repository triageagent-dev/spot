package personal

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestBridge(t *testing.T) {
	first := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(b), "slow"):
			<-first // answered only when the call after it was
			_, _ = io.WriteString(w, `{"id":2}`)
		case strings.Contains(string(b), "fast"):
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message\ndata: {\"id\":3}\n\n")
			close(first)
		case strings.Contains(string(b), `"initialize"`):
			_, _ = io.WriteString(w, "{\n\"id\":1}\n")
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer srv.Close()
	var out strings.Builder
	in := `{"id":1,"method":"initialize"}` + "\n" + `{"method":"notifications/initialized"}` + "\n" + `{"id":2,"method":"tools/call","params":"slow"}` + "\n" + `{"id":3,"method":"tools/call","params":"fast"}` + "\n"
	if err := Bridge(srv.URL, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSpace(out.String()), "\n")
	slices.Sort(got)
	if !slices.Equal(got, []string{`{"id":1}`, `{"id":2}`, `{"id":3}`}) {
		t.Errorf("got %q", got)
	}
}
