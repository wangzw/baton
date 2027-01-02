package poll

import (
	"math"
	"slices"
	"time"

	"github.com/wangzw/baton/internal/account"
)

// ForecastSpan is how far back the readings go that Forecasts needs.
const ForecastSpan = sevenDays

const (
	// enoughOf is the part of the hours of a forecast that the readings must
	// cover.
	enoughOf = 0.75
	// tooEarly is the part of the hours by which a reading may precede them and
	// still tell, together with the next one, the use at their beginning.
	tooEarly = 0.25
)

// forecastHours are the hours of the latest use that a forecast is made from.
var forecastHours = [...]int{1, 3, 5}

// Forecast is what the mean use of the last Hours says about the quota of an
// account, or of the accounts of a group together. An outlook is nil when the
// readings do not tell it.
type Forecast struct {
	Hours              int
	FiveHour, SevenDay *Outlook
}

// Outlook is how one quota goes on at a mean use.
type Outlook struct {
	// PerHour is the use in percentage points an hour.
	PerHour float64
	// RunsOut is when the quota is used up and its reset must be waited for:
	// now when that is so already, and the zero time when it is not so before
	// every window of the quota has reset once.
	RunsOut time.Time
}

// Forecasts reads from the readings of the last ForecastSpan, in the order
// Store.Readings returns them, what the mean use of the last 1, 3 and 5 hours
// says about each account, by its ID, and about the accounts of group
// together. Without a group it returns no forecast of a group. active is the
// Dir of the account in use.
//
// The use of an account is all that its readings show, whoever used it. That
// of its 7 days is taken from that of its 5 hours, because the readings are
// whole points and those of the 7 days change too slowly to tell the use of an
// hour. An account with a sign-in is used up at its limits, one with a token
// when nothing of its quota is left.
//
// A forecast plays the use forward: the 7 days are used only while the 5 hours
// have room, and a window begins anew with the first use after its reset. The
// accounts of a group are those that baton may change to and the one in use.
// Their use is theirs and that of the sessions on any other account, and they
// are used one after the other, first the one whose quota resets first. Of an
// account whose use is not known, none is counted, and an outlook is then
// given only when the quota runs out all the same.
func Forecasts(accounts []account.Account, readings []account.Reading, group, active string, now time.Time) (map[int64][]Forecast, []Forecast) {
	taken := map[int64][]account.Reading{}
	for _, of := range byAccount(readings) {
		// A reading from after now was taken before the clock was set back, and
		// one without the 5 hours says nothing about their use.
		taken[of[0].AccountID] = slices.DeleteFunc(slices.Clone(of), func(r account.Reading) bool {
			return r.TakenAt > now.Unix() || r.FiveHourUsed == nil || r.FiveHourResetsAt == nil
		})
	}
	costs := costsOf(accounts, taken)
	each := make(map[int64][]Forecast, len(accounts))
	for _, a := range accounts {
		own := make([]Forecast, len(forecastHours))
		for i, hours := range forecastHours {
			own[i].Hours = hours
			perHour, known := spent(taken[a.ID], time.Duration(hours)*time.Hour, false, now)
			if known && a.FiveHourUsed != nil && a.SevenDayUsed != nil {
				tanks := []tank{tankOf(a, perHour, costs[a.ID], now)}
				own[i].FiveHour = outlook(tanks, perHour, perHour, ofFive, now)
				own[i].SevenDay = outlook(tanks, perHour, perHour*costs[a.ID], ofSeven, now)
			}
		}
		each[a.ID] = own
	}
	if group == "" {
		return each, nil
	}

	together := make([]Forecast, len(forecastHours))
	for i, hours := range forecastHours {
		together[i].Hours = hours
		var tanks []tank
		var perHour, perWeek float64
		known := true
		for _, a := range accounts {
			if !eligible(a, group, now) || a.Settings.Switching == account.SwitchingOff || !ready(a, now) && a.Dir != active {
				// The sessions go on with what they used of an account that baton
				// does not change to.
				elsewhere, _ := spent(taken[a.ID], time.Duration(hours)*time.Hour, true, now)
				perHour, perWeek = perHour+elsewhere, perWeek+elsewhere*costs[a.ID]
				continue
			}
			own := 0.0
			if of := each[a.ID][i].FiveHour; of != nil {
				own = of.PerHour
			} else {
				known = false
			}
			if a.FiveHourUsed == nil || a.SevenDayUsed == nil {
				continue
			}
			perHour, perWeek = perHour+own, perWeek+own*costs[a.ID]
			tanks = append(tanks, tankOf(a, own, costs[a.ID], now))
		}
		if len(tanks) == 0 {
			continue
		}
		if of := outlook(tanks, perHour, perHour, ofFive, now); known || !of.RunsOut.IsZero() {
			together[i].FiveHour = of
		}
		if of := outlook(tanks, perHour, perWeek, ofSeven, now); known || !of.RunsOut.IsZero() {
			together[i].SevenDay = of
		}
	}
	return each, together
}

// spent is how many points of its 5 hours an hour the account used over the
// last span, from its readings in the order they were taken, or with inUse
// only while the sessions used it. It is not known when the readings cover
// less than enoughOf the span; with inUse it is the mean over all of the span.
func spent(taken []account.Reading, span time.Duration, inUse bool, now time.Time) (perHour float64, known bool) {
	from := now.Add(-span)
	var points float64
	var first, last time.Time
	for i := 1; i < len(taken); i++ {
		p, q := taken[i-1], taken[i]
		began, ended := time.Unix(p.TakenAt, 0), time.Unix(q.TakenAt, 0)
		if !ended.After(from) || !ended.After(began) {
			continue
		}
		if float64(from.Sub(began)) > tooEarly*float64(span) {
			// Two readings that far apart do not tell when the use was.
			continue
		}
		// What a window that began anew shows was used since it began.
		usedFrom := began
		if distance(*p.FiveHourResetsAt, *q.FiveHourResetsAt) > int64(sameWindow.Seconds()) {
			if anew := time.Unix(*q.FiveHourResetsAt, 0).Add(-fiveHours); anew.After(usedFrom) && anew.Before(ended) {
				usedFrom = anew
			}
		}
		// Of two readings around the beginning of the span, the use counts as
		// far as its time lies in the span.
		part := 1.0
		if usedFrom.Before(from) {
			part = ended.Sub(from).Seconds() / ended.Sub(usedFrom).Seconds()
		}
		if !inUse || q.InUse {
			points += part * grown(p.FiveHourUsed, p.FiveHourResetsAt, q.FiveHourUsed, q.FiveHourResetsAt)
		}
		if first.IsZero() {
			first = began
			if began.Before(from) {
				first = from
			}
		}
		last = ended
	}
	if inUse {
		return points / span.Hours(), true
	}
	if last.Sub(first).Seconds() < enoughOf*span.Seconds() {
		return 0, false
	}
	return points / last.Sub(first).Hours(), true
}

// costsOf is how many points of its 7 days a point of its 5 hours costs each
// account, by its ID, from the readings between which neither window began
// anew. Until those of an account cover ratioAfter points of the 5 hours, it
// is what the readings of all accounts tell, and usualRatio until these do.
func costsOf(accounts []account.Account, taken map[int64][]account.Reading) map[int64]float64 {
	anew := func(before, after *int64) bool {
		return before == nil || after == nil || distance(*before, *after) > int64(sameWindow.Seconds())
	}
	type sum struct{ five, seven float64 }
	own, all := map[int64]sum{}, sum{}
	for id, readings := range taken {
		var of sum
		for i := 1; i < len(readings); i++ {
			p, q := readings[i-1], readings[i]
			if anew(p.FiveHourResetsAt, q.FiveHourResetsAt) || anew(p.SevenDayResetsAt, q.SevenDayResetsAt) {
				continue
			}
			of.five += grown(p.FiveHourUsed, p.FiveHourResetsAt, q.FiveHourUsed, q.FiveHourResetsAt)
			of.seven += grown(p.SevenDayUsed, p.SevenDayResetsAt, q.SevenDayUsed, q.SevenDayResetsAt)
		}
		own[id], all = of, sum{all.five + of.five, all.seven + of.seven}
	}
	costs := make(map[int64]float64, len(accounts))
	for _, a := range accounts {
		switch of := own[a.ID]; {
		case of.five >= ratioAfter:
			costs[a.ID] = of.seven / of.five
		case all.five >= ratioAfter:
			costs[a.ID] = all.seven / all.five
		default:
			costs[a.ID] = usualRatio
		}
	}
	return costs
}

// The quotas of an account, in the order of its meters.
const (
	ofFive = iota
	ofSeven
)

// tank is what an account can give: the room in its 5 hours and in its 7 days,
// and how many points of the 7 days a point of the 5 hours costs it.
type tank struct {
	meters [2]meter
	cost   float64
}

// meter is one window of a quota, with times in hours from now. A window that
// does not run begins with its next use and has all of its limit as room. While
// it runs, its limit rises by rises points an hour.
type meter struct {
	room, limit float64
	rises       float64
	runs        bool
	ends        float64
	length      float64
}

// due is when the window ends, or would if it began at t.
func (m meter) due(t float64) float64 {
	if m.runs {
		return m.ends
	}
	return t + m.length
}

// tankOf is the account as it is now, after perHour points of its 5 hours an
// hour since its quota was read.
func tankOf(a account.Account, perHour, cost float64, now time.Time) tank {
	all := func(time.Duration) float64 { return 100 }
	five, seven := all, all
	if a.Auth == account.AuthOAuth {
		five, seven = func(time.Duration) float64 { return a.Settings.LimitOfFiveHours() }, a.Settings.LimitOfSevenDays
	}
	since := perHour * max(now.Sub(time.Unix(a.FetchedAt, 0)).Hours(), 0)
	// limit is the limit that holds while the window resets in the given time.
	meterOf := func(used *float64, resetsAt *int64, limit func(time.Duration) float64, since float64, length time.Duration) meter {
		begins := max(limit(length), 0)
		m := meter{room: begins, limit: begins, rises: (limit(0) - limit(length)) / length.Hours(), length: length.Hours()}
		if used != nil && resetsAt != nil && now.Unix() < *resetsAt {
			left := time.Unix(*resetsAt, 0).Sub(now)
			m.room, m.runs, m.ends = max(limit(left)-*used-since, 0), true, left.Hours()
		}
		return m
	}
	return tank{cost: cost, meters: [2]meter{
		ofFive:  meterOf(a.FiveHourUsed, a.FiveHourResetsAt, five, since, fiveHours),
		ofSeven: meterOf(a.SevenDayUsed, a.SevenDayResetsAt, seven, since*cost, sevenDays),
	}}
}

// outlook is how the quota which goes on for the tanks at perHour points of
// the 5 hours an hour, of which shown are the points of that quota.
func outlook(tanks []tank, perHour, shown float64, which int, now time.Time) *Outlook {
	of := &Outlook{PerHour: shown}
	if after, waits := play(tanks, perHour, which); waits {
		of.RunsOut = now.Add(time.Duration(after * float64(time.Hour)))
	}
	return of
}

// play uses the tanks at perHour points of the 5 hours an hour: always the one
// with room in both quotas whose window of the quota which ends first, so that
// what lapses first is used first, and the first of those that end together.
// It returns after how many hours none has room and the first to have some
// again waits for a reset of that quota, and false when that does not happen
// before each window of it has reset once.
func play(tanks []tank, perHour float64, which int) (float64, bool) {
	// Room that is used up at the moment of its reset is not waited for.
	const tiny = 1e-9
	tanks = slices.Clone(tanks)
	horizon := 0.0
	for _, k := range tanks {
		horizon = max(horizon, k.meters[which].due(0))
	}
	// Every step ends with a reset, an empty meter or the horizon, so the
	// steps are few; the bound only guards against a mistake in them.
	for t, steps := 0.0, 0; t < horizon-tiny && steps < 100_000; steps++ {
		serving := -1
		for i := range tanks {
			k := &tanks[i]
			for m := range k.meters {
				if w := &k.meters[m]; w.runs && w.ends <= t+tiny {
					w.room, w.runs = w.limit, false
				}
			}
			if k.meters[ofFive].room <= tiny || k.meters[ofSeven].room <= tiny {
				continue
			}
			if serving < 0 || k.meters[which].due(t) < tanks[serving].meters[which].due(t) {
				serving = i
			}
		}
		if serving < 0 {
			// The first tank to have room again, and the quota it waits for last.
			// One that is left at nothing waits for that quota for ever.
			again, last := math.Inf(1), -1
			for _, k := range tanks {
				at, quota := t, -1
				for m, w := range k.meters {
					if w.room > tiny {
						continue
					}
					ends := math.Inf(1)
					if w.runs {
						ends = w.ends
					}
					if ends >= at {
						at, quota = ends, m
					}
				}
				if at < again || last < 0 {
					again, last = at, quota
				}
			}
			if last == which || math.IsInf(again, 1) {
				return t, last == which
			}
			t = again
			continue
		}
		if perHour <= 0 {
			return 0, false
		}
		k := &tanks[serving]
		for m := range k.meters {
			if w := &k.meters[m]; !w.runs {
				w.runs, w.ends = true, t+w.length
			}
		}
		// A meter loses what is used of it, less what its limit rises.
		loses := [2]float64{ofFive: perHour - k.meters[ofFive].rises, ofSeven: perHour*k.cost - k.meters[ofSeven].rises}
		step := horizon - t
		for m, by := range loses {
			if by > 0 {
				step = min(step, k.meters[m].room/by)
			}
		}
		for _, any := range tanks {
			for _, w := range any.meters {
				if w.runs && w.ends > t+tiny {
					step = min(step, w.ends-t)
				}
			}
		}
		for i := range tanks {
			for m := range tanks[i].meters {
				switch w := &tanks[i].meters[m]; {
				case i == serving:
					w.room -= loses[m] * step
				case w.runs && w.room > tiny:
					// A meter without room stays so until its reset: what its
					// limit gives back would be used a point at a time.
					w.room += w.rises * step
				}
			}
		}
		t += step
	}
	return 0, false
}
