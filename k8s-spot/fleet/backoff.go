// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package fleet

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

// How long a computer waits before it asks the core again. The core allows an
// address only so many refused requests, and the computers of an office share
// one address.
const (
	// refusedWait follows a refusal: asking again with the same key or
	// certificate gets the same answer.
	refusedWait = 6 * time.Hour
	// firstWait and longestWait bound the growing wait after any other
	// failure.
	firstWait   = 30 * time.Second
	longestWait = 30 * time.Minute
	// longestAsked bounds the wait a Retry-After header asks for.
	longestAsked = 24 * time.Hour
)

// errUntrustedCore says the answer is not from the CA that was given.
var errUntrustedCore = errors.New("the answer is not from the core's CA")

// coreError is the core's answer to a device request it did not serve.
type coreError struct {
	status     int
	why        string
	retryAfter time.Duration
}

func (c *coreError) Error() string { return fmt.Sprintf("the core answered %d: %s", c.status, c.why) }

func refused(err error) bool {
	var c *coreError
	if errors.As(err, &c) {
		return c.status == http.StatusUnauthorized || c.status == http.StatusForbidden
	}
	return errors.Is(err, errUntrustedCore)
}

// retryAfterOf reads a Retry-After header: seconds or a date.
func retryAfterOf(v string, now time.Time) time.Duration {
	var d time.Duration
	if n, err := strconv.Atoi(v); err == nil {
		d = time.Duration(min(n, int(longestAsked/time.Second))) * time.Second
	} else if at, err := http.ParseTime(v); err == nil {
		d = at.Sub(now)
	}
	return max(0, min(d, longestAsked))
}

// backoff is when a request to the core may be made again. It goes by the
// wall clock: the monotonic one stands still while a laptop sleeps.
type backoff struct {
	next  time.Time
	delay time.Duration
	// wait is how long next was set ahead.
	wait time.Duration
	// stopped says no time makes the request worth repeating.
	stopped bool
	why     error
}

// clockSlack is how far the clock may be set back before a wait is dropped.
const clockSlack = time.Minute

// set puts next that long after now.
func (b *backoff) set(now time.Time, wait time.Duration) {
	b.next, b.wait = now.Round(0).Add(wait), wait
}

// ready says whether the wait is over. One that ends further ahead than it
// was set says the clock was set back, and is over too.
func (b *backoff) ready(now time.Time) bool {
	if b.stopped {
		return false
	}
	now = now.Round(0)
	return !now.Before(b.next) || b.next.Sub(now) > b.wait+clockSlack
}

// failed sets the wait after err: hours after a refusal, else twice the last
// wait, never less than the core asked for. A random part keeps the
// computers of a fleet from asking at once.
func (b *backoff) failed(now time.Time, err error) {
	wait := refusedWait
	if !refused(err) {
		b.delay = min(max(2*b.delay, firstWait), longestWait)
		wait = b.delay
		var c *coreError
		if errors.As(err, &c) {
			wait = max(wait, c.retryAfter)
		}
	}
	b.why = err
	b.set(now, wait+rand.N(wait/5+1))
}

// renewLimit is the longest wait after a renewal that failed for a
// certificate good until end: a quarter of what is left of it, so that more
// tries come before it runs out.
func renewLimit(end, now time.Time) (time.Duration, bool) {
	left := end.Sub(now.Round(0))
	if left <= 0 {
		return 0, false
	}
	return min(refusedWait, max(left/4, renewRetry)), true
}

// deviceName is the form of a name the core signs a certificate for.
var deviceName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

func validDeviceName(name string) bool { return len(name) <= 253 && deviceName.MatchString(name) }

var fingerprintForm = regexp.MustCompile(`^(?i)sha256:[0-9a-f]{64}$`)

// caFingerprint is the value the core shows for its CA: "SHA256:<hex>" of the
// key's DER public key info.
func caFingerprint(ca *x509.Certificate) string {
	sum := sha256.Sum256(ca.RawSubjectPublicKeyInfo)
	return "SHA256:" + hex.EncodeToString(sum[:])
}
