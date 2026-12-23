package fold

import (
	"testing"
	"testing/synctest"
	"time"
)

// A lease that ends on another day says the day: «until 03:53» of tomorrow read as ten minutes away, and one asked
// again every ten minutes for a day.
func TestALeaseOfAnotherDaySaysItsDay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // its clock: midnight UTC, 2000-01-01
		time.Sleep(180 * 24 * time.Hour) // midsummer: west of Greenwich the bubble's first day is the last of 1999, and a day on is another year
		at := func(d time.Duration) int64 { return time.Now().Add(d).UnixMilli() }
		for _, c := range []struct {
			until int64
			want  string
		}{
			{at(10 * time.Minute), "m4 is leased by eva until " + time.Now().Add(10*time.Minute).Format("15:04")},
			{at(24*time.Hour + 10*time.Minute), "m4 is leased by eva until " + time.Now().Add(24*time.Hour+10*time.Minute).Format("01-02 15:04")},
			{at(366*24*time.Hour + 10*time.Minute), "m4 is leased by eva until " + time.Now().Add(366*24*time.Hour+10*time.Minute).Format("2006-01-02 15:04")},
		} {
			if got := (&BusyError{Res: "m4", Holder: "eva", Until: c.until}).Error(); got != c.want {
				t.Errorf("%q, want %q", got, c.want)
			}
		}
	})
}
