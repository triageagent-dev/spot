// Package fleet is the laptop function of a spot: laptops report what they
// are made of over OTLP, the spot compares each report with the state it
// last told the core, asks a decision model about a change and tells the
// core. A laptop that reports the same state is only named as heard.
package fleet

import (
	"hash/fnv"
	"sort"
	"strconv"
	"time"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
)

// What a check-in is made of.
const (
	scopeName = "triage.computer"
	// MetricPart has one point per part of the computer: 1 when it is ready.
	MetricPart = "triage.computer.part"

	attrPart   = "part"
	attrKind   = "kind"
	attrNote   = "note"
	attrReason = "reason"
	// attrReport numbers the report a point is of, by its time: a note is
	// an attribute, so a new note is a new series, and the old one stays at
	// the receiver until it expires.
	attrReport      = "report"
	attrHost        = "host.name"
	attrNamespace   = "k8s.namespace.name"
	attrVersion     = "triage.spot.version"
	attrDescription = "triage.computer.description"
	attrBuild       = "os.version"
)

// Limits of one report; a part or a text past them is cut, not refused.
const (
	MaxParts = 64
	MaxNote  = 500
	MaxName  = 100
)

// Part is one part of a computer as it reports it.
type Part struct {
	Name  string `json:"name"`
	Kind  string `json:"kind,omitempty"`
	Ready bool   `json:"ready"`
	Note  string `json:"note,omitempty"`
}

// Report is a computer's whole state at one moment: every part it has. A
// part that is not in it is gone.
type Report struct {
	// Host is the computer's name. It is also the namespace its parts are
	// placed in, so two computers' disks are two.
	Host        string `json:"host,omitempty"`
	Description string `json:"description,omitempty"`
	// Build is the operating system's version; SpotVersion the spot's own.
	Build       string `json:"build,omitempty"`
	SpotVersion string `json:"spotVersion,omitempty"`
	Parts       []Part `json:"parts"`
	// At is when the report was made.
	At time.Time `json:"at"`
}

func attrs(kv []*commonpb.KeyValue) map[string]string {
	out := make(map[string]string, len(kv))
	for _, a := range kv {
		if a != nil {
			out[a.GetKey()] = a.GetValue().GetStringValue()
		}
	}
	return out
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// Not in the middle of a character.
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// ReportOf reads the one report an export's resource carries, false when
// the resource is not a computer's. It reads the export itself: nothing of
// it has to be kept to make the report.
func ReportOf(rm *metricspb.ResourceMetrics) (Report, bool) {
	var points []*metricspb.NumberDataPoint
	for _, sm := range rm.GetScopeMetrics() {
		for _, m := range sm.GetMetrics() {
			if m.GetName() == MetricPart {
				points = append(points, m.GetGauge().GetDataPoints()...)
			}
		}
	}
	if len(points) == 0 {
		return Report{}, false
	}
	res := attrs(rm.GetResource().GetAttributes())
	if res[attrHost] == "" {
		return Report{}, false
	}
	r := Report{Host: cut(res[attrHost], MaxName), Description: cut(res[attrDescription], MaxNote),
		Build: cut(res[attrBuild], MaxName), SpotVersion: cut(res[attrVersion], MaxName)}
	seen := map[string]bool{}
	for _, p := range points {
		a := attrs(p.GetAttributes())
		key := a[attrKind] + "/" + a[attrPart]
		if a[attrPart] == "" || seen[key] || len(r.Parts) >= MaxParts {
			continue
		}
		seen[key] = true
		if at, _ := strconv.ParseInt(a[attrReport], 10, 64); at > r.At.Unix() {
			r.At = time.Unix(at, 0)
		}
		r.Parts = append(r.Parts, Part{Name: cut(a[attrPart], MaxName), Kind: cut(a[attrKind], MaxName),
			Ready: p.GetAsInt() != 0 || p.GetAsDouble() != 0, Note: cut(a[attrNote], MaxNote)})
	}
	sort.Slice(r.Parts, func(i, j int) bool { return r.Parts[i].Name < r.Parts[j].Name })
	return r, len(r.Parts) > 0
}

// Mark names the state a report's parts are in: which parts there are and
// which are ready. Two reports with the same mark differ only in readings.
func (r Report) Mark() uint64 {
	h := fnv.New64a()
	keys := make([]string, 0, len(r.Parts))
	for _, p := range r.Parts {
		ready := "0"
		if p.Ready {
			ready = "1"
		}
		keys = append(keys, p.Kind+"/"+p.Name+"="+ready)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = h.Write([]byte(k))
		_, _ = h.Write([]byte{0})
	}
	if v := h.Sum64(); v != 0 {
		return v
	}
	return 1
}
