package poll

import (
	"math"
	"testing"
	"time"

	"github.com/wangzw/baton/internal/account"
)

var start = time.Unix(1_000_000, 0)

// signedInAccount is an account that takes part, with a 5-hour window that
// began just now and a 7-day window that resets in 100 hours.
func signedInAccount(name string, five, seven float64) account.Account {
	fiveReset, sevenReset := start.Unix()+5*3600, start.Unix()+100*3600
	return account.Account{
		Name: name, Dir: name, Auth: account.AuthOAuth, Status: account.StatusOK, Settings: account.DefaultSettings(),
		FiveHourUsed: &five, FiveHourResetsAt: &fiveReset, SevenDayUsed: &seven, SevenDayResetsAt: &sevenReset,
	}
}

func fiveHourResetsIn(minutes int64, a account.Account) account.Account {
	at := start.Unix() + minutes*60
	a.FiveHourResetsAt = &at
	return a
}

func sevenDayResetsIn(minutes int64, a account.Account) account.Account {
	at := start.Unix() + minutes*60
	a.SevenDayResetsAt = &at
	return a
}

// TestDecide checks when the account in use is left and which one follows.
func TestDecide(t *testing.T) {
	make := signedInAccount
	with := func(a account.Account, auth account.Auth, status account.Status) account.Account {
		a.Auth, a.Status = auth, status
		return a
	}
	switching := func(a account.Account, s account.Switching) account.Account {
		a.Settings.Switching = s
		return a
	}
	// failed is an account whose last query that worked was that long ago.
	failed := func(a account.Account, minutesAgo int64) account.Account {
		a.Status, a.FetchedAt = account.StatusError, start.Unix()-minutesAgo*60
		return a
	}
	// A rate of 1 uses a point of the 5 hours a minute and 0.3 of the 7 days.
	rate := func(perMinute float64) use { return use{fiveHour: perMinute, sevenDay: 0.3 * perMinute} }
	hour := func(perMinute float64) use { return use{steady: perMinute} }
	week := func(fair float64) use { return use{fair: fair} }
	const reserve, off = account.SwitchingReserve, account.SwitchingOff
	const justNow = 1
	for name, test := range map[string]struct {
		accounts []account.Account
		active   string
		pinned   bool
		// rested is how many minutes the account has been in use; 0 is long.
		rested int64
		use    use
		want   string
		reason string
	}{
		"runs out within minutes":       {[]account.Account{make("a", 85, 0), make("b", 10, 0)}, "a", false, justNow, rate(1), "b", "quota would run out within minutes"},
		"pinned and running out":        {[]account.Account{make("a", 85, 0), make("b", 10, 0)}, "a", true, justNow, rate(1), "b", "quota would run out within minutes"},
		"lasts seven minutes":           {[]account.Account{make("a", 83, 0), make("b", 10, 0)}, "a", false, justNow, rate(1), "", ""},
		"resets before it runs out":     {[]account.Account{fiveHourResetsIn(4, make("a", 85, 0)), make("b", 10, 0)}, "a", false, justNow, rate(1), "", ""},
		"the 7 days run out":            {[]account.Account{make("a", 0, 94), make("b", 0, 10)}, "a", false, justNow, rate(1), "b", "quota would run out within minutes"},
		"a successor that lasts longer": {[]account.Account{make("a", 50, 0), make("b", 20, 0)}, "a", false, justNow, rate(10), "b", "quota would run out within minutes"},
		"a successor that does not":     {[]account.Account{make("a", 50, 0), make("b", 40, 0)}, "a", false, justNow, rate(10), "", ""},
		"a reserve follows":             {[]account.Account{make("a", 85, 0), switching(make("b", 0, 0), reserve)}, "a", false, justNow, rate(1), "b", "quota would run out within minutes"},
		"5 points are worth a change":   {[]account.Account{make("a", 85, 0), fiveHourResetsIn(4, make("b", 85, 0))}, "a", false, justNow, rate(1), "b", "quota would run out within minutes"},
		"and 2 points of the 7 days":    {[]account.Account{make("a", 85, 0), make("b", 0, 93)}, "a", false, justNow, use{fiveHour: 1, sevenDay: 0.01}, "b", "quota would run out within minutes"},
		"at the limit any one follows":  {[]account.Account{make("a", 90, 0), make("b", 84, 0)}, "a", false, justNow, rate(10), "b", "quota nearly used up"},
		"the one that lasts longest":    {[]account.Account{make("a", 90, 0), make("b", 0, 0), fiveHourResetsIn(60, make("c", 84, 0))}, "a", false, justNow, rate(6.1), "b", "quota nearly used up"},
		"little room when used up":      {[]account.Account{make("a", 90, 0), make("b", 88, 0), make("c", 86, 0)}, "a", false, 0, use{}, "c", "quota nearly used up"},
		"little of the 7 days as well":  {[]account.Account{make("a", 90, 0), make("b", 0, 94)}, "a", false, 0, use{}, "b", "quota nearly used up"},
		"little room is left too late":  {[]account.Account{make("a", 85, 0), make("b", 86, 0)}, "a", false, 0, rate(1), "", ""},
		"5 hours nearly used":           {[]account.Account{make("a", 90, 10), make("b", 0, 60)}, "a", false, justNow, use{}, "b", "quota nearly used up"},
		"7 days nearly used":            {[]account.Account{make("a", 0, 95), make("b", 0, 90)}, "a", false, justNow, use{}, "b", "quota nearly used up"},
		"pinned but nearly used":        {[]account.Account{make("a", 90, 50), make("b", 0, 30)}, "a", true, 0, use{}, "b", "quota nearly used up"},
		"5 hours already reset":         {[]account.Account{fiveHourResetsIn(-1, make("a", 99, 10)), make("b", 0, 10)}, "a", false, 0, use{}, "", ""},
		"all used":                      {[]account.Account{make("a", 95, 10), make("b", 91, 10)}, "a", false, 0, use{}, "", ""},
		"a query that failed just now":  {[]account.Account{make("a", 90, 0), failed(make("b", 0, 0), 10)}, "a", false, 0, use{}, "b", "quota nearly used up"},
		"queries that fail for long":    {[]account.Account{make("a", 90, 0), failed(make("b", 0, 0), 25)}, "a", false, 0, use{}, "", ""},
		"taken out though none lasts":   {[]account.Account{switching(make("a", 10, 0), off), make("b", 78, 0)}, "a", false, 0, rate(1), "b", "taken out of switching"},

		"even enough":                    {[]account.Account{make("a", 0, 50), make("b", 0, 31)}, "a", false, 0, use{}, "", ""},
		"7 days uneven":                  {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 0, use{}, "b", "balance of the 7 days"},
		"no balance when pinned":         {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", true, 0, use{}, "", ""},
		"no balance so soon":             {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 10, use{}, "", ""},
		"balance after a rest":           {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 15, use{}, "b", "balance of the 7 days"},
		"a clock that was set back":      {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, -10, use{}, "b", "balance of the 7 days"},
		"5 hours unused are no reason":   {[]account.Account{make("a", 80, 10), make("b", 0, 10)}, "a", false, 0, use{}, "", ""},
		"a target that would not last":   {[]account.Account{make("a", 10, 50), make("b", 84, 10)}, "a", false, 0, use{}, "", ""},
		"lapsing quota in a busy week":   {[]account.Account{sevenDayResetsIn(9540, make("a", 0, 9)), sevenDayResetsIn(240, make("b", 0, 48))}, "a", false, 0, week(0.008), "b", "balance of the 7 days"},
		"and in a quiet week":            {[]account.Account{sevenDayResetsIn(9540, make("a", 0, 9)), sevenDayResetsIn(240, make("b", 0, 48))}, "a", false, 0, week(0.002), "", ""},
		"quota that lapses too soon":     {[]account.Account{sevenDayResetsIn(9540, make("a", 0, 9)), sevenDayResetsIn(10, make("b", 0, 48))}, "a", false, 0, week(0.008), "", ""},
		"its own quota lapses first":     {[]account.Account{sevenDayResetsIn(60, make("a", 0, 40)), sevenDayResetsIn(6000, make("b", 0, 50))}, "a", false, 0, use{}, "", ""},
		"what it lacks is no gain":       {[]account.Account{sevenDayResetsIn(8640, make("a", 0, 50)), sevenDayResetsIn(300, make("b", 0, 91))}, "a", false, 0, week(80.0 / 10080), "", ""},
		"5 hours would not last":         {[]account.Account{fiveHourResetsIn(180, make("a", 50, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "b", "balance of the 5 hours"},
		"5 hours nearly last":            {[]account.Account{fiveHourResetsIn(180, make("a", 30, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "", ""},
		"both windows together":          {[]account.Account{fiveHourResetsIn(180, make("a", 30, 16)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "b", "balance of the 5 hours"},
		"a fast stretch is not the hour": {[]account.Account{fiveHourResetsIn(180, make("a", 50, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, use{fiveHour: 0.5, sevenDay: 0.15, steady: 0.1}, "", ""},

		"first choice in a quiet week":  {[]account.Account{sevenDayResetsIn(9600, make("a", 0, 40)), sevenDayResetsIn(600, make("b", 0, 60))}, "", false, 0, use{}, "a", "no active account"},
		"first choice in a busy week":   {[]account.Account{sevenDayResetsIn(9600, make("a", 0, 40)), sevenDayResetsIn(600, make("b", 0, 60))}, "", false, 0, week(0.008), "b", "no active account"},
		"first choice that lasts":       {[]account.Account{make("a", 84, 10), make("b", 0, 14), make("c", 0, 18)}, "", false, 0, use{}, "b", "no active account"},
		"first choice with little left": {[]account.Account{make("a", 88, 0), make("b", 86, 0)}, "", false, 0, use{}, "b", "no active account"},
		"a token is no target":          {[]account.Account{make("a", 95, 0), with(make("b", 0, 0), account.AuthToken, account.StatusOK)}, "a", false, 0, use{}, "", ""},
		"a failing one is not":          {[]account.Account{make("a", 95, 0), with(make("b", 0, 0), account.AuthOAuth, account.StatusError)}, "a", false, 0, use{}, "", ""},
		"active one is failing":         {[]account.Account{with(make("a", 0, 0), account.AuthOAuth, account.StatusError), make("b", 0, 0)}, "a", false, 0, use{}, "", ""},
		"sign-in expired":               {[]account.Account{with(make("a", 0, 0), account.AuthOAuth, account.StatusLoginRequired), make("b", 0, 0)}, "a", false, justNow, use{}, "b", "sign-in expired"},
		"sign-in expired, little left":  {[]account.Account{with(make("a", 0, 0), account.AuthOAuth, account.StatusLoginRequired), make("b", 87, 0)}, "a", false, justNow, use{}, "b", "sign-in expired"},
	} {
		since := time.Time{}
		if test.rested != 0 {
			since = start.Add(-time.Duration(test.rested) * time.Minute)
		}
		target, reason := decide(situation{
			accounts: test.accounts, active: test.active, group: account.DefaultGroup, pinned: test.pinned,
			since: since, use: test.use, now: start,
		})
		if target.Name != test.want || reason != test.reason {
			t.Errorf("%s: got %q (%s), want %q (%s)", name, target.Name, reason, test.want, test.reason)
		}
	}
}

// TestDecideBySettings checks that groups, reserves, accounts taken out and the
// limits of an account are kept.
func TestDecideBySettings(t *testing.T) {
	make := func(name string, five, seven float64, switching account.Switching, group string) account.Account {
		a := signedInAccount(name, five, seven)
		a.Settings.Switching, a.Settings.Group = switching, group
		return a
	}
	limited := func(a account.Account, five, seven float64) account.Account {
		a.Settings.FiveHourLimit, a.Settings.SevenDayLimit = five, seven
		return a
	}
	failing := func(a account.Account) account.Account {
		a.Status = account.StatusError
		return a
	}
	const auto, reserve, off = account.SwitchingAuto, account.SwitchingReserve, account.SwitchingOff
	for name, test := range map[string]struct {
		accounts []account.Account
		pinned   bool
		want     string
	}{
		"another group is no target":      {[]account.Account{make("a", 99, 99, auto, "x"), make("b", 0, 0, auto, "y")}, false, ""},
		"off is no target":                {[]account.Account{make("a", 99, 99, auto, "x"), make("b", 0, 0, off, "x")}, false, ""},
		"a reserve waits":                 {[]account.Account{make("a", 80, 80, auto, "x"), make("b", 0, 0, reserve, "x")}, false, ""},
		"a reserve comes last":            {[]account.Account{make("a", 90, 0, auto, "x"), make("b", 0, 0, reserve, "x"), make("c", 80, 90, auto, "x")}, false, "c"},
		"a reserve is used":               {[]account.Account{make("a", 90, 0, auto, "x"), make("b", 0, 0, reserve, "x"), make("c", 90, 0, auto, "x")}, false, "b"},
		"a reserve is left":               {[]account.Account{make("a", 0, 0, reserve, "x"), make("b", 60, 80, auto, "x")}, false, "b"},
		"a reserve is kept for now":       {[]account.Account{make("a", 0, 0, reserve, "x"), make("b", 80, 80, auto, "x")}, false, ""},
		"a chosen reserve stays":          {[]account.Account{make("a", 0, 0, reserve, "x"), make("b", 0, 0, auto, "x")}, true, ""},
		"reserves are balanced":           {[]account.Account{make("a", 0, 60, reserve, "x"), make("b", 0, 0, reserve, "x")}, false, "b"},
		"no reserve for a failed query":   {[]account.Account{failing(make("a", 60, 60, auto, "x")), make("b", 0, 0, reserve, "x")}, false, ""},
		"off is left":                     {[]account.Account{make("a", 0, 0, off, "x"), make("b", 80, 80, auto, "x")}, false, "b"},
		"off is left for a reserve":       {[]account.Account{make("a", 0, 0, off, "x"), make("b", 80, 80, reserve, "x")}, false, "b"},
		"off stays without another":       {[]account.Account{make("a", 0, 0, off, "x"), make("b", 0, 0, auto, "y")}, false, ""},
		"a chosen off account stays":      {[]account.Account{make("a", 0, 0, off, "x"), make("b", 0, 0, auto, "x")}, true, ""},
		"a chosen off account is used up": {[]account.Account{make("a", 90, 0, off, "x"), make("b", 0, 0, auto, "x")}, true, "b"},
		"its own 5-hour limit":            {[]account.Account{limited(make("a", 50, 0, auto, "x"), 50, 95), make("b", 40, 0, auto, "x")}, false, "b"},
		"its own 7-day limit":             {[]account.Account{limited(make("a", 0, 60, auto, "x"), 90, 60), make("b", 0, 55, auto, "x")}, false, "b"},
		"a target at its own limit":       {[]account.Account{make("a", 95, 0, auto, "x"), limited(make("b", 0, 60, auto, "x"), 90, 60)}, false, ""},
		"a limit above the usual one":     {[]account.Account{limited(make("a", 95, 0, auto, "x"), 100, 100), make("b", 80, 0, auto, "x")}, false, ""},
		"a limit of a few points":         {[]account.Account{make("a", 90, 0, auto, "x"), limited(make("b", 0, 0, auto, "x"), 3, 95)}, false, "b"},
	} {
		target, reason := decide(situation{accounts: test.accounts, active: "a", group: "x", pinned: test.pinned, now: start})
		if target.Name != test.want || (reason == "") != (test.want == "") {
			t.Errorf("%s: got %q (%s), want %q", name, target.Name, reason, test.want)
		}
	}
}

// TestPace checks that the account in use is queried sooner the less room it
// has, also while the sessions use little, and no sooner once it is used up.
func TestPace(t *testing.T) {
	for name, test := range map[string]struct {
		account account.Account
		use     use
		want    time.Duration
	}{
		"plenty of room":            {signedInAccount("a", 0, 0), use{ratio: 0.3}, 9 * time.Minute},
		"room for a short burst":    {signedInAccount("a", 70, 0), use{ratio: 0.3}, 2 * time.Minute},
		"hardly any room":           {signedInAccount("a", 86, 0), use{ratio: 0.3}, time.Minute},
		"sessions that use it fast": {signedInAccount("a", 50, 0), use{fiveHour: 5, sevenDay: 1.5, ratio: 0.3}, 2 * time.Minute},
		"little of the 7 days":      {signedInAccount("a", 0, 89), use{ratio: 0.3}, 2 * time.Minute},
		"a reset that is near":      {fiveHourResetsIn(3, signedInAccount("a", 70, 0)), use{ratio: 0.3}, 2 * time.Minute},
		"no ratio is known so far":  {signedInAccount("a", 0, 94), use{}, 9 * time.Minute},
		"used up":                   {signedInAccount("a", 90, 0), use{ratio: 0.3}, 5 * time.Minute},
	} {
		if got := pace(test.account, test.use, start); got.Round(time.Second) != test.want {
			t.Errorf("%s: a query every %s, want %s", name, got, test.want)
		}
	}
}

// TestSchedule checks that an account is queried the sooner the faster it is
// used, whoever uses it, that the one in use is also watched for its room, and
// that those which may follow are queried more often before it must be left.
func TestSchedule(t *testing.T) {
	reset := start.Unix() + 3*3600
	// at makes readings of one account from pairs of minutes ago and points used.
	at := func(pairs ...float64) []account.Reading {
		var taken []account.Reading
		for i := 0; i < len(pairs); i += 2 {
			taken = append(taken, account.Reading{TakenAt: start.Unix() - int64(pairs[i]*60), FiveHourUsed: &pairs[i+1], FiveHourResetsAt: &reset})
		}
		return taken
	}
	still := at(20, 10, 10, 10, 0, 10)
	unread := func(taken []account.Reading, i int) []account.Reading {
		taken[i].FiveHourUsed, taken[i].FiveHourResetsAt = nil, nil
		return taken
	}
	a, b := signedInAccount("a", 0, 0), signedInAccount("b", 0, 0)
	switching := func(a account.Account, to account.Switching) account.Account {
		a.Settings.Switching = to
		return a
	}
	unknown := a
	unknown.FiveHourUsed, unknown.FiveHourResetsAt = nil, nil
	signedOut := a
	signedOut.Status = account.StatusLoginRequired
	elsewhere := b
	elsewhere.Settings.Group = "other"
	for name, test := range map[string]struct {
		a, b account.Account
		// taken are the readings of a. Those of b show no use.
		taken  []account.Reading
		active string
		use    use
		// want is the time between two queries of a and of b, in minutes.
		want [2]float64
	}{
		"no readings":                  {a, b, nil, "", use{}, [2]float64{5, 10}},
		"one reading":                  {a, b, at(0, 50), "", use{}, [2]float64{5, 10}},
		"readings far apart":           {a, b, at(60, 10, 0, 90), "", use{}, [2]float64{5, 10}},
		"readings from long ago":       {a, b, at(50, 10, 40, 10), "", use{}, [2]float64{5, 10}},
		"a reading from the future":    {a, b, at(20, 10, 10, 10, -5, 90), "", use{}, [2]float64{10, 10}},
		"no use":                       {a, b, still, "", use{}, [2]float64{10, 10}},
		"half a point a minute":        {a, b, at(10, 10, 0, 15), "", use{}, [2]float64{10, 10}},
		"a point a minute":             {a, b, at(10, 10, 0, 20), "", use{}, [2]float64{5, 10}},
		"faster than any":              {a, b, at(5, 10, 0, 60), "", use{}, [2]float64{1, 10}},
		"a point within seconds":       {a, b, at(10, 10, 0.1, 10, 0, 11), "", use{}, [2]float64{5, 10}},
		"used fast before":             {a, b, at(30, 10, 21, 40, 11, 40, 1, 40), "", use{}, [2]float64{10, 10}},
		"after a failed query":         {a, b, at(16, 10, 0, 42), "", use{}, [2]float64{2.5, 10}},
		"a reading without 5 hours":    {a, b, unread(at(10, 10, 5, 0, 0, 30), 1), "", use{}, [2]float64{2.5, 10}},
		"the 5 hours are not known":    {unknown, b, unread(at(20, 10, 10, 10, 0, 0), 2), "", use{}, [2]float64{5, 10}},
		"used up fast":                 {signedInAccount("a", 90, 0), b, at(5, 10, 0, 90), "", use{}, [2]float64{5, 10}},
		"in use with little room":      {signedInAccount("a", 70, 0), b, still, "a", use{}, [2]float64{2, 5}},
		"in use with much room":        {a, b, still, "a", use{}, [2]float64{9, 10}},
		"in use, 5 hours not known":    {unknown, b, still, "a", use{}, [2]float64{5, 10}},
		"sessions that came from b":    {a, b, still, "a", use{fiveHour: 1.25}, [2]float64{4, 10}},
		"in use and used up":           {signedInAccount("a", 90, 0), signedInAccount("b", 90, 0), still, "a", use{}, [2]float64{5, 5}},
		"in use, used up fast":         {signedInAccount("a", 90, 0), b, at(5, 10, 0, 90), "a", use{fiveHour: 5}, [2]float64{5, 5}},
		"in use and signed out":        {signedOut, b, still, "a", use{}, [2]float64{9, 5}},
		"a reserve in use":             {switching(a, account.SwitchingReserve), b, still, "a", use{}, [2]float64{9, 5}},
		"another that is off":          {signedInAccount("a", 70, 0), switching(b, account.SwitchingOff), still, "a", use{}, [2]float64{10, 10}},
		"another in a different group": {signedInAccount("a", 70, 0), elsewhere, still, "a", use{}, [2]float64{10, 10}},
	} {
		a, b := test.a, test.b
		a.ID, b.ID = 1, 2
		got := schedule([]account.Account{a, b}, map[int64][]account.Reading{1: test.taken, 2: still}, test.active, a.Settings.Group, test.use, start)
		if got[1].Minutes() != test.want[0] || got[2].Minutes() != test.want[1] {
			t.Errorf("%s: a query every %s and %s, want %v minutes", name, got[1], got[2], test.want)
		}
	}
}

// TestReadyOutlastsAFailedQuery checks that an account can still follow when
// one query of it timed out after the longest wait, until the next one ends.
func TestReadyOutlastsAFailedQuery(t *testing.T) {
	a := signedInAccount("a", 0, 0)
	a.Status = account.StatusError
	for minutes, want := range map[int]bool{18: true, 21: false} {
		a.FetchedAt = start.Add(-time.Duration(minutes) * time.Minute).Unix()
		if ready(a, start) != want {
			t.Errorf("%d minutes after the last quota: ready is not %v", minutes, want)
		}
	}
}

// TestMeasure checks what the readings say about the rate of the sessions and
// about the share of one account.
func TestMeasure(t *testing.T) {
	fiveReset, sevenReset := start.Unix()+3*3600, start.Unix()+3*86400
	reading := func(id, minutesAgo int64, inUse bool, five, seven float64) account.Reading {
		return account.Reading{
			AccountID: id, TakenAt: start.Unix() - minutesAgo*60, InUse: inUse,
			FiveHourUsed: &five, FiveHourResetsAt: &fiveReset, SevenDayUsed: &seven, SevenDayResetsAt: &sevenReset,
		}
	}
	const members = 2
	close := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }

	readings := []account.Reading{
		// Faster, but longer ago than the rate is looked for.
		reading(1, 40, true, 0, 10), reading(1, 34, true, 12, 13),
		// Too far apart to give a rate.
		reading(1, 12, true, 20, 15),
		reading(1, 6, true, 23, 16),
		// Use of an account while the sessions did not use it.
		reading(2, 12, false, 0, 0), reading(2, 6, false, 30, 4),
		// Use of the sessions on an account that shares none now.
		reading(3, 12, false, 0, 0), reading(3, 6, true, 0, 5),
	}
	got := measure(byAccount(readings), members, start)
	if !close(got.fiveHour, 0.5) || !close(got.sevenDay, 0.5*usualRatio) || !close(got.steady, 15.0/60) || !close(got.fair, 11.0/1440/2) {
		t.Errorf("use = %+v", got)
	}

	// With enough use seen, the 7 days follow the ratio of the readings.
	more := append([]account.Reading{reading(1, 50, true, 0, 0), reading(1, 45, true, 40, 4)}, readings[2:4]...)
	more[0].FiveHourResetsAt, more[1].FiveHourResetsAt = new(fiveReset-18000), new(fiveReset-18000)
	more[0].SevenDayResetsAt, more[1].SevenDayResetsAt = new(sevenReset-604800), new(sevenReset-604800)
	if got := measure(byAccount(more), members, start); !close(got.sevenDay, 0.5*5/43) {
		t.Errorf("after 43 points of the 5 hours the 7 days are used at %v", got.sevenDay)
	}

	// Use from more than a week ago does not count, and a week is the longest
	// span.
	old := []account.Reading{reading(1, 9*1440, true, 0, 90), reading(1, 8*1440, true, 0, 95), reading(1, 1440, true, 0, 7), reading(1, 1430, true, 0, 9)}
	old[0].SevenDayResetsAt, old[1].SevenDayResetsAt = new(sevenReset-604800), new(sevenReset-604800)
	if got := measure(byAccount(old), members, start); !close(got.fair, 9.0/10080/2) {
		t.Errorf("fair = %v", got.fair)
	}

	// The span begins when the sessions were first watched, not with the first
	// reading of an account they did not use.
	late := []account.Reading{reading(1, 2880, true, 0, 0), reading(1, 2870, true, 0, 6), reading(3, 6*1440, false, 0, 0), reading(3, 5*1440, false, 0, 0)}
	if got := measure(byAccount(late), members, start); !close(got.fair, 6.0/2880/2) {
		t.Errorf("fair after two days = %v", got.fair)
	}

	// Two readings with a failed query between them still give a rate.
	apart := []account.Reading{reading(1, 14, true, 0, 0), reading(1, 0, true, 7, 0)}
	if got := measure(byAccount(apart), members, start); !close(got.fiveHour, 0.5) {
		t.Errorf("rate from readings 14 minutes apart = %v", got.fiveHour)
	}

	// Quota that the service gives back within a window is no use.
	back := []account.Reading{reading(1, 15, true, 10, 5), reading(1, 10, true, 14, 6), reading(1, 5, true, 6, 2), reading(1, 0, true, 8, 3)}
	if got := measure(byAccount(back), members, start); !close(got.fiveHour, 0.8) || !close(got.steady, 6.0/60) || !close(got.fair, 2.0/1440/2) {
		t.Errorf("use while quota was given back = %+v", got)
	}

	// All that a window shows after it began anew was used since the reading
	// before, whether that is less than the window before showed or more.
	anew := []account.Reading{reading(1, 10, true, 80, 60), reading(1, 5, true, 3, 1), reading(1, 0, true, 9, 4)}
	anew[1].FiveHourResetsAt, anew[1].SevenDayResetsAt = new(fiveReset+18000), new(sevenReset+604800)
	anew[2].FiveHourResetsAt, anew[2].SevenDayResetsAt = new(fiveReset+36000), new(sevenReset+1209600)
	if got := measure(byAccount(anew), members, start); !close(got.fiveHour, 1.8) || !close(got.steady, 12.0/60) || !close(got.fair, 5.0/1440/2) {
		t.Errorf("use while the windows began anew = %+v", got)
	}

	// What an account used while the sessions were not on it for days is not
	// their use when they come to it, whether its window began anew or not.
	away := []account.Reading{reading(1, 5*1440, false, 0, 80), reading(1, 0, true, 3, 50), reading(2, 3*1440, false, 0, 10), reading(2, 0, true, 0, 40)}
	away[0].SevenDayResetsAt = new(sevenReset - 604800)
	if got := measure(byAccount(away), members, start); got.fair != 0 {
		t.Errorf("fair after days on other accounts = %v", got.fair)
	}

	// Two readings a few seconds apart do not make a rate of many points a
	// minute, and a reading from after now says nothing.
	near := []account.Reading{reading(1, 10, true, 43, 0), reading(1, 10, true, 44, 0), reading(1, -5, true, 80, 0)}
	near[1].TakenAt += 6
	if got := measure(byAccount(near), members, start); !close(got.fiveHour, 1) {
		t.Errorf("rate from readings 6 seconds apart = %v", got.fiveHour)
	}
}
