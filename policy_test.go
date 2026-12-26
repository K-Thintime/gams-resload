package main

import (
	"testing"
	"time"
)

func mustLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load tz: %v", err)
	}
	return loc
}

func TestEvaluateDefaultPlan(t *testing.T) {
	loc := mustLoc(t)
	p := DefaultPlan()
	// 2026-12-21 is a Monday
	cases := []struct {
		name  string
		at    time.Time
		label string
		cpu   Band
		mem   Band
	}{
		{"工作日 07:59 非高峰", time.Date(2026, 12, 21, 7, 59, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"工作日 08:00 高峰起点", time.Date(2026, 12, 21, 8, 0, 0, 0, loc), "工作日 08:00-20:00", Band{60, 70}, Band{60, 70}},
		{"工作日 13:30 高峰", time.Date(2026, 12, 21, 13, 30, 0, 0, loc), "工作日 08:00-20:00", Band{60, 70}, Band{60, 70}},
		{"工作日 19:59 高峰", time.Date(2026, 12, 21, 19, 59, 0, 0, loc), "工作日 08:00-20:00", Band{60, 70}, Band{60, 70}},
		{"工作日 20:00 高峰结束", time.Date(2026, 12, 21, 20, 0, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"工作日 23:00 夜间", time.Date(2026, 12, 21, 23, 0, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"周六 10:00 周末", time.Date(2026, 12, 26, 10, 0, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"周日 15:00 周末", time.Date(2026, 12, 27, 15, 0, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"周五 20:00 之后", time.Date(2026, 12, 25, 20, 0, 0, 0, loc), "默认时段", Band{40, 50}, Band{40, 50}},
		{"周五 08:00 高峰", time.Date(2026, 12, 25, 8, 0, 0, 0, loc), "工作日 08:00-20:00", Band{60, 70}, Band{60, 70}},
	}
	for _, c := range cases {
		ev := Evaluate(p, c.at)
		if ev.Label != c.label || ev.CPU != c.cpu || ev.Mem != c.mem {
			t.Errorf("%s: got %+v, want label=%q cpu=%v mem=%v", c.name, ev, c.label, c.cpu, c.mem)
		}
	}
}

func TestEvaluateOvernightRuleAndFirstMatch(t *testing.T) {
	loc := mustLoc(t)
	p := Plan{
		Default: Bands{CPU: Band{10, 20}, Mem: Band{10, 20}},
		Rules: []Rule{
			{Days: []int{5}, Start: "22:00", End: "06:00", CPU: Band{70, 80}, Mem: Band{70, 80}}, // 周五 22:00 → 周六 06:00
			{Days: []int{2, 3}, Start: "09:00", End: "12:00", CPU: Band{30, 35}, Mem: Band{30, 35}},
			{Days: []int{2}, Start: "09:00", End: "12:00", CPU: Band{50, 55}, Mem: Band{50, 55}}, // 永不命中（前一条优先）
		},
	}
	// Friday 2026-12-25 23:00 → matches rule 1
	if ev := Evaluate(p, time.Date(2026, 12, 25, 23, 0, 0, 0, loc)); ev.Index != 0 {
		t.Errorf("Fri 23:00 should match rule 0, got %+v", ev)
	}
	// Saturday 2026-12-26 02:00 → still rule 1 (spill-over from Friday)
	if ev := Evaluate(p, time.Date(2026, 12, 26, 2, 0, 0, 0, loc)); ev.Index != 0 || ev.CPU != (Band{70, 80}) {
		t.Errorf("Sat 02:00 should match overnight rule 0, got %+v", ev)
	}
	// Saturday 06:00 → over
	if ev := Evaluate(p, time.Date(2026, 12, 26, 6, 0, 0, 0, loc)); ev.Index != -1 {
		t.Errorf("Sat 06:00 should be default, got %+v", ev)
	}
	// Saturday 02:00 belongs to Friday, rule day is Friday; Tuesday 02:00 must not match
	if ev := Evaluate(p, time.Date(2026, 12, 22, 2, 0, 0, 0, loc)); ev.Index != -1 {
		t.Errorf("Tue 02:00 should be default, got %+v", ev)
	}
	// Tuesday 2026-12-22 09:30 → rule 1 (index 1, first match wins)
	if ev := Evaluate(p, time.Date(2026, 12, 22, 10, 30, 0, 0, loc)); ev.Index != 1 || ev.CPU != (Band{30, 35}) {
		t.Errorf("Tue 10:30 should match rule 1, got %+v", ev)
	}
	if ev := Evaluate(p, time.Date(2026, 12, 22, 10, 30, 0, 0, loc)); ev.Label != "周二、周三 09:00-12:00" {
		t.Errorf("unexpected label %q", ev.Label)
	}
}

func TestDefaultPlanValid(t *testing.T) {
	p := DefaultPlan()
	NormalizePlan(&p)
	if err := ValidatePlan(&p); err != nil {
		t.Fatalf("default plan should be valid: %v", err)
	}
}

func TestValidatePlanErrors(t *testing.T) {
	bad := []Plan{
		{Default: Bands{CPU: Band{60, 50}, Mem: Band{40, 50}}},                                                                // min > max
		{Default: Bands{CPU: Band{40, 99}, Mem: Band{40, 50}}},                                                                // > 95
		{Default: Bands{CPU: Band{-1, 50}, Mem: Band{40, 50}}},                                                                // < 0
		{Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}}, Rules: []Rule{{Start: "08:00", End: "20:00"}}},                 // no days
		{Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}}, Rules: []Rule{{Days: []int{9}, Start: "08:00", End: "20:00"}}}, // bad day
		{Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}}, Rules: []Rule{{Days: []int{1}, Start: "8:0", End: "20:00"}}},   // bad time
		{Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}}, Rules: []Rule{{Days: []int{1}, Start: "08:00", End: "08:00"}}}, // empty window
		{Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}}, Rules: []Rule{{Days: []int{1}, Start: "08:00", End: "20:00", CPU: Band{80, 70}}}},
	}
	for i, p := range bad {
		if err := ValidatePlan(&p); err == nil {
			t.Errorf("case %d should be invalid", i)
		}
	}
}

func TestNormalizePlan(t *testing.T) {
	p := Plan{
		Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}},
		Rules:   []Rule{{Days: []int{5, 1, 5, 3}, Start: "8:00", End: "20:30", CPU: Band{60, 70}, Mem: Band{60, 70}}},
	}
	NormalizePlan(&p)
	r := p.Rules[0]
	if len(r.Days) != 3 || r.Days[0] != 1 || r.Days[1] != 3 || r.Days[2] != 5 {
		t.Errorf("days not normalised: %v", r.Days)
	}
	if r.Start != "08:00" || r.End != "20:30" {
		t.Errorf("times not normalised: %s %s", r.Start, r.End)
	}
	if err := ValidatePlan(&p); err != nil {
		t.Errorf("normalised plan should be valid: %v", err)
	}
}

func TestDaysLabel(t *testing.T) {
	cases := map[string][]int{
		"每天":    {1, 2, 3, 4, 5, 6, 7},
		"工作日":   {1, 2, 3, 4, 5},
		"周末":    {6, 7},
		"周一、周三": {1, 3},
	}
	for want, days := range cases {
		if got := DaysLabel(days); got != want {
			t.Errorf("DaysLabel(%v)=%q, want %q", days, got, want)
		}
	}
}

func TestDirectiveResolution(t *testing.T) {
	s, err := newServer("", "Asia/Shanghai", "")
	if err != nil {
		t.Fatal(err)
	}
	loc := mustLoc(t)
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, loc) // Monday 10:00 → peak

	d := s.directiveLocked("n1", at)
	if d.Mode != directiveBands || d.CPU != (Band{60, 70}) || d.Policy != policyFollow {
		t.Fatalf("follow at peak: %+v", d)
	}
	// manual override
	s.nodePolicies["n1"] = NodePolicy{Mode: policyManual, CPU: Band{20, 25}, Mem: Band{30, 35}}
	d = s.directiveLocked("n1", at)
	if d.Policy != policyManual || d.CPU != (Band{20, 25}) || d.Mem != (Band{30, 35}) {
		t.Fatalf("manual: %+v", d)
	}
	// off beats plan
	s.nodePolicies["n1"] = NodePolicy{Mode: policyOff}
	if d = s.directiveLocked("n1", at); d.Mode != directiveOff {
		t.Fatalf("off: %+v", d)
	}
	// master switch off beats everything
	s.nodePolicies["n1"] = NodePolicy{Mode: policyFollow}
	s.master = false
	if d = s.directiveLocked("n1", at); d.Mode != directiveOff || d.Policy != "master-off" {
		t.Fatalf("master off: %+v", d)
	}
}

func TestBandTargetWithinBand(t *testing.T) {
	b := Band{60, 70}
	for i := 0; i < 1000; i++ {
		v := bandTarget(b, 0.30, 0.70) * 100
		if v < 63-1e-9 || v > 67+1e-9 {
			t.Fatalf("bandTarget out of range: %v", v)
		}
	}
	if v := bandTarget(Band{55, 55}, 0.3, 0.7); v != 0.55 {
		t.Fatalf("zero-width band: %v", v)
	}
}
