package jobs

import (
	"slices"
	"testing"
	"time"
)

// The hour that repeats when clocks go back (New York, 2026-11-01: 01:00
// EDT is 05:00Z and 01:00 EST is 06:00Z). An expression that names one
// time of day fires in the first pass only; any other fires in both. The
// expected times are croner 11.2.2's, the library groot schedules with.
func TestCronFiresThroughTheRepeatedHourAsCronerDoes(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		expr, from string
		want       []string
	}{
		{"0 * * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-01T06:00", "11-01T07:00", "11-01T08:00"}},
		{"*/30 * * * *", "2026-11-01T04:40:00Z", []string{"11-01T05:00", "11-01T05:30", "11-01T06:00", "11-01T06:30", "11-01T07:00", "11-01T07:30"}},
		{"0 1 * * *", "2026-10-31T06:00:00Z", []string{"11-01T05:00", "11-02T06:00", "11-03T06:00"}},
		{"30 1 * * *", "2026-10-31T06:00:00Z", []string{"11-01T05:30", "11-02T06:30", "11-03T06:30"}},
		{"0 0 1 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-02T06:00", "11-03T06:00", "11-04T06:00"}},
		{"0 1-1 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-02T06:00", "11-03T06:00", "11-04T06:00", "11-05T06:00"}},
		{"0 0-3 * * *", "2026-11-01T03:30:00Z", []string{"11-01T04:00", "11-01T05:00", "11-01T06:00", "11-01T07:00", "11-01T08:00"}},
		{"0 1,2 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-01T06:00", "11-01T07:00", "11-02T06:00", "11-02T07:00"}},
		{"0 1,3 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-01T06:00", "11-01T08:00", "11-02T06:00", "11-02T08:00"}},
		{"0 0,1 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-01T06:00", "11-02T05:00", "11-02T06:00", "11-03T05:00"}},
		{"*/20 1 * * *", "2026-11-01T04:30:00Z", []string{"11-01T05:00", "11-01T05:20", "11-01T05:40", "11-01T06:00", "11-01T06:20"}},
		{"0 */2 * * *", "2026-11-01T04:30:00Z", []string{"11-01T07:00", "11-01T09:00", "11-01T11:00", "11-01T13:00", "11-01T15:00"}},
		// Clocks going forward: an hourly job keeps its hour apart.
		{"15 * * * *", "2026-03-08T05:40:00Z", []string{"03-08T06:15", "03-08T07:15", "03-08T08:15", "03-08T09:15"}},
		{"0 3 * * *", "2026-03-08T05:40:00Z", []string{"03-08T07:00", "03-09T07:00", "03-10T07:00", "03-11T07:00"}},
	} {
		cron, err := ParseCron(c.expr)
		if err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339, c.from)
		if err != nil {
			t.Fatal(err)
		}
		at = at.In(loc)
		var got []string
		for range c.want {
			next, ok := cron.Next(at)
			if !ok {
				break
			}
			at = next
			got = append(got, next.UTC().Format("01-02T15:04"))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s from %s:\n got %v\nwant %v", c.expr, c.from, got, c.want)
		}
	}
}
