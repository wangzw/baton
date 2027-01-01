package poll

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/wangzw/baton/internal/account"
)

const (
	fiveHours = 5 * time.Hour
	sevenDays = 7 * 24 * time.Hour
	forever   = time.Duration(math.MaxInt64)

	// leaveWithin is how long before a limit the account in use is left.
	leaveWithin = 6 * time.Minute
	// The account that follows lasts lastsEnough, or else lastsLonger times as
	// long as the one that is left.
	lastsEnough = 15 * time.Minute
	lastsLonger = 1.5
	// workingRate is how many points of the 5 hours a minute an account that
	// follows must be able to give, also while the sessions use less.
	workingRate = 1.0
	// An account with less room below its limits is not worth a change, unless
	// the one in use cannot go on.
	leastFiveHour, leastSevenDay = 5.0, 2.0
	// A merit that is higher by 1 is worth a change for balance. Every change
	// costs the running conversations their prompt cache, so smaller differences
	// are accepted.
	sevenDayStep, fiveHourStep = 20.0, 40.0
	restBetween                = 15 * time.Minute
	// aDaySooner is how many points of the 7 days a reset that is a day sooner
	// is worth: one sevenDayStep, so a day is what makes a change worth while.
	aDaySooner = 20.0
	// busyShare is how many days' even share of the use of the last week a reset
	// that is a day sooner is worth, where that is more than aDaySooner: the more
	// of the quota is used, the more the time to the reset decides.
	busyShare = 3.0
	// leastRoom is how many points of its 7 days must count of an account for it
	// to be taken up for their balance.
	leastRoom = 10.0
	// relieveWithin is how far ahead an account is seen to run dry in its 5
	// hours: early enough to change before it is tight, and not because of a
	// lack that a pause of the sessions may still avert.
	relieveWithin = 2 * time.Hour

	// The rate of the sessions is the fastest one between two readings that are
	// at most longestGap apart, which allows for one failed query, and at most
	// rateWindow old. Their steady rate is the mean over steadyWindow.
	rateWindow   = 20 * time.Minute
	longestGap   = 20 * time.Minute
	steadyWindow = time.Hour
	// freshFor is how long the last reading of an account is relied on after a
	// later query of it failed: until the retry after the longest wait and a
	// query that timed out has ended.
	freshFor = 20 * time.Minute
	// An account is queried each time it is expected to have used pointsAQuery
	// of its 5 hours, but at most every fastestPace and at least every
	// slowestPace: with more time between two readings, a forecast from the last
	// hour would lack readings.
	pointsAQuery = 5.0
	fastestPace  = time.Minute
	slowestPace  = 10 * time.Minute
	// readyPace is the time between two queries of an account that is used up,
	// and the longest one while the use of an account is not known, and for those
	// that may follow while the one in use may soon have to be left.
	readyPace = 5 * time.Minute
	// burstRate is how many points of the 5 hours a minute many sessions at once
	// may begin to use at any time.
	burstRate = 2.5
	// mostSevenDay is how many points of its 7 days count at most of an account
	// that is not in use, for each minute until they reset. It is not the speed at
	// which an account gives quota: with that speed, about 0.05, quota that lapses
	// soon would rank lower.
	mostSevenDay = 0.25
	// usualRatio is how many points of the 7 days a point of the 5 hours costs,
	// assumed until the readings cover ratioAfter points of the 5 hours. It is
	// what the readings of real accounts show.
	usualRatio, ratioAfter = 0.165, 40.0
	// sameWindow is how far two readings of one window may put its reset apart.
	sameWindow = time.Minute
)

// use is what the readings say about the use of the accounts lately. Rates are
// in percentage points a minute.
type use struct {
	// fiveHour and sevenDay are the rate of the sessions on the account in use.
	fiveHour, sevenDay float64
	// steady is their mean rate of the last hour on the 5 hours.
	steady float64
	// ratio is how many points of the 7 days a point of the 5 hours costs.
	ratio float64
	// fair is what one account gets of the 7 days when the use of the last week
	// is shared evenly, and at most all of them in a week.
	fair float64
	// lately is how many points of the 7 days of each account, by its ID, were
	// used in the last 7 days, whoever used them.
	lately map[int64]float64
}

// atLeast is the use with a rate of the sessions that is not below rate.
func (u use) atLeast(rate float64) use {
	u.fiveHour = max(u.fiveHour, rate)
	u.sevenDay = max(u.sevenDay, rate*u.ratio)
	return u
}

// byAccount splits readings in the order Store.Readings returns them into those
// of each account.
func byAccount(readings []account.Reading) [][]account.Reading {
	var split [][]account.Reading
	for from := 0; from < len(readings); {
		to := from
		for to < len(readings) && readings[to].AccountID == readings[from].AccountID {
			to++
		}
		split = append(split, readings[from:to])
		from = to
	}
	return split
}

// measure reads the use from the readings of each account, which are in the
// order they were taken. The use of the last week is that of the sessions on
// whatever account they had, since they were first watched, and members is the
// number of accounts that share it.
func measure(readings [][]account.Reading, members int, now time.Time) use {
	u := use{lately: make(map[int64]float64, len(readings))}
	var fiveHour, sevenDay, shared, lastHour float64
	first := now
	// A reading counts for a span of time when it was not taken before these.
	weekAgo, rateFrom, steadyFrom := now.Add(-sevenDays), now.Add(-rateWindow), now.Add(-steadyWindow)
	for _, taken := range readings {
		usedLately := 0.0
		for i, q := range taken {
			at := time.Unix(q.TakenAt, 0)
			if at.After(now) {
				// The clock was set back.
				break
			}
			if q.InUse && at.Before(first) {
				first = at
			}
			if i == 0 {
				usedLately = shown(q, now)
				continue
			}
			p := taken[i-1]
			five := grown(p.FiveHourUsed, p.FiveHourResetsAt, q.FiveHourUsed, q.FiveHourResetsAt)
			seven := grown(p.SevenDayUsed, p.SevenDayResetsAt, q.SevenDayUsed, q.SevenDayResetsAt)
			if !at.Before(weekAgo) {
				usedLately += seven
			}
			gap := time.Duration(q.TakenAt-p.TakenAt) * time.Second
			// Between two readings that are far apart, others may have used the
			// account, unless the sessions had it at both.
			if (p.InUse && q.InUse || (p.InUse || q.InUse) && gap <= longestGap) && !at.Before(weekAgo) {
				shared += seven
			}
			if !q.InUse || gap <= 0 || gap > longestGap {
				continue
			}
			fiveHour, sevenDay = fiveHour+five, sevenDay+seven
			if !at.Before(rateFrom) {
				// Readings are whole points, so two that are closer say little.
				u.fiveHour = max(u.fiveHour, five/max(gap, fastestPace).Minutes())
			}
			if !at.Before(steadyFrom) {
				lastHour += five
			}
		}
		if len(taken) > 0 {
			u.lately[taken[0].AccountID] += usedLately
		}
	}
	u.ratio = usualRatio
	if fiveHour >= ratioAfter {
		u.ratio = sevenDay / fiveHour
	}
	u.sevenDay = u.fiveHour * u.ratio
	u.steady = lastHour / steadyWindow.Minutes()
	if members > 0 {
		span := min(max(now.Sub(first), 24*time.Hour), sevenDays)
		u.fair = min(shared/span.Minutes()/float64(members), 100/sevenDays.Minutes())
	}
	return u
}

// shown is how much of what a reading shows as used of the 7 days was used in
// the last 7 days, if it was used evenly since the window began.
func shown(q account.Reading, now time.Time) float64 {
	if q.SevenDayUsed == nil || q.SevenDayResetsAt == nil {
		return 0
	}
	began, since := *q.SevenDayResetsAt-int64(sevenDays.Seconds()), now.Add(-sevenDays).Unix()
	switch {
	case since <= began:
		return *q.SevenDayUsed
	case q.TakenAt <= since:
		return 0
	}
	return *q.SevenDayUsed * float64(q.TakenAt-since) / float64(q.TakenAt-began)
}

// grown is how much of a window was used between two readings of it. When it
// began anew in between, that is all that the later reading shows: the last
// use of the window before is not known.
func grown(before *float64, beforeReset *int64, after *float64, afterReset *int64) float64 {
	if before == nil || beforeReset == nil || after == nil || afterReset == nil {
		return 0
	}
	if distance(*beforeReset, *afterReset) > int64(sameWindow.Seconds()) {
		return *after
	}
	return max(*after-*before, 0)
}

// window is one quota window of an account: the percentage points it may still
// use below its limit, and the time until the reset.
type window struct {
	room float64
	left time.Duration
}

func windowOf(percentage *float64, resetsAt *int64, limit float64, length time.Duration, now time.Time) window {
	if percentage == nil || resetsAt == nil || now.Unix() >= *resetsAt {
		return window{room: max(limit, 0), left: length}
	}
	return window{room: max(limit-*percentage, 0), left: time.Unix(*resetsAt, 0).Sub(now)}
}

func fiveHourOf(a account.Account, now time.Time) window {
	return windowOf(a.FiveHourUsed, a.FiveHourResetsAt, a.Settings.FiveHourLimit, fiveHours, now)
}

func sevenDayOf(a account.Account, now time.Time) window {
	return windowOf(a.SevenDayUsed, a.SevenDayResetsAt, a.Settings.SevenDayLimit, sevenDays, now)
}

func exhausted(a account.Account, now time.Time) bool {
	return fiveHourOf(a, now).room <= 0 || sevenDayOf(a, now).room <= 0
}

// expired reports whether the account must sign in again.
func expired(a account.Account, now time.Time) bool {
	return a.Status == account.StatusLoginRequired || a.LoginExpiresAt != nil && now.Unix() >= *a.LoginExpiresAt
}

// ready reports whether what is stored about the account can be relied on: its
// last query worked, or one did at most freshFor ago.
func ready(a account.Account, now time.Time) bool {
	return a.Status == account.StatusOK ||
		a.Status == account.StatusError && now.Sub(time.Unix(a.FetchedAt, 0)) <= freshFor
}

// speed is the fastest rate at which the 5 hours of an account were used
// lately, whoever used them, in points a minute, from its readings in the order
// they were taken. It is not known when no two of them tell it.
func speed(taken []account.Reading, now time.Time) (fastest float64, known bool) {
	var q *account.Reading
	for i := len(taken) - 1; i >= 0; i-- {
		p := &taken[i]
		if p.TakenAt > now.Unix() || p.FiveHourUsed == nil || p.FiveHourResetsAt == nil {
			continue
		}
		if q != nil {
			if now.Sub(time.Unix(q.TakenAt, 0)) > rateWindow {
				break
			}
			if gap := time.Duration(q.TakenAt-p.TakenAt) * time.Second; gap > 0 && gap <= longestGap {
				five := grown(p.FiveHourUsed, p.FiveHourResetsAt, q.FiveHourUsed, q.FiveHourResetsAt)
				// Readings are whole points, so two that are closer say little.
				fastest, known = max(fastest, five/max(gap, fastestPace).Minutes()), true
			}
		}
		q = p
	}
	return fastest, known
}

// within is that many minutes, between fastestPace and slowestPace.
func within(minutes float64) time.Duration {
	return time.Duration(min(max(minutes, fastestPace.Minutes()), slowestPace.Minutes()) * float64(time.Minute))
}

// paceAt is the time between two queries of an account that is used at rate.
func paceAt(rate float64) time.Duration {
	if rate <= 0 {
		return slowestPace
	}
	return within(pointsAQuery / rate)
}

// schedule is the time between two queries of each account, by its ID. taken
// are the readings of each account by its ID, and active is the Dir of the
// account in use, or empty.
func schedule(accounts []account.Account, taken map[int64][]account.Reading, active, group string, u use, now time.Time) map[int64]time.Duration {
	paces := make(map[int64]time.Duration, len(accounts))
	for _, a := range accounts {
		rate, known := speed(taken[a.ID], now)
		switch {
		case exhausted(a, now):
			// Nothing more can be used, but quota may be given back.
			paces[a.ID] = readyPace
		case !known || a.FiveHourUsed == nil:
			paces[a.ID] = min(paceAt(rate), readyPace)
		default:
			paces[a.ID] = paceAt(rate)
		}
	}
	i := slices.IndexFunc(accounts, func(a account.Account) bool { return a.Dir == active })
	if active == "" || i < 0 {
		return paces
	}
	a, others := accounts[i], without(accounts, active)
	closely := pace(a, u, now)
	if !exhausted(a, now) && len(candidates(others, group, true, now)) > 0 {
		paces[a.ID] = min(paces[a.ID], paceAt(u.fiveHour), closely)
	}
	if closely <= readyPace || expired(a, now) || a.Settings.Switching != account.SwitchingAuto {
		for _, other := range others {
			if eligible(other, group, now) && other.Settings.Switching != account.SwitchingOff {
				paces[other.ID] = min(paces[other.ID], readyPace)
			}
		}
	}
	return paces
}

// pace is the time between two queries of the account in use that its room asks
// for: a quarter of the time until it reaches a limit. The rate counts as at
// least burstRate and a reset is not waited for, so that a burst that begins
// between two queries is seen before it has used the account up. An account
// that is used up already is not watched closely.
func pace(a account.Account, u use, now time.Time) time.Duration {
	if exhausted(a, now) {
		return readyPace
	}
	u = u.atLeast(burstRate)
	minutes := fiveHourOf(a, now).room / u.fiveHour
	if u.sevenDay > 0 {
		minutes = min(minutes, sevenDayOf(a, now).room/u.sevenDay)
	}
	return within(minutes / 4)
}

// lasts is how long the account can serve the sessions at their rate before it
// reaches a limit, and forever when both windows reset first.
func lasts(a account.Account, u use, now time.Time) time.Duration {
	left := forever
	for _, w := range []struct {
		window
		rate float64
	}{{fiveHourOf(a, now), u.fiveHour}, {sevenDayOf(a, now), u.sevenDay}} {
		if w.rate > 0 && w.room < w.rate*w.left.Minutes() {
			left = min(left, time.Duration(w.room/w.rate*float64(time.Minute)))
		}
	}
	return left
}

// turn is how much it is an account's turn to have its 7 days used, in points
// of them: its room, less what the time until its reset is worth, less what was
// used of it in the last 7 days. Of an account that is not in use, at most
// mostSevenDay count for each minute until its reset.
func turn(a account.Account, u use, inUse bool, now time.Time) float64 {
	seven := sevenDayOf(a, now)
	room := seven.room
	// The readings may miss use that the window shows.
	lately := max(u.lately[a.ID], a.Settings.SevenDayLimit-room)
	if !inUse {
		room = min(room, mostSevenDay*seven.left.Minutes())
	}
	sooner := max(aDaySooner/(24*60), busyShare*u.fair)
	return room - sooner*seven.left.Minutes() - lately
}

// lacking is the quota of the 5 hours that the account would lack within
// relieveWithin, or before its reset if that is sooner, if it served the
// sessions alone at their steady rate. It is 0 for every account that can go
// on, so an account is relieved only when it would run dry.
func lacking(a account.Account, u use, now time.Time) float64 {
	five := fiveHourOf(a, now)
	return max(u.steady*min(five.left, relieveWithin).Minutes()-five.room, 0)
}

// merit orders the accounts that may follow: the higher, the better to use now.
// Both parts are in units of what is worth a change for balance.
func merit(a account.Account, u use, now time.Time) float64 {
	return turn(a, u, false, now)/sevenDayStep - lacking(a, u, now)/fiveHourStep
}

func eligible(a account.Account, group string, now time.Time) bool {
	return a.Auth == account.AuthOAuth && a.Settings.Group == group && !expired(a, now)
}

// automatic returns the accounts of pool that take part by themselves, or
// those in reserve when there is none.
func automatic(pool []account.Account) []account.Account {
	kinds := map[account.Switching][]account.Account{}
	for _, a := range pool {
		kinds[a.Settings.Switching] = append(kinds[a.Settings.Switching], a)
	}
	if chosen := kinds[account.SwitchingAuto]; len(chosen) > 0 {
		return chosen
	}
	return kinds[account.SwitchingReserve]
}

// members are the accounts of group that share its use.
func members(accounts []account.Account, group string, now time.Time) []account.Account {
	var pool []account.Account
	for _, a := range accounts {
		if eligible(a, group, now) {
			pool = append(pool, a)
		}
	}
	return automatic(pool)
}

// candidates are the accounts of group that baton may put in use: those with
// room that is worth a change, or with anyRoom those with room at all. Those in
// reserve count only while no other one does.
func candidates(accounts []account.Account, group string, anyRoom bool, now time.Time) []account.Account {
	var pool []account.Account
	for _, a := range accounts {
		five, seven := fiveHourOf(a, now), sevenDayOf(a, now)
		worth := five.room >= leastFiveHour && seven.room >= leastSevenDay
		if eligible(a, group, now) && ready(a, now) && (worth || anyRoom && five.room > 0 && seven.room > 0) {
			pool = append(pool, a)
		}
	}
	return automatic(pool)
}

// without returns the accounts other than the one with that Dir.
func without(accounts []account.Account, dir string) []account.Account {
	return slices.DeleteFunc(slices.Clone(accounts), func(a account.Account) bool { return a.Dir == dir })
}

// lasting returns the accounts of pool that last at least that long.
func lasting(pool []account.Account, atLeast time.Duration, u use, now time.Time) []account.Account {
	var kept []account.Account
	for _, a := range pool {
		if lasts(a, u, now) >= atLeast {
			kept = append(kept, a)
		}
	}
	return kept
}

// top returns the account of pool with the highest merit, the first of equals.
func top(pool []account.Account, u use, now time.Time) account.Account {
	return slices.MaxFunc(pool, func(a, b account.Account) int {
		return cmp.Compare(merit(a, u, now), merit(b, u, now))
	})
}

// longest returns the account of pool that lasts longest, and of equals the
// one with the highest merit.
func longest(pool []account.Account, u use, now time.Time) account.Account {
	return slices.MaxFunc(pool, func(a, b account.Account) int {
		return cmp.Or(cmp.Compare(lasts(a, u, now), lasts(b, u, now)), cmp.Compare(merit(a, u, now), merit(b, u, now)))
	})
}

// best is the account to put in use when none is: of the candidates that last
// lastsEnough the one with the highest merit, or else the one that lasts
// longest. Accounts with little room count only when there is no other.
func best(accounts []account.Account, group string, u use, now time.Time) (account.Account, bool) {
	pool := candidates(accounts, group, false, now)
	if len(pool) == 0 {
		pool = candidates(accounts, group, true, now)
	}
	if len(pool) == 0 {
		return account.Account{}, false
	}
	working := u.atLeast(workingRate)
	if enough := lasting(pool, lastsEnough, working, now); len(enough) > 0 {
		return top(enough, u, now), true
	}
	return longest(pool, working, now), true
}

// situation is what a decision is made from.
type situation struct {
	accounts []account.Account
	// active is the Dir of the account in use, and group its group.
	active, group string
	pinned        bool
	// since is when the account in use was put in use.
	since time.Time
	use   use
	now   time.Time
}

// decide returns the account to change to and why. An empty reason means that
// the account in use stays.
func decide(s situation) (account.Account, string) {
	i := slices.IndexFunc(s.accounts, func(a account.Account) bool { return a.Dir == s.active })
	if i < 0 {
		if target, ok := best(s.accounts, s.group, s.use, s.now); ok {
			return target, "no active account"
		}
		return account.Account{}, ""
	}
	a, others := s.accounts[i], without(s.accounts, s.active)
	pool := candidates(others, s.group, false, s.now)
	working := s.use.atLeast(workingRate)
	enough := lasting(pool, lastsEnough, working, s.now)

	mine, reason := lasts(a, s.use, s.now), ""
	switch {
	case expired(a, s.now):
		mine, reason = 0, "sign-in expired"
	case exhausted(a, s.now):
		mine, reason = 0, "quota nearly used up"
	case mine <= leaveWithin:
		reason = "quota would run out within minutes"
	}
	if reason != "" {
		if len(enough) > 0 {
			return top(enough, s.use, s.now), reason
		}
		if mine == 0 && len(pool) == 0 {
			pool = candidates(others, s.group, true, s.now)
		}
		longer := lasting(pool, time.Duration(lastsLonger*float64(mine)), s.use, s.now)
		if len(longer) == 0 {
			return account.Account{}, ""
		}
		return longest(longer, working, s.now), reason
	}
	if s.pinned || len(pool) == 0 {
		return account.Account{}, ""
	}
	if a.Settings.Switching == account.SwitchingOff {
		if len(enough) > 0 {
			return top(enough, s.use, s.now), "taken out of switching"
		}
		return longest(pool, working, s.now), "taken out of switching"
	}
	if len(enough) == 0 {
		return account.Account{}, ""
	}
	target := top(enough, s.use, s.now)
	// A clock that was set back must not keep the accounts from being balanced.
	rested := s.now.Sub(s.since)
	switch {
	case a.Settings.Switching != target.Settings.Switching:
		// An automatic account whose query failed is not left for a reserve.
		if target.Settings.Switching == account.SwitchingAuto {
			return target, "reserve no longer needed"
		}
	case rested >= 0 && rested < restBetween:
	default:
		gained := (turn(target, s.use, false, s.now) - turn(a, s.use, true, s.now)) / sevenDayStep
		// No other account is tried in its place: trying one would leave more
		// requests unserved when quota runs short.
		if t := sevenDayOf(target, s.now); min(t.room, mostSevenDay*t.left.Minutes()) < leastRoom {
			gained = min(gained, 0)
		}
		relieved := (lacking(a, s.use, s.now) - lacking(target, s.use, s.now)) / fiveHourStep
		switch {
		case gained+relieved < 1:
		case gained >= relieved:
			return target, "balance of the 7 days"
		default:
			return target, "balance of the 5 hours"
		}
	}
	return account.Account{}, ""
}
