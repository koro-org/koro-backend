package iys_test

import (
	"testing"
	"time"

	"koro/internal/platform/clock"
	"koro/internal/platform/iys"
)

// TestRegistrationDeadline (BE-105, BE-271): the last instant İYS takes a
// consent is the end of the third business day after it in Turkish time;
// the day of the consent and weekends do not count. Public holidays are
// left out on purpose, so the deadline is never later than İYS's.
func TestRegistrationDeadline(t *testing.T) {
	t.Parallel()
	ist := clock.Istanbul()
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, ist)
	}
	for _, tc := range []struct {
		name        string
		given, want time.Time
	}{
		{"Monday: end of Thursday", at(time.October, 5, 12, 0), at(time.October, 9, 0, 0)},
		{"Monday's first minute", at(time.October, 5, 0, 0), at(time.October, 9, 0, 0)},
		{"Monday's last minute", at(time.October, 5, 23, 59), at(time.October, 9, 0, 0)},
		{"Wednesday: over the weekend, end of Monday", at(time.October, 7, 12, 0), at(time.October, 13, 0, 0)},
		{"Friday: end of Wednesday", at(time.October, 9, 12, 0), at(time.October, 15, 0, 0)},
		{"Saturday: end of Wednesday", at(time.October, 10, 12, 0), at(time.October, 15, 0, 0)},
		{"Sunday: end of Wednesday", at(time.October, 11, 12, 0), at(time.October, 15, 0, 0)},
		// 21:30 UTC on Sunday is already Monday in Istanbul.
		{"the day is the Turkish one", time.Date(2026, time.October, 4, 21, 30, 0, 0, time.UTC), at(time.October, 9, 0, 0)},
		// Republic Day (Thursday 29 October) is no business day for İYS, whose
		// deadline is the end of Tuesday 3 November: a day after this one.
		{"a public holiday counts as a business day", at(time.October, 28, 10, 0), at(time.November, 3, 0, 0)},
	} {
		if got := iys.RegistrationDeadline(tc.given); !got.Equal(tc.want) {
			t.Errorf("%s: deadline of %s = %s, want %s", tc.name, tc.given, got.In(ist), tc.want)
		}
	}
}
