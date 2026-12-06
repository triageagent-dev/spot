package idtoken

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync/atomic"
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

// A slow answer for one audience holds up nobody who wants another's token;
// those who want the same one share the one request, and a waiter's own
// context ends its wait.
func TestASlowAudienceHoldsUpNoOther(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	var slowAsked atomic.Int32
	s := New(func(_ context.Context, aud string) (string, error) {
		if aud == "slow" {
			slowAsked.Add(1)
			started <- struct{}{}
			<-release
		}
		return tokenEnding(now.Add(5*time.Minute)) + aud, nil
	})
	s.now = func() time.Time { return now }

	first := make(chan string, 1)
	go func() { tok, _ := s.Token(context.Background(), "slow"); first <- tok }()
	<-started

	// another audience answers while the slow one is still asked for
	got := make(chan error, 1)
	go func() { _, err := s.Token(context.Background(), "fast"); got <- err }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a token for another audience waited for the slow one")
	}

	// a second caller for the slow audience gives up with its own context
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan error, 1)
	go func() { _, err := s.Token(ctx, "slow"); gaveUp <- err }()
	cancel()
	select {
	case err := <-gaveUp:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("the waiter that gave up: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a waiter did not end with its context")
	}

	// a third shares the request under way
	shared := make(chan string, 1)
	go func() { tok, _ := s.Token(context.Background(), "slow"); shared <- tok }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	a, b := <-first, <-shared
	if a == "" || a != b {
		t.Fatalf("tokens %q and %q", a, b)
	}
	if n := slowAsked.Load(); n != 1 {
		t.Fatalf("the core was asked %d times for one audience", n)
	}
}

// A token a service refused is not handed out again; the others are kept.
func TestARefusedTokenIsForgotten(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	n := 0
	s := New(func(_ context.Context, aud string) (string, error) {
		n++
		return tokenEnding(now.Add(5*time.Minute)) + fmt.Sprintf("%s%d", aud, n), nil
	})
	s.now = func() time.Time { return now }
	ctx := context.Background()
	gw, _ := s.Token(ctx, "gw")
	model, _ := s.Token(ctx, "model")
	s.Forget(gw)
	s.Forget("")
	if again, _ := s.Token(ctx, "gw"); again == gw {
		t.Fatal("the refused token was handed out again")
	}
	if again, _ := s.Token(ctx, "model"); again != model {
		t.Fatal("a token nobody refused was dropped")
	}
	s.Reset()
	if again, _ := s.Token(ctx, "model"); again == model {
		t.Fatal("a token was kept across a reset")
	}
}
