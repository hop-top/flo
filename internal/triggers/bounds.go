package triggers

import (
	"fmt"
	"slices"
	"time"

	"hop.top/vstar/rrule"

	"hop.top/flo/internal/core"
	specrun "hop.top/flo/spec/run"
)

// probeStart is the fixed instant a rule is asked for its first occurrence
// from, so that the answer does not change with the day it is asked.
var probeStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// CheckBounded refuses a schedule that could not be worked out or would fire
// more often than once in every: its rule fires at most that often, lists no
// value twice (the evaluator expands each period whole), occurs at all, and
// its jitter is shorter than every. A sub-daily INTERVAL divides the day, as
// those rules count from the start of each day. A shift of the clock in the
// schedule's zone may bring two occurrences closer.
func CheckBounded(tr specrun.Trigger, every time.Duration) error {
	sc, err := compile(core.TriggerRecord{Spec: tr})
	if err != nil {
		return err
	}
	if tr.Jitter != "" && sc.jitter >= every {
		return fmt.Errorf("jitter %s: want less than %s", tr.Jitter, every)
	}
	r := sc.rule
	if err := distinct(r); err != nil {
		return err
	}
	minutes := int(every / time.Minute)
	switch r.Freq {
	case rrule.FreqMinutely:
		if r.Interval < minutes || 1440%r.Interval != 0 || len(r.BySecond) > 1 {
			return fmt.Errorf("rrule %q: a MINUTELY rule needs an INTERVAL of at least %d that divides a day", tr.RRule, minutes)
		}
	case rrule.FreqHourly:
		if 24%r.Interval != 0 || len(r.BySecond) > 1 || closer(orZero(r.ByMinute), 60, minutes) {
			return fmt.Errorf("rrule %q: fires more than once in %s, or its INTERVAL does not divide a day", tr.RRule, every)
		}
	case rrule.FreqDaily, rrule.FreqWeekly, rrule.FreqMonthly, rrule.FreqYearly:
		var times []int
		for _, h := range orZero(r.ByHour) {
			for _, m := range orZero(r.ByMinute) {
				times = append(times, h*60+m)
			}
		}
		if len(r.BySecond) > 1 || closer(times, 1440, minutes) {
			return fmt.Errorf("rrule %q: fires more than once in %s", tr.RRule, every)
		}
	default:
		return fmt.Errorf("rrule %q: fires more than once in %s", tr.RRule, every)
	}
	// Without its end: a rule that has run out is not one that never was.
	r.Count, r.Until = 0, time.Time{}
	start := dayStart(probeStart, sc.loc)
	if _, ok, err := rrule.NextOccurrence(r, start, start); err != nil || !ok {
		return fmt.Errorf("rrule %q: never occurs", tr.RRule)
	}
	return nil
}

func orZero(l []int) []int {
	if len(l) == 0 {
		return []int{0}
	}
	return l
}

// closer reports two marks of a cycle of length period less than gap apart,
// the last and the first of the next cycle included.
func closer(marks []int, period, gap int) bool {
	m := slices.Clone(marks)
	slices.Sort(m)
	for i := 1; i < len(m); i++ {
		if m[i]-m[i-1] < gap {
			return true
		}
	}
	return m[0]+period-m[len(m)-1] < gap
}

// distinct refuses a BY list naming a value twice.
func distinct(r rrule.Rule) error {
	for _, l := range [][]int{r.BySecond, r.ByMinute, r.ByHour, r.ByMonth, r.ByMonthDay, r.ByYearDay, r.ByWeekNo, r.BySetPos} {
		seen := make(map[int]bool, len(l))
		for _, v := range l {
			if seen[v] {
				return fmt.Errorf("rrule: a BY list names %d twice", v)
			}
			seen[v] = true
		}
	}
	seen := map[rrule.ByDay]bool{}
	for _, d := range r.ByDay {
		if seen[d] {
			return fmt.Errorf("rrule: BYDAY names a day twice")
		}
		seen[d] = true
	}
	return nil
}
