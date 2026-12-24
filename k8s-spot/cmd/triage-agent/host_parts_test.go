// Copyright 2026 Denys Vasyliev.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/triageagent-dev/spot/k8s-spot/hosthealth"
	"github.com/triageagent-dev/spot/k8s-spot/hostunits"
	"github.com/triageagent-dev/spot/k8s-spot/push"
	"github.com/triageagent-dev/spot/k8s-spot/servicetable"
)

func TestFaultyParts(t *testing.T) {
	f := newFaultyParts()
	now := time.Unix(1_800_000_000, 0)
	f.now = func() time.Time { return now }
	seen := map[string]push.AppEvent{}
	emit := func(e push.AppEvent) {
		if e.Deleted {
			delete(seen, e.Name)
			return
		}
		seen[e.Name] = e
	}
	put := func(e push.AppEvent) { f.last[e.Name] = e; f.decide(e.Name, true, emit) }

	put(push.AppEvent{Name: "cpu", Ready: true})
	put(push.AppEvent{Name: "disk0", Ready: true})
	if len(seen) != 0 {
		t.Fatalf("healthy parts are listed: %v", seen)
	}
	put(push.AppEvent{Name: "disk0", Note: "failing"})
	if e, ok := seen["disk0"]; !ok || e.Ready {
		t.Fatal("a failing disk is not listed")
	}
	put(push.AppEvent{Name: "disk0", Ready: true})
	if len(seen) != 0 {
		t.Fatal("a disk that is well again stays listed")
	}
	f.warned("cpu")
	f.decide("cpu", false, emit)
	if _, ok := seen["cpu"]; !ok {
		t.Fatal("a part a warning named is not listed")
	}
	now = now.Add(partShown + time.Minute)
	f.decide("cpu", false, emit)
	if len(seen) != 0 {
		t.Fatal("the part stays listed after a day")
	}
}

// serverApps runs a Windows-like computer and returns the applications it has
// once want is among them.
func serverApps(t *testing.T, change func(*hostOptions), want string) map[string]bool {
	t.Helper()
	table := servicetable.NewTable(func(context.Context) ([]servicetable.Service, error) {
		return []servicetable.Service{
			{Name: "W3SVC", State: 4, AutoStart: true, PID: 10},
			{Name: "RpcSs", State: 4, AutoStart: true, PID: 11},
			{Name: "Marked", State: 4, PID: 12, Mark: "true"},
		}, nil
	}).OptIn()
	o := windowsLikeOptions(t)
	o.units, o.logMetrics = nil, false
	o.platform.services = func(context.Context) (hostunits.Bus, error) { return table, nil }
	o.platform.server = table.Server
	change(&o)
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	rt, err := buildHost(o, logr.Discard())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, run := range rt.runnables {
		go func() { _ = run(ctx) }()
	}
	names := map[string]bool{}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		names = map[string]bool{}
		for _, a := range rt.pusher.Apps() {
			names[a.Name] = true
		}
		if names[want] {
			time.Sleep(300 * time.Millisecond) // what should not come would be here by now
			for _, a := range rt.pusher.Apps() {
				names[a.Name] = true
			}
			return names
		}
	}
	t.Fatalf("no %s among %v", want, names)
	return nil
}

func TestAServerListsItsServices(t *testing.T) {
	healthy := func(context.Context) (hosthealth.Snapshot, error) { return hosthealth.Snapshot{}, nil }
	join := func(o *hostOptions) {
		o.standalone, o.endpoint, o.allowPlaintext = false, "wss://127.0.0.1:1/events/ws", false
		o.tenant, o.joinCAFingerprint = "t1", "SHA256:"+strings.Repeat("ab", 32)
		o.platform.health.collect = healthy
	}
	got := serverApps(t, join, "w3svc")
	if !got["marked"] || got["rpcss"] || got["cpu"] || got["memory"] || got["system"] || got["health-check"] {
		t.Errorf("a server lists %v, want w3svc and marked only", got)
	}
	// A volume that is almost full is named by a warning, so it is listed.
	got = serverApps(t, func(o *hostOptions) {
		full := o.platform.health.collect
		join(o)
		o.platform.health.collect = full
	}, "volume-c")
	if got["cpu"] {
		t.Errorf("healthy parts beside the full volume: %v", got)
	}
	// On its own the computer is watched by mark, with its parts.
	got = serverApps(t, func(o *hostOptions) { o.platform.health.collect = healthy }, "system")
	if got["w3svc"] || !got["marked"] {
		t.Errorf("without a core the marks decide: %v", got)
	}
}
