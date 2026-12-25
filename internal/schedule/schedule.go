// Package schedule works out when backup jobs are due.
package schedule

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Schedule says when a job runs, in local time. The zero value never runs by
// itself.
type Schedule struct {
	// EveryHours runs the job that often, counted from midnight. At and Days
	// are then unused.
	EveryHours int `json:"everyHours,omitempty"`
	// At is a time of day as "15:04".
	At string `json:"at,omitempty"`
	// Days limits At to some days of the week; empty means every day.
	Days []time.Weekday `json:"days,omitempty"`
}

// Validate reports whether the schedule makes sense.
func (s Schedule) Validate() error {
	if s.EveryHours != 0 {
		if s.At != "" || len(s.Days) > 0 {
			return errors.New("use either an interval or a time of day, not both")
		}

		// Other intervals would leave a shorter gap at midnight.
		if s.EveryHours < 1 || 24%s.EveryHours != 0 {
			return errors.New("the interval must be 1, 2, 3, 4, 6, 8, 12 or 24 hours")
		}

		return nil
	}

	if s.At == "" {
		if len(s.Days) > 0 {
			return errors.New("days need a time of day")
		}

		return nil
	}

	if _, err := time.Parse("15:04", s.At); err != nil {
		return errors.New("the time of day must look like 02:30")
	}

	for _, d := range s.Days {
		if d < time.Sunday || d > time.Saturday {
			return fmt.Errorf("unknown day %d", d)
		}
	}

	return nil
}

// Next returns the first scheduled time later than after, or the zero time if
// there is none.
func (s Schedule) Next(after time.Time) time.Time {
	after = after.Local()
	y, m, d := after.Date()

	// Eight days, because the only day may be today with its time already past.
	for day := range 8 {
		var slots []time.Time

		switch {
		case s.EveryHours > 0:
			for h := 0; h < 24; h += s.EveryHours {
				slots = append(slots, time.Date(y, m, d+day, h, 0, 0, 0, time.Local))
			}
		case s.At != "":
			at, err := time.Parse("15:04", s.At)
			if err != nil {
				return time.Time{}
			}

			slots = []time.Time{time.Date(y, m, d+day, at.Hour(), at.Minute(), 0, 0, time.Local)}
		}

		for _, t := range slots {
			if t.After(after) && (len(s.Days) == 0 || slices.Contains(s.Days, t.Weekday())) {
				return t
			}
		}
	}

	return time.Time{}
}

func (s Schedule) String() string {
	switch {
	case s.EveryHours == 1:
		return "every hour"
	case s.EveryHours > 0:
		return fmt.Sprintf("every %d hours", s.EveryHours)
	case s.At == "":
		return "only when started by hand"
	case len(s.Days) == 0:
		return "every day at " + s.At
	}

	var names []string
	for _, d := range s.Days {
		names = append(names, d.String()[:3])
	}

	return strings.Join(names, ", ") + " at " + s.At
}

// ParseDays reads a list such as "mon,wed,fri".
func ParseDays(text string) ([]time.Weekday, error) {
	var out []time.Weekday

	for name := range strings.SplitSeq(text, ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		found := false

		for d := time.Sunday; d <= time.Saturday; d++ {
			full := strings.ToLower(d.String())
			if name == full || name == full[:3] {
				found = true

				if !slices.Contains(out, d) {
					out = append(out, d)
				}
			}
		}

		if !found {
			return nil, fmt.Errorf("unknown day %q; use names such as mon,wed", name)
		}
	}

	slices.Sort(out)

	return out, nil
}
