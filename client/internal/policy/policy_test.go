package policy

import (
	"slices"
	"testing"
)

func TestTheStricterRuleWins(t *testing.T) {
	p := Merge(Policy{Processing: "cloud", Models: []string{"a", "b"}, RetentionDays: 90, MinimumVersion: "1.9"},
		Policy{Processing: "local", Models: []string{"b"}, RetentionDays: 30, RequireNotice: true, MinimumVersion: "1.10"})
	if p.Processing != "local" || !p.RequireNotice || p.RetentionDays != 30 || p.MinimumVersion != "1.10" || p.AllowsModel("a") || !p.AllowsModel("b") {
		t.Errorf("%+v", p)
	}
	if p := Merge(Policy{Models: []string{"a"}}, Policy{Models: []string{"b"}}); p.AllowsModel("a") || p.AllowsModel("b") {
		t.Error("disjoint lists allow something")
	}
	if p := Merge(Policy{RetentionDays: 30}, Policy{}); p.RetentionDays != 30 {
		t.Error("an absent rule relaxed the other")
	}
}

func TestParse(t *testing.T) {
	p := parse(map[string]any{"processing": "local", "disable_sync": 1.0, "require_notice": "true", "retention_days": "30", "models": "x, y"})
	if p.Processing != "local" || !p.DisableSync || !p.RequireNotice || p.RetentionDays != 30 || !slices.Equal(p.Models, []string{"x", "y"}) {
		t.Errorf("%+v", p)
	}
}

func TestExternal(t *testing.T) {
	p := Policy{OwnDomains: "acme.it, acme.com"}
	if p.External("a@acme.eu", []string{"b@acme.com", "c@ACME.eu", ""}) || !p.External("a@acme.it", []string{"x@example.com"}) {
		t.Error("wrong")
	}
}
