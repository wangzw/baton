package poll

import (
	"math"
	"testing"

	"github.com/wangzw/baton/internal/account"
)

// TestPlay checks after how long accounts that are used one after the other
// wait for a reset of their 5 hours and of their 7 days.
func TestPlay(t *testing.T) {
	// A window with that room below its limit, which ends in so many hours and
	// does not run without them, and whose limit rises by the last number.
	window := func(length float64, of []float64) meter {
		m := meter{room: of[0], limit: of[1], length: length}
		if len(of) > 2 {
			m.runs, m.ends = true, of[2]
		}
		if len(of) > 3 {
			m.rises = of[3]
		}
		return m
	}
	// rises is by how much the limit of the 7 days rises in an hour when none
	// was set.
	const rises = 5.0 / 168
	tankOf := func(cost float64, five, seven []float64) tank {
		return tank{cost: cost, meters: [2]meter{window(5, five), window(168, seven)}}
	}
	// The waits are in minutes from now, and -1 where there is none.
	for name, test := range map[string]struct {
		tanks       []tank
		perHour     float64
		five, seven float64
	}{
		// The one that resets in 15 minutes gives 10 points and then all of its
		// limit, so that the wait comes after 50, 90 and 10 points.
		"the reset that comes first is not the end": {
			[]tank{tankOf(0.2, []float64{50, 90, 4}, []float64{80, 95, 144}), tankOf(0.2, []float64{88, 90, 0.25}, []float64{80, 95, 100})}, 40, 225, 1305,
		},
		"the 7 days after the first of them reset": {
			[]tank{tankOf(0.2, []float64{90, 90}, []float64{80, 95, 144}), tankOf(0.2, []float64{90, 90}, []float64{35, 95, 24})}, 20.4, -1, 1429.42,
		},
		// The second gives 2/0.3 points of its 5 hours and no more.
		"little left of the 7 days": {
			[]tank{tankOf(0.3, []float64{20, 90, 160.0 / 60}, []float64{55, 95, 96}), tankOf(0.3, []float64{89, 90, 200.0 / 60}, []float64{2, 95, 48})}, 30, 160.0 / 3, 1820.0 / 3,
		},
		"nothing left of the 7 days is not the 5 hours used up": {
			[]tank{tankOf(0.3, []float64{87, 90, 3}, []float64{0, 95, 100}), tankOf(0.3, []float64{89, 90, 4}, []float64{0, 95, 120})}, 10, -1, 0,
		},
		// Between the waits for the 5 hours, 30 and 90 points cost 36 of 40.
		"the 7 days are not used while the 5 hours are waited for": {
			[]tank{tankOf(0.3, []float64{20, 90, 3}, []float64{40, 95, 6})}, 60, 20, -1,
		},
		"the 7 days first":   {[]tank{tankOf(1.125, []float64{10, 90, 1.5}, []float64{5, 95, 1.5})}, 60, -1, 5 / 67.5 * 60},
		"no room and no use": {[]tank{tankOf(0.3, []float64{0, 90, 2}, []float64{50, 95, 100})}, 0, 0, -1},
		"room and no use":    {[]tank{tankOf(0.3, []float64{1, 90, 2}, []float64{50, 95, 100})}, 0, -1, -1},
		"windows that do not run begin with their use": {
			[]tank{tankOf(0.2, []float64{90, 90}, []float64{95, 95}), tankOf(0.2, []float64{90, 90}, []float64{95, 95})}, 50, 216, 1638,
		},
		"used up at the moment of the reset is no wait": {[]tank{tankOf(0.2, []float64{100, 100}, []float64{95, 95})}, 20, -1, 1425},
		// Its 5 hours never have room, so its 7 days are not what it waits for.
		"left at nothing of its 5 hours":       {[]tank{tankOf(0.2, []float64{0, 0, 2}, []float64{50, 95, 100})}, 10, 0, -1},
		"left at nothing before a window runs": {[]tank{tankOf(0.2, []float64{0, 0}, []float64{50, 95, 100})}, 10, 0, -1},
		// 6 points last 6/(2-rises) hours instead of 3.
		"a limit that rises while it is used": {[]tank{tankOf(0.2, []float64{90, 90}, []float64{6, 95, 84, rises})}, 10, -1, 6 / (2 - rises) * 60},
		// The second has 4 points more by what its limit rose while the first was
		// used, which takes 4/(2-rises) hours.
		"a limit that rises while another is used": {
			[]tank{tankOf(0.2, []float64{90, 90}, []float64{4, 95, 10, rises}), tankOf(0.2, []float64{90, 90}, []float64{4, 95, 100, rises})},
			10, -1, (4 + 4 + rises*4/(2-rises)) / (2 - rises) * 60,
		},
	} {
		for which, want := range []float64{test.five, test.seven} {
			after, waits := play(test.tanks, test.perHour, which)
			got := -1.0
			if waits {
				got = after * 60
			}
			if math.Abs(got-want) > 0.05 {
				t.Errorf("%s: the wait for quota %d begins after %.2f minutes, want %.2f", name, which, got, want)
			}
		}
	}
}

// TestTankOfALimitThatWasNotSet checks that the 7 days of an account for which
// no limit was set have the room below the limit that holds now and a limit
// that rises to 100 at their reset, and that a limit that was set does not.
func TestTankOfALimitThatWasNotSet(t *testing.T) {
	set := sevenDayResetsIn(5040, signedInAccount("a", 0, 90))
	unset := set
	unset.Settings.SevenDayLimit = 0
	for name, test := range map[string]struct {
		account     account.Account
		room, rises float64
	}{
		"set":     {set, 5, 0},
		"not set": {unset, 7.5, 5.0 / 168},
	} {
		got := tankOf(test.account, 0, 0.2, start).meters[ofSeven]
		if math.Abs(got.room-test.room) > 1e-9 || math.Abs(got.rises-test.rises) > 1e-9 || got.limit != 95 {
			t.Errorf("%s: room %v below a limit that begins at %v and rises by %v an hour, want %v below 95 and %v", name, got.room, got.limit, got.rises, test.room, test.rises)
		}
	}
}

// TestForecasts checks what the readings say about the use of the last 1, 3
// and 5 hours, of whom it counts, and how long the quota lasts at it, for an
// account and for the accounts of a group together.
func TestForecasts(t *testing.T) {
	// A reading of an account, and when its windows reset, in minutes from now.
	read := func(id, minutesAgo int64, five float64, fiveResetsIn int64, seven float64, sevenResetsIn int64) account.Reading {
		fiveReset, sevenReset := start.Unix()+fiveResetsIn*60, start.Unix()+sevenResetsIn*60
		return account.Reading{
			AccountID: id, TakenAt: start.Unix() - minutesAgo*60,
			FiveHourUsed: &five, FiveHourResetsAt: &fiveReset, SevenDayUsed: &seven, SevenDayResetsAt: &sevenReset,
		}
	}
	// The account as that reading left it.
	after := func(id int64, name string, last account.Reading) account.Account {
		a := signedInAccount(name, *last.FiveHourUsed, *last.SevenDayUsed)
		a.ID, a.FetchedAt, a.FiveHourResetsAt, a.SevenDayResetsAt = id, last.TakenAt, last.FiveHourResetsAt, last.SevenDayResetsAt
		return a
	}
	join := func(of ...[]account.Reading) (all []account.Reading) {
		for _, readings := range of {
			all = append(all, readings...)
		}
		return all
	}
	// Six readings an hour apart that show no use.
	still := func(id int64, five float64, fiveResetsIn int64, seven float64, sevenResetsIn int64) (all []account.Reading) {
		for ago := int64(300); ago >= 0; ago -= 60 {
			all = append(all, read(id, ago, five, fiveResetsIn, seven, sevenResetsIn))
		}
		return all
	}
	// The use an hour of the 5 hours and of the 7 days, and in how many minutes
	// each runs out: -1 for not at all, unknown for an outlook that is not
	// given, and whatever for one that is not looked at.
	const unknown, whatever = -2, -3
	type want struct{ perHour, five, perWeek, seven float64 }
	nothing := want{five: unknown, seven: unknown}
	check := func(name string, got []Forecast, wants ...want) {
		t.Helper()
		if len(got) != len(wants) {
			t.Fatalf("%s: %d forecasts", name, len(got))
		}
		near := func(a, b float64) bool { return math.Abs(a-b) < 0.05 }
		for i, w := range wants {
			for quota, o := range []*Outlook{got[i].FiveHour, got[i].SevenDay} {
				perHour, minutes := []float64{w.perHour, w.perWeek}[quota], []float64{w.five, w.seven}[quota]
				switch {
				case minutes == whatever:
				case o == nil && minutes == unknown:
				case o == nil || minutes == unknown:
					t.Errorf("%s over %d hours, quota %d = %+v, want %v minutes", name, got[i].Hours, quota, o, minutes)
				case !near(o.PerHour, perHour) || o.RunsOut.IsZero() != (minutes < 0) || !o.RunsOut.IsZero() && !near(o.RunsOut.Sub(start).Minutes(), minutes):
					t.Errorf("%s over %d hours, quota %d = %.3f an hour until %v, want %.3f until %.2f minutes from now",
						name, got[i].Hours, quota, o.PerHour, o.RunsOut.Sub(start), perHour, minutes)
				}
			}
		}
	}

	// Used at 10 points an hour, and at 30 in the last hour, with a 5-hour window
	// that began anew three hours ago and shows 25 points in its first reading.
	// A point of the 5 hours costs 0.2 of the 7 days, which the readings around
	// the new window do not tell.
	busy := []account.Reading{
		read(1, 300, 40, -175, 30, 6000), read(1, 240, 50, -175, 32, 6000), read(1, 180, 60, -175, 34, 6000),
		read(1, 120, 25, 125, 36, 6000), read(1, 60, 35, 125, 38, 6000), read(1, 0, 65, 125, 44, 6000),
	}
	// It is the account that the sessions use.
	for i := range busy {
		busy[i].InUse = true
	}
	// It has 25 points of its 5 hours for 125 minutes and 51 of its 7 days for
	// 100 hours. The 7 days go on while the 5 hours are waited for.
	alone := []want{
		{30, 50, 6, 825},
		{65.0 / 3, 25 / (65.0 / 3) * 60, 13.0 / 3, 863.46},
		{17, 25.0 / 17 * 60, 3.4, 936.76},
	}
	// Not used at all, and left at 50% of its 5 hours.
	idle := []account.Reading{
		read(2, 300, 0, -150, 10, 1800), read(2, 240, 0, -150, 10, 1800), read(2, 180, 0, -150, 10, 1800),
		read(2, 120, 0, 180, 10, 1800), read(2, 60, 0, 180, 10, 1800), read(2, 0, 0, 180, 10, 1800),
	}
	unused := after(2, "idle", idle[5])
	unused.Settings.FiveHourLimit = 50
	// Known for two hours only, and with a token: above the limit of an account
	// with a sign-in, but not used up. Its readings do not tell what a point
	// costs, so those of all accounts do: 12 points for 66.
	late := []account.Reading{read(3, 120, 90, 60, 50, 6000), read(3, 60, 93, 60, 50, 6000), read(3, 0, 96, 60, 50, 6000)}
	token := after(3, "token", late[2])
	token.Auth = account.AuthToken
	// Taken out of switching, and never read.
	off := signedInAccount("off", 0, 0)
	off.ID, off.Settings.Switching = 4, account.SwitchingOff

	accounts := []account.Account{after(1, "busy", busy[5]), unused, token, off}
	readings := join(busy, idle, late)
	each, together := Forecasts(accounts, readings, account.DefaultGroup, "busy", start)
	check("busy", each[1], alone...)
	check("idle", each[2], want{0, -1, 0, -1}, want{0, -1, 0, -1}, want{0, -1, 0, -1})
	check("token", each[3], want{3, -1, 3 * 12.0 / 66, 5500}, nothing, nothing)
	check("off", each[4], nothing, nothing, nothing)
	// Together the two that baton may use have the 5 hours of the idle one after
	// those of the busy one, which then has reset.
	check("group", together, want{30, -1, 6, 5025.02}, want{65.0 / 3, -1, 13.0 / 3, 5023.85}, want{17, -1, 3.4, 5158.22})
	for i, hours := range forecastHours {
		if together[i].Hours != hours || each[1][i].Hours != hours {
			t.Errorf("forecast %d is over %d and %d hours, want %d", i, together[i].Hours, each[1][i].Hours, hours)
		}
	}
	if _, none := Forecasts(accounts, readings, "", "busy", start); none != nil {
		t.Errorf("forecast without a group = %+v", none)
	}

	// The limit of the 7 days counts like that of the 5 hours.
	limited := after(1, "busy", busy[5])
	limited.Settings.SevenDayLimit = 50
	each, _ = Forecasts([]account.Account{limited}, busy, "", "", start)
	check("left at 50% of its 7 days", each[1][:1], want{30, 50, 6, 135})

	// Accounts in reserve count, and those of another group or with a sign-in
	// that has expired do not.
	spare := []account.Reading{
		read(9, 300, 80, 180, 10, 1800), read(9, 240, 80, 180, 10, 1800), read(9, 180, 80, 180, 10, 1800),
		read(9, 120, 80, 180, 10, 1800), read(9, 60, 80, 180, 10, 1800), read(9, 0, 80, 180, 10, 1800),
	}
	reserve := after(9, "reserve", spare[5])
	reserve.Settings.Switching = account.SwitchingReserve
	other, expired, past := signedInAccount("other", 0, 0), signedInAccount("expired", 0, 0), start.Unix()-1
	other.ID, other.Settings.Group = 10, "work"
	expired.ID, expired.LoginExpiresAt = 11, &past
	_, together = Forecasts([]account.Account{other, expired, after(1, "busy", busy[5]), reserve}, join(busy, spare), account.DefaultGroup, "busy", start)
	check("group with a reserve", together, want{30, 70, 6, 1490}, want{65.0 / 3, 96.92, 13.0 / 3, 3447.72}, want{17, 123.53, 3.4, 4077.94})

	// An account whose use is not known leaves the group unknown, unless the
	// use of the others runs it out all the same.
	newcomer := []account.Reading{read(8, 120, 80, 60, 50, 6000), read(8, 60, 83, 60, 50, 6000), read(8, 0, 86, 60, 50, 6000)}
	_, together = Forecasts([]account.Account{after(1, "busy", busy[5]), after(8, "new", newcomer[2])}, join(busy, newcomer), account.DefaultGroup, "busy", start)
	check("group with a new account", together,
		want{33, 52.73, 6 + 3*12.0/66, 966.36}, want{0, unknown, 13.0 / 3, 1442.31}, want{0, unknown, 3.4, 1773.53})

	// An account whose queries fail is not one that baton changes to, so its
	// room does not count, unless it is the one in use.
	stale := []account.Reading{
		read(12, 320, 0, 180, 10, 1800), read(12, 260, 0, 180, 10, 1800), read(12, 200, 0, 180, 10, 1800),
		read(12, 140, 0, 180, 10, 1800), read(12, 80, 0, 180, 10, 1800), read(12, 20, 0, 180, 10, 1800),
	}
	failing := after(12, "failing", stale[5])
	failing.Status, failing.FetchedAt = account.StatusError, start.Add(-freshFor).Unix()-1
	accounts = []account.Account{after(1, "busy", busy[5]), failing}
	_, together = Forecasts(accounts, join(busy, stale), account.DefaultGroup, "busy", start)
	check("group with an account that cannot be queried", together, alone...)
	_, together = Forecasts(accounts, join(busy, stale), account.DefaultGroup, "failing", start)
	check("group in which the account in use cannot be queried", together[1:2], want{65.0 / 3, -1, 13.0 / 3, 3452.31})

	// What the sessions used of an account that baton does not change to, they
	// go on to use of the others.
	left := after(1, "busy", busy[5])
	left.Settings.Switching = account.SwitchingOff
	_, together = Forecasts([]account.Account{left, unused}, join(busy, idle), account.DefaultGroup, "busy", start)
	check("group whose sessions are on an account that is off", together, want{30, 100, 6, -1}, want{65.0 / 3, 138.46, 13.0 / 3, -1}, want{17, 176.47, 3.4, -1})

	// Readings that end 20 minutes ago do not cover the last hour, and two that
	// are three hours apart do not tell the use of the last three. A reading
	// from after now says nothing. In the 20 minutes since the last one, the
	// account went on to be used.
	apart := []account.Reading{read(7, 290, 0, 200, 0, 6000), read(7, 110, 30, 200, 6, 6000), read(7, 20, 60, 200, 12, 6000), read(7, -10, 99, 200, 12, 6000)}
	each, _ = Forecasts([]account.Account{after(7, "apart", apart[2])}, apart, "", "", start)
	check("apart", each[7], nothing, nothing, want{60.0 / 270 * 60, 115, 60.0 / 270 * 60 * 0.2, 1932.5})

	// Of two readings around the beginning of the hours, the use counts as far
	// as its time lies in them: what a window that began anew 185 minutes ago
	// shows after 15 minutes was used in those. It tells nothing about the cost.
	anew := []account.Reading{read(13, 190, 50, -185, 62, 6000), read(13, 170, 12, 115, 62, 6000), read(13, 120, 12, 115, 62, 6000), read(13, 60, 12, 115, 62, 6000), read(13, 0, 12, 115, 62, 6000)}
	each, _ = Forecasts([]account.Account{after(13, "anew", anew[4])}, anew, "", "", start)
	check("anew", each[13], want{0, -1, 0, -1}, want{8.0 / 3, -1, 8.0 / 3 * usualRatio, 33 / (8.0 / 3 * usualRatio) * 60}, nothing)

	// A reading without the 5 hours says nothing, and neither does anything
	// about an account whose latest reading lacks a window.
	holes := []account.Reading{read(15, 120, 10, 200, 0, 6000), read(15, 60, 0, 200, 0, 6000), read(15, 0, 16, 200, 0, 6000)}
	holes[1].FiveHourUsed = nil
	each, _ = Forecasts([]account.Account{after(15, "holes", holes[2])}, holes, "", "", start)
	check("holes", each[15], nothing, nothing, nothing)
	partial := after(2, "idle", idle[5])
	partial.SevenDayUsed = nil
	each, _ = Forecasts([]account.Account{partial}, idle, "", "", start)
	check("partial", each[2], nothing, nothing, nothing)

	// One reading tells no use.
	each, _ = Forecasts([]account.Account{after(1, "busy", busy[5])}, busy[5:], "", "", start)
	check("read once", each[1], nothing, nothing, nothing)

	// The group goes on after the reset that comes first: an account with 88
	// points that resets in 15 minutes gives 10 and then 90, after the 50 of the
	// one in use.
	first := []account.Reading{read(21, 60, 0, 240, 10, 6000), read(21, 0, 40, 240, 18, 6000)}
	first[0].InUse, first[1].InUse = true, true
	second := still(22, 2, 15, 10, 6000)
	_, together = Forecasts([]account.Account{after(21, "first", first[1]), after(22, "second", second[5])}, join(first, second), account.DefaultGroup, "first", start)
	check("group over the reset that comes first", together[:1], want{40, 225, 8, whatever})

	// An account with 2 points of its 7 days left gives what these are worth of
	// its 5 hours at the usual cost, after the 20 of the one in use.
	first = []account.Reading{read(21, 60, 40, 160, 35, 5760), read(21, 0, 70, 160, 40, 5760)}
	first[0].InUse, first[1].InUse = true, true
	second = still(22, 1, 200, 93, 2880)
	_, together = Forecasts([]account.Account{after(21, "first", first[1]), after(22, "second", second[5])}, join(first, second), account.DefaultGroup, "first", start)
	check("group with little left of the 7 days", together[:1], want{30, 40 + 2/usualRatio/30*60, 30 * usualRatio, whatever})

	// The 7 days are not used while the 5 hours are waited for: 30 points and
	// then 90 cost 36 of the 40 that are left until they reset.
	waits := []account.Reading{read(23, 60, 10, 180, 37, 360), read(23, 0, 70, 180, 55, 360)}
	each, _ = Forecasts([]account.Account{after(23, "waits", waits[1])}, waits, "", "", start)
	check("the 7 days while the 5 hours wait", each[23][:1], want{60, 20, 18, -1})

	// With all accounts at the limit of their 7 days, the 5 hours are not what
	// the group runs out of.
	full := []account.Reading{
		read(16, 300, 3, 180, 95, 6000), read(16, 240, 3, 180, 95, 6000), read(16, 180, 3, 180, 95, 6000),
		read(16, 120, 3, 180, 95, 6000), read(16, 60, 3, 180, 95, 6000), read(16, 0, 3, 180, 95, 6000),
	}
	_, together = Forecasts([]account.Account{after(16, "full", full[5])}, full, account.DefaultGroup, "full", start)
	check("group at the limit of its 7 days", together, want{0, -1, 0, 0}, want{0, -1, 0, 0}, want{0, -1, 0, 0})
}
