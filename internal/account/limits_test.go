package account

import (
	"math"
	"testing"
	"time"
)

// TestLimits checks the limits of an account for which none was set, which
// rise for the 7 days until their reset, and that a limit that was set holds
// whatever the time to the reset.
func TestLimits(t *testing.T) {
	hours := func(n float64) time.Duration { return time.Duration(n * float64(time.Hour)) }
	unset, set := DefaultSettings(), DefaultSettings()
	set.FiveHourLimit, set.SevenDayLimit = 70, 60
	if got := unset.LimitOfFiveHours(); got != 90 {
		t.Errorf("the 5 hours without a limit are left at %v, want 90", got)
	}
	if got := set.LimitOfFiveHours(); got != 70 {
		t.Errorf("the 5 hours with a limit of 70 are left at %v", got)
	}
	for _, test := range []struct {
		left float64
		want float64
	}{{168, 95}, {200, 95}, {84, 97.5}, {42, 98.75}, {0, 100}, {-1, 100}} {
		if got := unset.LimitOfSevenDays(hours(test.left)); math.Abs(got-test.want) > 1e-9 {
			t.Errorf("%v hours before their reset the 7 days without a limit are left at %v, want %v", test.left, got, test.want)
		}
		if got := set.LimitOfSevenDays(hours(test.left)); got != 60 {
			t.Errorf("%v hours before their reset the 7 days with a limit of 60 are left at %v", test.left, got)
		}
	}

	now := time.Unix(1_000_000, 0)
	resets := now.Add(hours(42)).Unix()
	a := Account{Settings: unset, SevenDayResetsAt: &resets}
	if five, seven := a.Limits(now); five != 90 || math.Abs(seven-98.75) > 1e-9 {
		t.Errorf("limits 42 hours before the reset = %v and %v, want 90 and 98.75", five, seven)
	}
	// A window that has reset does not run until it is used again.
	if _, seven := a.Limits(now.Add(hours(43))); seven != 95 {
		t.Errorf("limit of the 7 days after their reset = %v, want 95", seven)
	}
}
