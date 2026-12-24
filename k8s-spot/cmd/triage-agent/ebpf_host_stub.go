//go:build !ebpf || !linux

package main

import (
	"context"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/triageagent-dev/spot/k8s-spot/sensorstream"
)

// hostRED's fallback when the binary was built without `-tags ebpf` (or off
// linux): no RED or topology source is registered, and the host still reports
// virtual apps, USE and LOG.
func hostRED(map[string]sensorstream.RoleSource, hostOptions, func() []string) []func(context.Context) error {
	ctrl.Log.WithName("host-ebpf").Info("RED and topology are off: built without -tags ebpf")
	return nil
}
