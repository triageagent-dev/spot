package fleet

import (
	"context"
	"testing"
)

func TestRules_JudgeWithNoModel(t *testing.T) {
	var r Rules
	v, _ := r.Decide(context.Background(), nil, Report{Parts: []Part{{Name: "cpu", Kind: "CPU", Ready: true}, {Name: "disk0", Kind: "volume", Note: "1 GB free"}}})
	if !v.Attention || v.Reason != "storage" || v.Model != "rules" {
		t.Fatalf("a full disk: got %+v", v)
	}
	v, _ = r.Decide(context.Background(), nil, Report{Parts: []Part{{Name: "cpu", Kind: "CPU", Ready: true}}})
	if v.Attention || v.Reason != "" {
		t.Fatalf("all ready: got %+v", v)
	}
	v, _ = r.Decide(context.Background(), nil, Report{Parts: []Part{{Name: "fan", Kind: "Thermal"}}})
	if v.Reason != "hardware" {
		t.Fatalf("an unnamed part is hardware: got %+v", v)
	}
	v, _ = r.Foresee(context.Background(), "lap", "", Warning{Part: "C:", Kind: "Volume", Reason: "VolumeFillingUp", Message: "under 5 GB in about 13 days"})
	if !v.Attention || v.Reason != "storage" {
		t.Fatalf("a warning: got %+v", v)
	}
	var _ Foreseer = Rules{}
}
