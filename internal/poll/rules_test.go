package poll

import (
	"math"
	"testing"
	"time"

	"github.com/wangzw/baton/internal/account"
)

var start = time.Unix(1_000_000, 0)

// signedInAccount is an account that takes part, with a 5-hour window that
// began just now and a 7-day window that resets in 100 hours. Its limits are
// set to 90 and 95, so that they do not depend on the time to the reset.
func signedInAccount(name string, five, seven float64) account.Account {
	fiveReset, sevenReset := start.Unix()+5*3600, start.Unix()+100*3600
	settings := account.DefaultSettings()
	settings.FiveHourLimit, settings.SevenDayLimit = 90, 95
	return account.Account{
		Name: name, Dir: name, Auth: account.AuthOAuth, Status: account.StatusOK, Settings: settings,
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
	// past is the use with that many points used of the 7 days of the first and
	// of the second account in the last 7 days.
	past := func(first, second float64) use { return use{lately: map[int64]float64{1: first, 2: second}} }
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
		"lasts six minutes":             {[]account.Account{make("a", 84, 0), make("b", 10, 0)}, "a", false, justNow, rate(1), "", ""},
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

		"even enough":                    {[]account.Account{make("a", 0, 50), make("b", 0, 41)}, "a", false, 0, use{}, "", ""},
		"7 days uneven":                  {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 0, use{}, "b", "balance of the 7 days"},
		"no balance when pinned":         {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", true, 0, use{}, "", ""},
		"no balance so soon":             {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 10, use{}, "", ""},
		"balance after a rest":           {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, 15, use{}, "b", "balance of the 7 days"},
		"a clock that was set back":      {[]account.Account{make("a", 0, 50), make("b", 0, 30)}, "a", false, -10, use{}, "b", "balance of the 7 days"},
		"5 hours unused are no reason":   {[]account.Account{make("a", 80, 10), make("b", 0, 10)}, "a", false, 0, use{}, "", ""},
		"a target that would not last":   {[]account.Account{make("a", 10, 50), make("b", 84, 10)}, "a", false, 0, use{}, "", ""},
		"use before a reset counts":      {[]account.Account{make("a", 0, 30), make("b", 0, 10)}, "a", false, 0, past(30, 80), "", ""},
		"at least what the window shows": {[]account.Account{make("a", 0, 50), make("b", 0, 41)}, "a", false, 0, past(50, 0), "", ""},
		"a day sooner":                   {[]account.Account{make("a", 0, 20), sevenDayResetsIn(4560, make("b", 0, 23))}, "a", false, 0, use{}, "b", "balance of the 7 days"},
		"but not with much more use":     {[]account.Account{make("a", 0, 20), sevenDayResetsIn(4560, make("b", 0, 26))}, "a", false, 0, use{}, "", ""},
		"lapsing quota":                  {[]account.Account{sevenDayResetsIn(9540, make("a", 0, 9)), sevenDayResetsIn(240, make("b", 0, 48))}, "a", false, 0, use{}, "b", "balance of the 7 days"},
		"quota that lapses too soon":     {[]account.Account{sevenDayResetsIn(9540, make("a", 0, 9)), sevenDayResetsIn(10, make("b", 0, 48))}, "a", false, 0, use{}, "", ""},
		"room that does not count":       {[]account.Account{make("a", 0, 5), sevenDayResetsIn(120, make("b", 0, 50))}, "a", false, 0, use{}, "", ""},
		"its own quota lapses first":     {[]account.Account{sevenDayResetsIn(60, make("a", 0, 40)), make("b", 0, 0)}, "a", false, 0, use{}, "", ""},
		"a few points are not taken up":  {[]account.Account{sevenDayResetsIn(8640, make("a", 0, 50)), sevenDayResetsIn(300, make("b", 0, 86))}, "a", false, 0, use{}, "", ""},
		"but ten points are":             {[]account.Account{sevenDayResetsIn(8640, make("a", 0, 50)), sevenDayResetsIn(300, make("b", 0, 85))}, "a", false, 0, use{}, "b", "balance of the 7 days"},
		"nor is a third one meanwhile":   {[]account.Account{sevenDayResetsIn(8640, make("a", 0, 50)), sevenDayResetsIn(300, make("b", 0, 88)), sevenDayResetsIn(8640, make("c", 0, 30))}, "a", false, 0, use{}, "", ""},
		"few points relieve the 5 hours": {[]account.Account{fiveHourResetsIn(180, make("a", 72, 50)), sevenDayResetsIn(300, make("b", 0, 88))}, "a", false, 0, hour(0.5), "b", "balance of the 5 hours"},
		"unless its turn is further off": {[]account.Account{fiveHourResetsIn(180, make("a", 72, 25)), sevenDayResetsIn(300, make("b", 0, 88))}, "a", false, 0, hour(0.5), "", ""},
		"5 hours would not last":         {[]account.Account{fiveHourResetsIn(180, make("a", 72, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "b", "balance of the 5 hours"},
		"5 hours nearly last":            {[]account.Account{fiveHourResetsIn(180, make("a", 68, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "", ""},
		"a lack that is hours away":      {[]account.Account{fiveHourResetsIn(300, make("a", 50, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "", ""},
		"a reset that comes before it":   {[]account.Account{fiveHourResetsIn(30, make("a", 60, 10)), make("b", 0, 10)}, "a", false, 0, hour(0.75), "", ""},
		"a target that lacks as much":    {[]account.Account{make("a", 72, 10), make("b", 70, 10)}, "a", false, 0, hour(0.8), "", ""},
		"both windows together":          {[]account.Account{fiveHourResetsIn(180, make("a", 60, 13)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, hour(0.5), "b", "balance of the 5 hours"},
		"a fast stretch is not the hour": {[]account.Account{fiveHourResetsIn(180, make("a", 50, 10)), fiveHourResetsIn(120, make("b", 0, 10))}, "a", false, 0, use{fiveHour: 0.5, sevenDay: 0.15, steady: 0.1}, "", ""},

		"first choice by the reset":     {[]account.Account{sevenDayResetsIn(9600, make("a", 0, 40)), sevenDayResetsIn(600, make("b", 0, 60))}, "", false, 0, use{}, "b", "no active account"},
		"first choice by the use":       {[]account.Account{make("a", 0, 20), sevenDayResetsIn(4560, make("b", 0, 80))}, "", false, 0, use{}, "a", "no active account"},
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
		for i := range test.accounts {
			test.accounts[i].ID = int64(i + 1)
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

// TestLimitThatWasNotSet checks that an account for which no limit was set is
// left at 95% of its 7 days when they begin and at more the nearer their reset
// is, that its 5 hours do not rise, and that a limit that was set holds.
func TestLimitThatWasNotSet(t *testing.T) {
	unset := func(a account.Account) account.Account {
		a.Settings.FiveHourLimit, a.Settings.SevenDayLimit = 0, 0
		return a
	}
	make := signedInAccount
	for name, test := range map[string]struct {
		inUse account.Account
		want  string
	}{
		"as the 7 days begin":          {unset(sevenDayResetsIn(10080, make("a", 0, 95))), "b"},
		"half way below the limit":     {unset(sevenDayResetsIn(5040, make("a", 0, 96))), ""},
		"half way above the limit":     {unset(sevenDayResetsIn(5040, make("a", 0, 98))), "b"},
		"an hour before the reset":     {unset(sevenDayResetsIn(60, make("a", 0, 98))), ""},
		"at the last point":            {unset(sevenDayResetsIn(60, make("a", 0, 99))), "b"},
		"a limit that was set":         {sevenDayResetsIn(60, make("a", 0, 96)), "b"},
		"the 5 hours before the reset": {unset(fiveHourResetsIn(1, make("a", 90, 0))), "b"},
	} {
		// The account is pinned, so that it is not left for balance.
		target, reason := decide(situation{
			accounts: []account.Account{test.inUse, make("b", 0, 0)}, active: "a", group: account.DefaultGroup, pinned: true, now: start,
		})
		if target.Name != test.want || test.want != "" && reason != "quota nearly used up" {
			t.Errorf("%s: got %q (%s), want %q", name, target.Name, reason, test.want)
		}
	}
}

// TestLastPointIsNotReliedOn checks that an account which may use all of a
// quota is left when a reading shows 99% of it, also while the sessions use
// nothing, and does not follow then: a reading shows whole points, so that
// the last one may be used already.
func TestLastPointIsNotReliedOn(t *testing.T) {
	all := func(a account.Account) account.Account {
		a.Settings.FiveHourLimit, a.Settings.SevenDayLimit = 100, 100
		return a
	}
	make := signedInAccount
	for name, test := range map[string]struct {
		accounts []account.Account
		want     string
	}{
		"98% of the 7 days":  {[]account.Account{all(make("a", 0, 98)), make("b", 0, 0)}, ""},
		"99% of the 7 days":  {[]account.Account{all(make("a", 0, 99)), make("b", 0, 0)}, "b"},
		"98% of the 5 hours": {[]account.Account{all(make("a", 98, 0)), make("b", 0, 0)}, ""},
		"99% of the 5 hours": {[]account.Account{all(make("a", 99, 0)), make("b", 0, 0)}, "b"},
		"no target at 99%":   {[]account.Account{make("a", 90, 0), all(make("b", 0, 99))}, ""},
	} {
		// The account is pinned, so that it is not left for balance.
		target, reason := decide(situation{accounts: test.accounts, active: "a", group: account.DefaultGroup, pinned: true, now: start})
		if target.Name != test.want || test.want != "" && reason != "quota nearly used up" {
			t.Errorf("%s: got %q (%s), want %q", name, target.Name, reason, test.want)
		}
	}
}

// TestQuotaAboutToLapseIsUsed checks, with nine accounts, that sessions which
// use little leave an account whose 7 days reset in days for the one that
// resets within hours with most of its quota unused, and that they begin with
// it.
func TestQuotaAboutToLapseIsUsed(t *testing.T) {
	var accounts []account.Account
	for _, seen := range []struct {
		name string
		// What is used of the 5 hours and of the 7 days, and the minutes until
		// they reset.
		five      float64
		fiveLeft  int64
		seven     float64
		sevenLeft int64
	}{
		{"a", 6, 232, 77, 902}, {"b", 49, 112, 25, 1262}, {"c", 0, 282, 26, 6542},
		{"d", 1, 232, 15, 422}, {"e", 47, 112, 13, 3242}, {"f", 4, 212, 30, 6302},
		{"g", 0, 262, 64, 1682}, {"h", 12, 102, 21, 4802}, {"i", 13, 172, 25, 542},
	} {
		a := signedInAccount(seen.name, seen.five, seen.seven)
		accounts = append(accounts, sevenDayResetsIn(seen.sevenLeft, fiveHourResetsIn(seen.fiveLeft, a)))
	}
	// The sessions use 10 points of the 5 hours an hour.
	quiet := use{steady: 10.0 / 60}
	for active, reason := range map[string]string{"h": "balance of the 7 days", "": "no active account"} {
		target, why := decide(situation{accounts: accounts, active: active, group: account.DefaultGroup, use: quiet, now: start})
		if target.Name != "d" || why != reason {
			t.Errorf("with %q in use: got %q (%s), want \"d\" (%s)", active, target.Name, why, reason)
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

// TestUsualRatio checks that the cost of a point of the 5 hours which is assumed
// while the readings cover little use is within a tenth of the cost that the
// readings of a whole 5-hour window of a real account show.
func TestUsualRatio(t *testing.T) {
	// The minute of each reading, and what it showed as used of the 5 hours and
	// of the 7 days.
	window := [][3]float64{
		{0, 5, 33}, {10, 14, 35}, {21, 26, 37}, {33, 26, 37}, {44, 26, 37}, {56, 26, 37}, {66, 26, 37}, {77, 27, 37},
		{87, 40, 39}, {99, 61, 43}, {109, 77, 45}, {119, 77, 45}, {129, 77, 45}, {139, 77, 45}, {149, 77, 45},
		{159, 77, 45}, {169, 77, 45}, {179, 77, 45}, {189, 77, 45}, {199, 77, 45}, {209, 77, 45}, {220, 84, 46},
		{230, 87, 47}, {241, 91, 48}, {253, 102, 49}, {265, 102, 49}, {277, 102, 49}, {289, 102, 49}, {295, 102, 49},
	}
	fiveReset, sevenReset := at(295).Unix(), at(153*60).Unix()
	readings := make([]account.Reading, len(window))
	for i, shown := range window {
		readings[i] = account.Reading{
			AccountID: 1, TakenAt: at(int(shown[0])).Unix(), InUse: true,
			FiveHourUsed: &shown[1], FiveHourResetsAt: &fiveReset, SevenDayUsed: &shown[2], SevenDayResetsAt: &sevenReset,
		}
	}
	assumed := measure([][]account.Reading{readings[:3]}, at(21)).ratio
	measured := measure([][]account.Reading{readings}, at(295)).ratio
	if math.Abs(assumed-measured) > measured/10 {
		t.Errorf("a point of the 5 hours is assumed to cost %.3f points of the 7 days, and the readings show %.3f", assumed, measured)
	}
}

// TestMeasure checks what the readings say about the rate of the sessions and
// about what was used of each account.
func TestMeasure(t *testing.T) {
	fiveReset, sevenReset := start.Unix()+3*3600, start.Unix()+3*86400
	reading := func(id, minutesAgo int64, inUse bool, five, seven float64) account.Reading {
		return account.Reading{
			AccountID: id, TakenAt: start.Unix() - minutesAgo*60, InUse: inUse,
			FiveHourUsed: &five, FiveHourResetsAt: &fiveReset, SevenDayUsed: &seven, SevenDayResetsAt: &sevenReset,
		}
	}
	close := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	// usedLately reports whether that many points of the 7 days of the accounts
	// 1, 2 and so on count as used in the last 7 days.
	usedLately := func(got use, want ...float64) bool {
		for i, points := range want {
			if !close(got.lately[int64(i+1)], points) {
				return false
			}
		}
		return len(got.lately) == len(want)
	}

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
	got := measure(byAccount(readings), start)
	if !close(got.fiveHour, 0.5) || !close(got.sevenDay, 0.5*usualRatio) || !close(got.steady, 15.0/60) {
		t.Errorf("use = %+v", got)
	}
	// What was used of an account counts for it, whoever used it, with what its
	// first reading shows of a window that began in the last 7 days.
	if !usedLately(got, 16, 4, 5) {
		t.Errorf("used lately = %v", got.lately)
	}

	// With enough use seen, the 7 days follow the ratio of the readings.
	more := append([]account.Reading{reading(1, 50, true, 0, 0), reading(1, 45, true, 40, 4)}, readings[2:4]...)
	more[0].FiveHourResetsAt, more[1].FiveHourResetsAt = new(fiveReset-18000), new(fiveReset-18000)
	more[0].SevenDayResetsAt, more[1].SevenDayResetsAt = new(sevenReset-604800), new(sevenReset-604800)
	if got := measure(byAccount(more), start); !close(got.sevenDay, 0.5*5/43) {
		t.Errorf("after 43 points of the 5 hours the 7 days are used at %v", got.sevenDay)
	}

	// Use from more than a week ago does not count.
	old := []account.Reading{reading(1, 9*1440, true, 0, 90), reading(1, 8*1440, true, 0, 95), reading(1, 1440, true, 0, 7), reading(1, 1430, true, 0, 9)}
	old[0].SevenDayResetsAt, old[1].SevenDayResetsAt = new(sevenReset-604800), new(sevenReset-604800)
	if got := measure(byAccount(old), start); !usedLately(got, 9) {
		t.Errorf("used lately after more than a week = %v", got.lately)
	}

	// Two readings with a failed query between them still give a rate.
	apart := []account.Reading{reading(1, 14, true, 0, 0), reading(1, 0, true, 7, 0)}
	if got := measure(byAccount(apart), start); !close(got.fiveHour, 0.5) {
		t.Errorf("rate from readings 14 minutes apart = %v", got.fiveHour)
	}

	// Quota that the service gives back within a window is no use.
	back := []account.Reading{reading(1, 15, true, 10, 5), reading(1, 10, true, 14, 6), reading(1, 5, true, 6, 2), reading(1, 0, true, 8, 3)}
	if got := measure(byAccount(back), start); !close(got.fiveHour, 0.8) || !close(got.steady, 6.0/60) {
		t.Errorf("use while quota was given back = %+v", got)
	}

	// All that a window shows after it began anew was used since the reading
	// before, whether that is less than the window before showed or more.
	anew := []account.Reading{reading(1, 10, true, 80, 60), reading(1, 5, true, 3, 1), reading(1, 0, true, 9, 4)}
	anew[1].FiveHourResetsAt, anew[1].SevenDayResetsAt = new(fiveReset+18000), new(sevenReset+604800)
	anew[2].FiveHourResetsAt, anew[2].SevenDayResetsAt = new(fiveReset+36000), new(sevenReset+1209600)
	if got := measure(byAccount(anew), start); !close(got.fiveHour, 1.8) || !close(got.steady, 12.0/60) || !usedLately(got, 65) {
		t.Errorf("use while the windows began anew = %+v", got)
	}

	// What was used of an account while the sessions were not on it is use of
	// the account, whether its window began anew or not. Of what its first
	// reading shows of a window that began 11 days ago, 6 days before the
	// reading, the part of 2 days counts.
	away := []account.Reading{reading(1, 5*1440, false, 0, 80), reading(1, 0, true, 3, 50), reading(2, 3*1440, false, 0, 10), reading(2, 0, true, 0, 40)}
	away[0].SevenDayResetsAt = new(sevenReset - 604800)
	if got := measure(byAccount(away), start); !usedLately(got, 80.0/3+50, 40) {
		t.Errorf("used lately after days on other accounts = %v", got.lately)
	}

	// A first reading that does not tell the 7 days counts for nothing.
	untold := []account.Reading{reading(1, 10, true, 0, 30), reading(1, 0, true, 0, 32)}
	untold[0].SevenDayResetsAt = nil
	if got := measure(byAccount(untold), start); !usedLately(got, 0) {
		t.Errorf("used lately after a reading without the reset = %v", got.lately)
	}

	// Two readings a few seconds apart do not make a rate of many points a
	// minute, and a reading from after now says nothing.
	near := []account.Reading{reading(1, 10, true, 43, 0), reading(1, 10, true, 44, 0), reading(1, -5, true, 80, 0)}
	near[1].TakenAt += 6
	if got := measure(byAccount(near), start); !close(got.fiveHour, 1) {
		t.Errorf("rate from readings 6 seconds apart = %v", got.fiveHour)
	}
}
