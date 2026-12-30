package period_test

import (
	"errors"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/rushteam/beauty/pkg/foundation/period"
)

func location(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func check(t *testing.T, w period.Window, at time.Time, start, end string) {
	t.Helper()
	if w.Start.Format(time.RFC3339) != start || w.End.Format(time.RFC3339) != end ||
		w.Start.Location() != at.Location() || w.End.Location() != at.Location() {
		t.Fatalf("%v: window = %v, want [%s, %s)", at, w, start, end)
	}
	if !w.Contains(at.UTC()) || !w.Contains(w.Start) || !w.Contains(w.End.Add(-time.Nanosecond)) ||
		w.Contains(w.Start.Add(-time.Nanosecond)) || w.Contains(w.End) {
		t.Fatalf("invalid bounds: %v", w)
	}
}

func TestMonthAndWeek(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	at := time.Date(2024, 2, 29, 23, 59, 59, 0, loc)
	check(t, period.Month(at), at, "2024-02-01T00:00:00+08:00", "2024-03-01T00:00:00+08:00")
	at = time.Date(2024, 12, 31, 16, 0, 0, 0, time.UTC)
	check(t, period.Month(at), at, "2024-12-01T00:00:00Z", "2025-01-01T00:00:00Z")
	check(t, period.Month(at.In(loc)), at.In(loc), "2025-01-01T00:00:00+08:00", "2025-02-01T00:00:00+08:00")
	for first, start := range map[time.Weekday]int{time.Sunday: 29, time.Monday: 30, time.Tuesday: 31, time.Wednesday: 25} {
		w, err := period.Week(at, first)
		if err != nil {
			t.Fatal(err)
		}
		begin := time.Date(2024, 12, start, 0, 0, 0, 0, time.UTC)
		check(t, w, at, begin.Format(time.RFC3339), begin.AddDate(0, 0, 7).Format(time.RFC3339))
	}
	for _, day := range []time.Weekday{-1, 7} {
		if _, err := period.Week(at, day); !errors.Is(err, period.ErrWeekday) {
			t.Errorf("weekday %d: %v", day, err)
		}
	}
}

func TestLocalDay(t *testing.T) {
	for _, tc := range []struct {
		zone, date, start, end string
		hours                  int
	}{
		{"America/New_York", "2024-03-10", "2024-03-10T00:00:00-05:00", "2024-03-11T00:00:00-04:00", 23},
		{"America/New_York", "2024-11-03", "2024-11-03T00:00:00-04:00", "2024-11-04T00:00:00-05:00", 25},
		{"America/Sao_Paulo", "2018-11-04", "2018-11-04T01:00:00-02:00", "2018-11-05T00:00:00-02:00", 23},
		{"America/Havana", "2024-11-03", "2024-11-03T00:00:00-04:00", "2024-11-04T00:00:00-05:00", 25},
		{"Pacific/Apia", "2011-12-29", "2011-12-29T00:00:00-10:00", "2011-12-31T00:00:00+14:00", 24},
		{"America/New_York", "2040-12-31", "2040-12-31T00:00:00-05:00", "2041-01-01T00:00:00-05:00", 24},
	} {
		t.Run(tc.zone+"/"+tc.date, func(t *testing.T) {
			at, err := time.ParseInLocation(time.DateTime, tc.date+" 12:00:00", location(t, tc.zone))
			if err != nil {
				t.Fatal(err)
			}
			w := period.Day(at)
			check(t, w, at, tc.start, tc.end)
			if w.End.Sub(w.Start) != time.Duration(tc.hours)*time.Hour || !period.Day(w.End).Start.Equal(w.End) {
				t.Fatalf("non-contiguous days: %v", w)
			}
		})
	}
}

func TestWindowAcrossDST(t *testing.T) {
	at := time.Date(2024, 3, 10, 12, 0, 0, 0, location(t, "America/New_York"))
	week, err := period.Week(at, time.Monday)
	if err != nil {
		t.Fatal(err)
	}
	check(t, week, at, "2024-03-04T00:00:00-05:00", "2024-03-11T00:00:00-04:00")
	check(t, period.Month(at), at, "2024-03-01T00:00:00-05:00", "2024-04-01T00:00:00-04:00")
}
