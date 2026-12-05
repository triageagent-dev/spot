package idtoken

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"testing"
	"time"
)

func tokenEnding(at time.Time) string {
	body := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, at.Unix())))
	return "h." + body + ".s"
}

func TestATokenIsAskedForOncePerAudienceUntilItNearsItsEnd(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	asked := map[string]int{}
	s := New(func(_ context.Context, aud string) (string, error) {
		asked[aud]++
		return tokenEnding(now.Add(5*time.Minute)) + aud, nil
	})
	s.now = func() time.Time { return now }
	for i := 0; i < 3; i++ {
		if _, err := s.Token(context.Background(), "gw"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Token(context.Background(), "model"); err != nil {
		t.Fatal(err)
	}
	if asked["gw"] != 1 || asked["model"] != 1 {
		t.Fatalf("asked = %v", asked)
	}
	now = now.Add(5*time.Minute - early + time.Second)
	if _, err := s.Token(context.Background(), "gw"); err != nil || asked["gw"] != 2 {
		t.Fatalf("near its end a token is asked for again: asked=%v err=%v", asked, err)
	}
}

func TestATokenWithNoReadableEndIsNotKept(t *testing.T) {
	n := 0
	s := New(func(context.Context, string) (string, error) { n++; return "opaque", nil })
	_, _ = s.Token(context.Background(), "")
	_, _ = s.Token(context.Background(), "")
	if n != 2 {
		t.Fatalf("asked %d times", n)
	}
	bad := New(func(context.Context, string) (string, error) { return "", errors.New("no") })
	if _, err := bad.Token(context.Background(), ""); err == nil {
		t.Fatal("a refused token was handed out")
	}
}
