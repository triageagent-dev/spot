package llm

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Through a gateway the request goes to the gateway's address on the Vertex AI
// path, carries the spot's own token and no API key.
func TestGeminiThroughAGateway(t *testing.T) {
	var path, auth, key string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth, key = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("x-goog-api-key")
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer s.Close()
	g, err := NewGemini(context.Background(), GeminiOptions{Auth: AuthGateway, Model: "gemini-3.5-flash-lite", BaseURL: s.URL, VertexProject: "p",
		Token: func(context.Context) (string, error) { return "spot-token", nil }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Complete(context.Background(), Request{Messages: []Message{{Role: RoleUser, Content: []Block{Text("hi")}}}}); err != nil {
		t.Fatal(err)
	}
	if want := "/v1beta1/projects/p/locations/global/publishers/google/models/gemini-3.5-flash-lite:"; !strings.HasPrefix(path, want) {
		t.Errorf("path %q, want it to start with %q", path, want)
	}
	if auth != "Bearer spot-token" || key != "" {
		t.Errorf("authorization %q, api key %q", auth, key)
	}
}
