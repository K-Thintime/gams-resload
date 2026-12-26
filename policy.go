package main

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Band is an inclusive percentage range, e.g. CPU 60~70 (%).
type Band struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

func (b Band) Mid() float64 { return (b.Min + b.Max) / 2 }

// Bands groups the CPU and memory band of a plan default / rule.
type Bands struct {
	CPU Band `json:"cpu"`
	Mem Band `json:"mem"`
}

// Rule matches a local-time window (start inclusive, end exclusive) on the given ISO weekdays (1=Mon .. 7=Sun).
// If start > end the window spans midnight and the early-morning part belongs to the previous day.
type Rule struct {
	Days  []int  `json:"days"`
	Start string `json:"start"`
	End   string `json:"end"`
	CPU   Band   `json:"cpu"`
	Mem   Band   `json:"mem"`
}

// Plan is the global schedule. First matching rule wins; otherwise Default applies.
type Plan struct {
	Default Bands  `json:"default"`
	Rules   []Rule `json:"rules"`
}

// Effective is the evaluated result of a Plan at a given moment.
type Effective struct {
	CPU   Band   `json:"cpu"`
	Mem   Band   `json:"mem"`
	Label string `json:"label"`
	Index int    `json:"index"` // -1 = default
}

var dayNames = [8]string{"", "周一", "周二", "周三", "周四", "周五", "周六", "周日"}

// DefaultPlan implements the requested schedule:
//   - workdays 08:00-20:00 : CPU 60-70%, MEM 60-70%
//   - all other times      : CPU 40-50%, MEM 40-50%
//   - weekends all day     : CPU 40-50%, MEM 40-50%
func DefaultPlan() Plan {
	return Plan{
		Default: Bands{CPU: Band{40, 50}, Mem: Band{40, 50}},
		Rules: []Rule{{
			Days:  []int{1, 2, 3, 4, 5},
			Start: "08:00",
			End:   "20:00",
			CPU:   Band{60, 70},
			Mem:   Band{60, 70},
		}},
	}
}

// ParseHM parses "HH:MM" (1 or 2 digit hour allowed) into minutes since midnight.
func ParseHM(s string) (int, error) {
	s = strings.TrimSpace(s)
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, fmt.Errorf("时间 %q 格式应为 HH:MM", s)
	}
	hi, err1 := strconv.Atoi(h)
	mi, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hi < 0 || hi > 23 || mi < 0 || mi > 59 || len(m) != 2 {
		return 0, fmt.Errorf("时间 %q 格式应为 HH:MM", s)
	}
	return hi*60 + mi, nil
}

func formatHM(mins int) string {
	mins = ((mins % 1440) + 1440) % 1440
	return fmt.Sprintf("%02d:%02d", mins/60, mins%60)
}

// DaysLabel renders a readable weekday description, e.g. "工作日", "周末".
func DaysLabel(days []int) string {
	set := map[int]bool{}
	for _, d := range days {
		if d >= 1 && d <= 7 {
			set[d] = true
		}
	}
	if len(set) == 0 {
		return "未选择日期"
	}
	if len(set) == 7 {
		return "每天"
	}
	workdays, weekend := true, true
	for d := 1; d <= 5; d++ {
		if !set[d] {
			workdays = false
		}
	}
	for d := 6; d <= 7; d++ {
		if !set[d] {
			weekend = false
		}
	}
	if workdays && !set[6] && !set[7] {
		return "工作日"
	}
	if weekend && len(set) == 2 {
		return "周末"
	}
	parts := make([]string, 0, len(set))
	for d := 1; d <= 7; d++ {
		if set[d] {
			parts = append(parts, dayNames[d])
		}
	}
	return strings.Join(parts, "、")
}

// RuleLabel renders "工作日 08:00-20:00".
func RuleLabel(r Rule) string {
	return DaysLabel(r.Days) + " " + r.Start + "-" + r.End
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func validateBand(name string, b Band) error {
	if math.IsNaN(b.Min) || math.IsNaN(b.Max) || math.IsInf(b.Min, 0) || math.IsInf(b.Max, 0) {
		return fmt.Errorf("%s区间不是有效数字", name)
	}
	if b.Min < 0 || b.Max > 95 {
		return fmt.Errorf("%s区间需在 0%% ~ 95%% 之间（给系统留出余量）", name)
	}
	if b.Min > b.Max {
		return fmt.Errorf("%s区间的下限不能大于上限", name)
	}
	return nil
}

// ValidateBand is the exported variant used for manual node policies.
func ValidateBand(name string, b Band) error { return validateBand(name, b) }

// NormalizePlan trims / sorts / canonicalises a plan in place.
func NormalizePlan(p *Plan) {
	for i := range p.Rules {
		r := &p.Rules[i]
		seen := map[int]bool{}
		days := make([]int, 0, len(r.Days))
		for _, d := range r.Days {
			if d >= 1 && d <= 7 && !seen[d] {
				seen[d] = true
				days = append(days, d)
			}
		}
		sort.Ints(days)
		r.Days = days
		r.Start = strings.TrimSpace(r.Start)
		r.End = strings.TrimSpace(r.End)
		if s, err := ParseHM(r.Start); err == nil {
			r.Start = formatHM(s)
		}
		if e, err := ParseHM(r.End); err == nil {
			r.End = formatHM(e)
		}
	}
}

// ValidatePlan checks a plan and returns a user-facing Chinese error message.
func ValidatePlan(p *Plan) error {
	if err := validateBand("默认 CPU", p.Default.CPU); err != nil {
		return err
	}
	if err := validateBand("默认内存", p.Default.Mem); err != nil {
		return err
	}
	if len(p.Rules) > 32 {
		return errors.New("时段规则最多 32 条")
	}
	for i := range p.Rules {
		r := &p.Rules[i]
		if len(r.Days) == 0 {
			return fmt.Errorf("第 %d 条规则未选择生效日期", i+1)
		}
		for _, d := range r.Days {
			if d < 1 || d > 7 {
				return fmt.Errorf("第 %d 条规则包含无效的星期值", i+1)
			}
		}
		s, err := ParseHM(r.Start)
		if err != nil {
			return fmt.Errorf("第 %d 条规则开始时间无效: %v", i+1, err)
		}
		e, err := ParseHM(r.End)
		if err != nil {
			return fmt.Errorf("第 %d 条规则结束时间无效: %v", i+1, err)
		}
		if s == e {
			return fmt.Errorf("第 %d 条规则的开始与结束时间不能相同", i+1)
		}
		if err := validateBand(fmt.Sprintf("第 %d 条规则 CPU", i+1), r.CPU); err != nil {
			return err
		}
		if err := validateBand(fmt.Sprintf("第 %d 条规则内存", i+1), r.Mem); err != nil {
			return err
		}
	}
	return nil
}

// Evaluate returns the band in effect for the plan at local time t.
func Evaluate(p Plan, t time.Time) Effective {
	mins := t.Hour()*60 + t.Minute()
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7
	}
	prev := wd - 1
	if prev == 0 {
		prev = 7
	}
	for i, r := range p.Rules {
		s, err1 := ParseHM(r.Start)
		e, err2 := ParseHM(r.End)
		if err1 != nil || err2 != nil || s == e {
			continue
		}
		match := false
		if s < e {
			match = mins >= s && mins < e && containsInt(r.Days, wd)
		} else {
			// overnight window, e.g. 22:00-06:00
			match = (mins >= s && containsInt(r.Days, wd)) || (mins < e && containsInt(r.Days, prev))
		}
		if match {
			return Effective{CPU: r.CPU, Mem: r.Mem, Label: RuleLabel(r), Index: i}
		}
	}
	return Effective{CPU: p.Default.CPU, Mem: p.Default.Mem, Label: "默认时段", Index: -1}
}
