package api

import (
	"math/rand/v2"
	"testing"
	"time"
)

// Time.MarshalJSON writes its digits by hand. For every instant it must
// write exactly what the layout writes: checked at each boundary of each
// field, and at 200,000 instants drawn across the years 0 to 9999, where
// the layout and Date.toISOString() agree. Outside them JavaScript writes
// a sign and six digits: those are literals from node.
// jsTimeLayout is Date.toISOString() for a four-digit year.
const jsTimeLayout = "2006-01-02T15:04:05.000Z"

func TestTimeMarshalMatchesLayout(t *testing.T) {
	check := func(at time.Time) {
		t.Helper()
		got, err := Time{at}.MarshalJSON()
		want := `"` + at.UTC().Format(jsTimeLayout) + `"`
		if err != nil || string(got) != want {
			t.Fatalf("MarshalJSON(%v) = %s, %v; want %s", at, got, err, want)
		}
	}
	for _, at := range []time.Time{
		{},
		time.UnixMilli(0), time.UnixMilli(-1), time.UnixMilli(1), time.UnixMilli(999), time.UnixMilli(1000),
		time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(9999, 12, 31, 23, 59, 59, 999e6, time.UTC),
		time.Date(2024, 2, 29, 23, 59, 59, 999_999_999, time.UTC), time.Date(2026, 3, 9, 9, 9, 9, 9e6, time.UTC),
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.FixedZone("", 14*3600)),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.FixedZone("", -12*3600)),
	} {
		check(at)
	}
	r := rand.New(rand.NewPCG(1, 2))
	from, to := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC).Unix(), time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	for range 200_000 {
		check(time.Unix(from+r.Int64N(to-from), r.Int64N(1e9)))
	}
	for ms, want := range map[int64]string{
		-62167219200000:   `"0000-01-01T00:00:00.000Z"`,
		-62167219200001:   `"-000001-12-31T23:59:59.999Z"`,
		253402300799999:   `"9999-12-31T23:59:59.999Z"`,
		253402300800000:   `"+010000-01-01T00:00:00.000Z"`,
		8640000000000000:  `"+275760-09-13T00:00:00.000Z"`,
		-8640000000000000: `"-271821-04-20T00:00:00.000Z"`,
		-1:                `"1969-12-31T23:59:59.999Z"`,
	} {
		if got, err := MillisTime(ms).MarshalJSON(); err != nil || string(got) != want {
			t.Errorf("MillisTime(%d) = %s, %v; want %s", ms, got, err, want)
		}
	}
}
