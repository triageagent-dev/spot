// Package idtoken keeps the identity tokens the core signs for this spot.
//
// A spot holds no credential of a service outside the core. To a gateway in
// front of the model or of MCP servers it shows a short-lived token the core
// signed, which says which spot of which workspace it is. A token is asked
// for once per audience and used until shortly before its end, so a turn with
// many calls does not ask the core for one each time.
package idtoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// early is how long before its end a token is no longer handed out.
const early = 45 * time.Second

// Fetch asks the core for a token for audience; an empty audience is the
// core's first one.
type Fetch func(ctx context.Context, audience string) (string, error)

// Source hands out identity tokens by audience.
type Source struct {
	fetch Fetch
	now   func() time.Time

	mu   sync.Mutex
	held map[string]held
}

type held struct {
	token string
	until time.Time
}

// New is a Source over fetch.
func New(fetch Fetch) *Source {
	return &Source{fetch: fetch, now: time.Now, held: map[string]held{}}
}

// Token is a token for audience that is good for at least a little longer.
func (s *Source) Token(ctx context.Context, audience string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.held[audience]; ok && s.now().Before(h.until) {
		return h.token, nil
	}
	tok, err := s.fetch(ctx, audience)
	if err != nil {
		return "", err
	}
	// A token whose end cannot be read is used once and asked for again.
	if end, ok := expiry(tok); ok {
		s.held[audience] = held{token: tok, until: end.Add(-early)}
	}
	return tok, nil
}

// Fresh asks the core for a new token for audience and keeps none: for a
// reader that exchanges the token once and keeps what it gets for it.
func (s *Source) Fresh(ctx context.Context, audience string) (string, error) {
	return s.fetch(ctx, audience)
}

// expiry reads the exp claim of a signed token without verifying it: the
// reader of the token verifies it, this only says when to ask for a new one.
func expiry(tok string) (time.Time, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var c struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &c) != nil || c.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(c.Exp), 0), true
}
