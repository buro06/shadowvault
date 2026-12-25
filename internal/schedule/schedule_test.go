package schedule

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	// A zone with clock changes on 2026-03-08 and 2026-11-01.
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatal(err)
	}

	old := time.Local
	time.Local = zone

	defer func() { time.Local = old }()

	const layout = "2006-01-02 15:04 MST"

	weekdays := []time.Weekday{time.Monday, time.Friday}

	for _, c := range []struct {
		s           Schedule
		after, want string
	}{
		{Schedule{}, "2026-12-25 10:00 PST", ""},
		{Schedule{At: "02:00"}, "2026-12-25 01:59 PST", "2026-12-25 02:00 PST"},
		{Schedule{At: "02:00"}, "2026-12-25 02:00 PST", "2026-12-26 02:00 PST"},
		{Schedule{At: "02:00"}, "2026-12-31 12:00 PST", "2027-01-01 02:00 PST"},
		{Schedule{At: "09:00", Days: weekdays}, "2026-12-25 09:00 PST", "2026-12-28 09:00 PST"},
		{Schedule{At: "09:00", Days: weekdays[1:]}, "2026-12-25 09:00 PST", "2027-01-01 09:00 PST"},
		{Schedule{EveryHours: 6}, "2026-12-25 06:00 PST", "2026-12-25 12:00 PST"},
		{Schedule{EveryHours: 6}, "2026-12-25 18:30 PST", "2026-12-26 00:00 PST"},
		{Schedule{EveryHours: 24}, "2026-12-25 00:00 PST", "2026-12-26 00:00 PST"},
		// 02:30 does not exist on the first day and 01:30 happens twice on the second.
		{Schedule{At: "02:30"}, "2026-03-08 00:00 PST", "2026-03-08 01:30 PST"},
		{Schedule{At: "02:30"}, "2026-03-08 01:30 PST", "2026-03-09 02:30 PDT"},
		{Schedule{At: "01:30"}, "2026-11-01 01:30 PDT", "2026-11-02 01:30 PST"},
	} {
		after, err := time.ParseInLocation(layout, c.after, zone)
		if err != nil {
			t.Fatal(err)
		}

		got := ""
		if n := c.s.Next(after); !n.IsZero() {
			got = n.Format(layout)
		}

		if got != c.want {
			t.Errorf("%s after %s = %q, want %q", c.s, c.after, got, c.want)
		}
	}
}

func TestValidate(t *testing.T) {
	for _, s := range []Schedule{{}, {EveryHours: 1}, {EveryHours: 24}, {At: "23:59"}, {At: "00:00", Days: []time.Weekday{time.Sunday}}} {
		if err := s.Validate(); err != nil {
			t.Errorf("%+v: %v", s, err)
		}
	}

	for _, s := range []Schedule{{EveryHours: 5}, {EveryHours: -1}, {EveryHours: 48}, {At: "24:00"}, {At: "2"}, {EveryHours: 2, At: "02:00"}, {Days: []time.Weekday{1}}, {At: "02:00", Days: []time.Weekday{7}}} {
		if s.Validate() == nil {
			t.Errorf("%+v was accepted", s)
		}
	}

	if d, err := ParseDays("Fri, monday,mon"); err != nil || len(d) != 2 || d[0] != time.Monday || d[1] != time.Friday {
		t.Errorf("ParseDays = %v, %v", d, err)
	}

	if _, err := ParseDays("someday"); err == nil {
		t.Error("ParseDays accepted an unknown day")
	}
}
