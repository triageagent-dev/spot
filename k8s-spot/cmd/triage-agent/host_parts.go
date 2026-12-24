// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"sync"
	"time"

	"github.com/triageagent-dev/spot/k8s-spot/push"
)

// partShown is how long a part of a server stays listed after a warning
// about it.
const partShown = 24 * time.Hour

// faultyParts lists a server's hardware only when there is something to say
// about it: a part that is not ready, or one that a warning named in the last
// day. A healthy server lists its services alone.
type faultyParts struct {
	src push.AppSource
	now func() time.Time

	mu    sync.Mutex
	last  map[string]push.AppEvent
	named map[string]time.Time
	shown map[string]bool
	wake  chan struct{}
}

func newFaultyParts() *faultyParts {
	return &faultyParts{now: time.Now, last: map[string]push.AppEvent{}, named: map[string]time.Time{},
		shown: map[string]bool{}, wake: make(chan struct{}, 1)}
}

// warned is told of each warning before it is sent.
func (f *faultyParts) warned(part string) {
	f.mu.Lock()
	f.named[part] = f.now()
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// decide emits part as it is to be seen now. fresh is news about the part.
func (f *faultyParts) decide(part string, fresh bool, emit func(push.AppEvent)) {
	f.mu.Lock()
	e, known := f.last[part]
	at, named := f.named[part]
	show := known && !e.Deleted && (!e.Ready || named && f.now().Sub(at) < partShown)
	was := f.shown[part]
	f.shown[part] = show
	f.mu.Unlock()
	switch {
	case show && (fresh || !was):
		emit(e)
	case was && !show:
		emit(push.AppEvent{Name: part, Deleted: true})
	}
}

// Watch implements push.AppSource.
func (f *faultyParts) Watch(ctx context.Context, emit func(push.AppEvent)) error {
	// emit is called from two places here, and takes one at a time.
	var one sync.Mutex
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer close(done)
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-f.wake:
			}
			f.mu.Lock()
			parts := make([]string, 0, len(f.last))
			for p := range f.last {
				parts = append(parts, p)
			}
			f.mu.Unlock()
			one.Lock()
			for _, p := range parts {
				f.decide(p, false, emit)
			}
			one.Unlock()
		}
	}()
	err := f.src.Watch(ctx, func(e push.AppEvent) {
		one.Lock()
		defer one.Unlock()
		f.mu.Lock()
		f.last[e.Name] = e
		f.mu.Unlock()
		f.decide(e.Name, true, emit)
	})
	cancel()
	<-done
	return err
}
