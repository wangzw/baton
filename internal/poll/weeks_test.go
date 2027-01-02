package poll

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wangzw/baton/internal/account"
)

const (
	minutesOfFiveHours, minutesOfAWeek = 300, 7 * 24 * 60
	// sevenPerFive is how many points of the 7 days a point of the 5 hours costs
	// in the simulated service, as the readings of real accounts show, unless a
	// world says otherwise.
	sevenPerFive = 0.165
	// weekOfFive is the quota of the 7 days below the limit, in points of the 5
	// hours.
	weekOfFive = 95 / sevenPerFive
)

// world is a service whose accounts sessions use up, watched the way the daemon
// watches it: each minute the queries that are due, then a decision.
type world struct {
	accounts []account.Account
	group    string
	// perFive is how many points of the 7 days a point of the 5 hours costs.
	perFive float64
	// five and seven are the real use, of which a reading shows whole points.
	five, seven       []float64
	fiveEnd, sevenEnd []int
	readings          [][]account.Reading
	active, since     int
	// pinned says that a person chose the account in use.
	pinned bool
	use    use
	// failing is the part of the queries that fail, which chance decides.
	failing float64
	chance  *rand.Rand
	// unannounced, when set, changes the quota at the start of each minute the
	// way the service does without saying so.
	unannounced func(minute int)
}

// outcome is what happened from the minute counting began.
type outcome struct {
	days                float64
	changes, mostInHour int
	// queries are those of the account in use, and others those of the rest.
	queries, others int
	// stops are the times the sessions ran out of quota, and stalled the minutes
	// they were without. Needless stops had another account with at least 5 and 2
	// points of room below its limits, and lesser ones with at least 1 and 1.
	stops, needless, lesser, stalled int
	// unused are the minutes without quota while another account had at least 5
	// and 2 points of room.
	unused int
	// used is the mean of what each account had used when its 7 days reset.
	used    []float64
	visited []bool
	// lapsed is the quota of the 7 days that accounts had left below their limit
	// at their reset and that could have taken use of the sessions which went to
	// an account that resets later.
	lapsed float64
}

func at(minute int) time.Time { return start.Add(time.Duration(minute) * time.Minute) }

// newWorld makes accounts whose 7 days reset at the given minutes and whose 5
// hours do not begin together. The first account of group is in use.
func newWorld(group string, settings []account.Settings, sevenEnd []int) *world {
	n := len(settings)
	w := &world{
		group: group, perFive: sevenPerFive, five: make([]float64, n), seven: make([]float64, n),
		fiveEnd: make([]int, n), sevenEnd: slices.Clone(sevenEnd), readings: make([][]account.Reading, n),
		chance: rand.New(rand.NewPCG(99, 1)),
	}
	for i, s := range settings {
		name := string(rune('a' + i))
		w.accounts = append(w.accounts, account.Account{
			ID: int64(i + 1), Name: name, Dir: name, Auth: account.AuthOAuth, Status: account.StatusOK, Settings: s,
			AttemptedAt: at(-60).Unix(),
		})
		w.fiveEnd[i] = 1 + minutesOfFiveHours*(2*i+1)/(2*n)
	}
	w.active = slices.IndexFunc(settings, func(s account.Settings) bool { return s.Group == group })
	return w
}

func (w *world) spend(i, minute int, points float64) {
	if w.fiveEnd[i] == 0 {
		w.fiveEnd[i] = minute + minutesOfFiveHours
	}
	if w.sevenEnd[i] == 0 {
		w.sevenEnd[i] = minute + minutesOfAWeek
	}
	w.five[i] += points
	w.seven[i] += points * w.perFive
}

// left is how many points of the 5 hours the account can still give.
func (w *world) left(i int) float64 {
	return max(min(100-w.five[i], (100-w.seven[i])/w.perFive), 0)
}

// limits are the limits of the account that hold in that minute.
func (w *world) limits(i, minute int) (five, seven float64) {
	left := minutesOfAWeek
	if w.sevenEnd[i] != 0 {
		left = max(w.sevenEnd[i]-minute, 0)
	}
	s := w.accounts[i].Settings
	return s.LimitOfFiveHours(), s.LimitOfSevenDays(time.Duration(left) * time.Minute)
}

// roomFor reports whether an account other than the one the sessions use, and
// which baton may use, has that much room below its limits in that minute.
func (w *world) roomFor(serving, minute int, five, seven float64) bool {
	for i, a := range w.accounts {
		s := a.Settings
		fiveLimit, sevenLimit := w.limits(i, minute)
		if i != serving && s.Group == w.group && s.Switching != account.SwitchingOff &&
			w.five[i] <= fiveLimit-five && w.seven[i] <= sevenLimit-seven {
			return true
		}
	}
	return false
}

// sooner returns the account that baton may use by itself whose 7 days reset
// first, at least an hour before those of the one the sessions use, and which
// had room for that use on top of five and seven, or -1. five and seven are
// what each account could have taken before, in points of the 5 hours.
func (w *world) sooner(serving, minute int, given float64, five, seven []float64) int {
	first := -1
	for i, a := range w.accounts {
		s := a.Settings
		if i == serving || s.Group != w.group || s.Switching != account.SwitchingAuto || w.sevenEnd[i] == 0 {
			continue
		}
		before := w.sevenEnd[serving] == 0 || w.sevenEnd[i]+60 <= w.sevenEnd[serving]
		fiveLimit, sevenLimit := w.limits(i, minute)
		fits := w.five[i]+five[i]+given <= fiveLimit && w.seven[i]+(seven[i]+given)*w.perFive <= sevenLimit
		if before && fits && (first < 0 || w.sevenEnd[i] < w.sevenEnd[first]) {
			first = i
		}
	}
	return first
}

// query is one query of the account, which ends five seconds into the minute.
func (w *world) query(i, minute int) {
	a := &w.accounts[i]
	a.AttemptedAt = at(minute).Unix() + 5
	if w.failing > 0 && w.chance.Float64() < w.failing {
		a.Status, a.Failures = account.StatusError, a.Failures+1
		return
	}
	a.Status, a.Failures, a.FetchedAt = account.StatusOK, 0, at(minute).Unix()
	w.spend(i, minute, 0)
	five, seven := math.Floor(w.five[i]), math.Floor(w.seven[i])
	fiveReset, sevenReset := at(w.fiveEnd[i]).Unix(), at(w.sevenEnd[i]).Unix()
	a.FiveHourUsed, a.FiveHourResetsAt, a.SevenDayUsed, a.SevenDayResetsAt = &five, &fiveReset, &seven, &sevenReset
	kept := w.readings[i]
	for len(kept) > 0 && kept[0].TakenAt < at(minute-minutesOfAWeek).Unix() {
		kept = kept[1:]
	}
	w.readings[i] = append(kept, account.Reading{
		AccountID: a.ID, TakenAt: at(minute).Unix(), InUse: i == w.active,
		FiveHourUsed: &five, FiveHourResetsAt: &fiveReset, SevenDayUsed: &seven, SevenDayResetsAt: &sevenReset,
	})
}

// passTime updates the rates of the sessions for readings that became too old.
// What the use of the week says changes too little between two readings to be
// worth the time of measuring it each minute.
func (w *world) passTime(now time.Time) {
	since := now.Add(-steadyWindow - longestGap).Unix()
	latest := make([][]account.Reading, len(w.readings))
	for i, taken := range w.readings {
		from := len(taken)
		for from > 0 && taken[from-1].TakenAt >= since {
			from--
		}
		latest[i] = taken[from:]
	}
	u := measure(latest, now)
	w.use.fiveHour, w.use.sevenDay, w.use.steady = u.fiveHour, u.fiveHour*w.use.ratio, u.steady
}

// comesBack is how many times a day the service gives an account quota back at
// a moment it does not announce.
type comesBack struct {
	// fiveHours and sevenDays begin that window anew before its reset, and all
	// does so with both windows of every account at once.
	fiveHours, sevenDays, all float64
	// part lowers what is used of both windows, which keep their resets.
	part float64
}

// giveBack makes the service give quota back by chance.
func (w *world) giveBack(often comesBack, seed uint64) {
	random := rand.New(rand.NewPCG(seed, 5))
	hit := func(aDay float64) bool { return random.Float64() < aDay/1440 }
	w.unannounced = func(int) {
		if hit(often.all) {
			for i := range w.accounts {
				w.five[i], w.fiveEnd[i], w.seven[i], w.sevenEnd[i] = 0, 0, 0, 0
			}
		}
		for i := range w.accounts {
			if hit(often.fiveHours) {
				w.five[i], w.fiveEnd[i] = 0, 0
			}
			if hit(often.sevenDays) {
				w.seven[i], w.sevenEnd[i] = 0, 0
			}
			if hit(often.part) {
				w.five[i] *= 0.3 + 0.6*random.Float64()
				w.seven[i] *= 0.3 + 0.6*random.Float64()
			}
		}
	}
}

// run lets sessions ask for demand, in points of the 5 hours a minute, and
// counts what happens from the minute from on.
func (w *world) run(demand []float64, from int) outcome {
	out := outcome{
		days: float64(len(demand)-from) / 1440, used: make([]float64, len(w.accounts)), visited: make([]bool, len(w.accounts)),
	}
	resets := make([]float64, len(w.accounts))
	// What each account could have taken of the use of the sessions that went to
	// an account whose 7 days reset later: in its 5 hours and in its 7 days so
	// far, in points of the 5 hours.
	couldFive, couldSeven := make([]float64, len(w.accounts)), make([]float64, len(w.accounts))
	defer func() {
		for i := range out.used {
			out.used[i] /= max(resets[i], 1)
		}
	}()
	// The sessions go on with the account they had for a minute after a change.
	serving, follow := w.active, -1
	stalled, changed := false, []int{}
	for minute, asked := range demand {
		now := at(minute)
		for i := range w.accounts {
			if w.fiveEnd[i] != 0 && minute >= w.fiveEnd[i] {
				w.five[i], w.fiveEnd[i], couldFive[i] = 0, 0, 0
			}
			if w.sevenEnd[i] != 0 && minute >= w.sevenEnd[i] {
				if minute >= from {
					out.used[i], resets[i] = out.used[i]+w.seven[i], resets[i]+1
					_, limit := w.limits(i, minute)
					out.lapsed += min(max(limit-w.seven[i], 0), couldSeven[i]*w.perFive)
				}
				w.seven[i], w.sevenEnd[i], couldSeven[i] = 0, 0, 0
			}
		}
		if w.unannounced != nil {
			fiveEnd, sevenEnd := slices.Clone(w.fiveEnd), slices.Clone(w.sevenEnd)
			w.unannounced(minute)
			for i := range w.accounts {
				if w.fiveEnd[i] != fiveEnd[i] {
					couldFive[i] = 0
				}
				if w.sevenEnd[i] != sevenEnd[i] {
					couldSeven[i] = 0
				}
			}
		}
		if follow >= 0 && minute >= follow {
			serving, follow = w.active, -1
		}
		out.visited[serving] = true
		if given := min(asked, w.left(serving)); asked > 0 {
			if given > 0 {
				if i := w.sooner(serving, minute, given, couldFive, couldSeven); i >= 0 {
					couldFive[i], couldSeven[i] = couldFive[i]+given, couldSeven[i]+given
				}
				w.spend(serving, minute, given)
			}
			if short := given < asked; short && minute >= from {
				out.stalled++
				if w.roomFor(serving, minute, 5, 2) {
					out.unused++
				}
				if !stalled {
					out.stops++
					switch {
					case w.roomFor(serving, minute, 5, 2):
						out.needless++
					case w.roomFor(serving, minute, 1, 1):
						out.lesser++
					}
				}
			}
			stalled = given < asked
		}

		fresh := false
		w.passTime(now)
		taken := make(map[int64][]account.Reading, len(w.accounts))
		for i, a := range w.accounts {
			taken[a.ID] = w.readings[i]
		}
		paces := schedule(w.accounts, taken, w.accounts[w.active].Dir, w.group, w.use, now)
		for i := range w.accounts {
			if !due(w.accounts[i], paces[w.accounts[i].ID], now.Add(early)) {
				continue
			}
			w.query(i, minute)
			fresh = true
			switch {
			case minute < from:
			case i == w.active:
				out.queries++
			default:
				out.others++
			}
		}
		if fresh {
			w.use = measure(w.readings, now)
		}
		target, reason := decide(situation{
			accounts: w.accounts, active: w.accounts[w.active].Dir, group: w.group, pinned: w.pinned,
			since: at(w.since), use: w.use, now: now,
		})
		if reason == "" {
			continue
		}
		w.active = slices.IndexFunc(w.accounts, func(a account.Account) bool { return a.Dir == target.Dir })
		w.since, w.pinned, follow = minute, false, minute+2
		if minute >= from {
			out.changes++
			changed = append(slices.DeleteFunc(changed, func(m int) bool { return minute-m >= 60 }), minute)
			out.mostInHour = max(out.mostInHour, len(changed))
		}
	}
	return out
}

// work returns what sessions ask for each minute of the given days, in points
// of the 5 hours: three blocks on weekdays and one at the weekend, with idle,
// light and medium stretches and short bursts. The mean is 811 points a week
// and 16 in a working hour, times scale.
func work(seed uint64, days int, scale float64) []float64 {
	random := rand.New(rand.NewPCG(seed, 1))
	demand := make([]float64, days*1440)
	left, perHour := 0, 0.0
	for minute := range demand {
		day, hour := (minute/1440)%7, float64(minute%1440)/60
		working := hour >= 15 && hour < 18
		if day < 5 {
			working = hour >= 9 && hour < 12 || hour >= 14 && hour < 18 || hour >= 20 && hour < 23
		}
		if left == 0 {
			left = 10 + random.IntN(31)
			switch kind := random.Float64(); {
			case kind < 0.20:
				perHour = 0
			case kind < 0.75:
				perHour = 5 + 10*random.Float64()
			case kind < 0.95:
				perHour = 20 + 20*random.Float64()
			default:
				perHour, left = 60+60*random.Float64(), 10+random.IntN(11)
			}
		}
		left--
		if working {
			demand[minute] = perHour * scale / 60
		}
	}
	return demand
}

func spread(n int) []int {
	ends := make([]int, n)
	for i := range ends {
		ends[i] = int(minutesOfAWeek * (float64(i) + 0.3) / float64(n))
	}
	return ends
}

func alike(n int) []account.Settings {
	return slices.Repeat([]account.Settings{account.DefaultSettings()}, n)
}

// TestWeeksOfUse checks over simulated weeks that the accounts are not far
// apart in what they have used at their resets while there is quota to spare,
// that the sessions do not run out while another account has room, also when
// the 5 hours or the 7 days are too few for them, and that the account in use
// does not change often.
func TestWeeksOfUse(t *testing.T) {
	const warmUp = 7 * 1440
	for name, test := range map[string]struct {
		accounts int
		// week is the use of a week as a part of what the accounts have of their 7
		// days. With hour set, the 7 days are used to 60% and a working hour asks
		// for that part of what the accounts give of their 5 hours in an hour.
		week, hour float64
		days       int
		seeds      []uint64
		// The most changes a day and in one hour, the most minutes a day without
		// quota, how far apart two accounts may be in what they have used of their
		// 7 days at the reset, and the least of it.
		aDay    float64
		anHour  int
		stalled float64
		apart   float64
		atLeast float64
	}{
		"two accounts with quota to spare":  {2, 0.6, 0, 14, []uint64{1, 2}, 1, 2, 0, 38, 0},
		"five accounts with quota to spare": {5, 0.6, 0, 21, []uint64{1, 24, 30}, 6, 4, 0, 32, 0},
		"more use than three accounts have": {3, 1.8, 0, 14, []uint64{1, 2}, 4, 6, 400, 10, 90},
		"5 hours too few for two accounts":  {2, 0, 1.4, 21, []uint64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, 8, 7, 8.5, 25, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			results := make([]outcome, len(test.seeds))
			var runs sync.WaitGroup
			for i, seed := range test.seeds {
				runs.Go(func() {
					w := newWorld(account.DefaultGroup, alike(test.accounts), spread(test.accounts))
					scale := test.week * weekOfFive * float64(test.accounts) / 811
					if test.hour > 0 {
						// An account gives 18 points of its 5 hours in an hour.
						scale = test.hour * 18 * float64(test.accounts) / 16
						w.perFive = 0.6 * 95 * float64(test.accounts) / (811 * scale)
					}
					results[i] = w.run(work(seed, test.days, scale), warmUp)
				})
			}
			runs.Wait()
			var total outcome
			lowest, apart := 100.0, 0.0
			for _, got := range results {
				total.days, total.changes, total.queries = total.days+got.days, total.changes+got.changes, total.queries+got.queries
				total.others += got.others
				total.stops, total.needless, total.lesser, total.stalled = total.stops+got.stops, total.needless+got.needless, total.lesser+got.lesser, total.stalled+got.stalled
				total.mostInHour = max(total.mostInHour, got.mostInHour)
				lowest, apart = min(lowest, slices.Min(got.used)), max(apart, slices.Max(got.used)-slices.Min(got.used))
			}
			perDay, stalled := float64(total.changes)/total.days, float64(total.stalled)/total.days
			t.Logf("%.2f changes a day, %d in one hour; %d stops, of which %d and %d with room elsewhere, %.1f minutes a day without quota; 7 days used %.0f at least and %.0f apart; %.0f queries of the account in use and %.0f of the others a day",
				perDay, total.mostInHour, total.stops, total.needless, total.lesser, stalled, lowest, apart, float64(total.queries)/total.days, float64(total.others)/total.days)
			if (total.needless+total.lesser)*10 > total.stops {
				t.Errorf("of %d stops, %d had 5 points of room elsewhere and %d had 1", total.stops, total.needless, total.lesser)
			}
			if stalled > test.stalled {
				t.Errorf("%.1f minutes a day without quota, want at most %.1f", stalled, test.stalled)
			}
			if perDay > test.aDay || total.mostInHour > test.anHour {
				t.Errorf("%.2f changes a day and %d in one hour, want at most %.0f and %d", perDay, total.mostInHour, test.aDay, test.anHour)
			}
			if apart > test.apart || lowest < test.atLeast {
				t.Errorf("the accounts used at least %.0f of their 7 days and up to %.0f apart, want at least %.0f and at most %.0f apart", lowest, apart, test.atLeast, test.apart)
			}
		})
	}
}

// TestLastPointsBeforeTheReset checks that sessions which use an account that
// may use all of its 7 days, because no limit was set and they reset soon or
// because its limit was set to 100, do not stop while another account has
// room: at any steady rate they leave it before the service refuses them.
func TestLastPointsBeforeTheReset(t *testing.T) {
	for _, limit := range []float64{0, 100} {
		for _, hours := range []int{1, 2, 4, 6, 12, 24, 48} {
			for _, rate := range []float64{0.1, 0.2, 0.3, 0.5, 0.8, 1, 1.2, 1.5, 2, 2.5, 3, 4, 6} {
				for _, part := range []float64{0, 0.25, 0.5, 0.75} {
					settings := alike(2)
					settings[0].SevenDayLimit = limit
					w := newWorld(account.DefaultGroup, settings, []int{hours * 60, 6 * 1440})
					// The account is in use from 4 points below the service's
					// limit, so that the rate is known at the last ones, and
					// for nothing but its limits.
					w.seven[0], w.seven[1] = 96+part, 50
					w.pinned = true
					// Long enough to use those points, and not so long that the 5
					// hours of both accounts run out.
					minutes := min(hours*60-1, int(170/rate), int(4.5/w.perFive/rate)+30)
					out := w.run(slices.Repeat([]float64{rate}, minutes), 0)
					if out.needless+out.lesser > 0 {
						t.Errorf("limit %v, %d hours before the reset at %.1f points a minute, from %.2f: %d stops while the other account had room, %d minutes without quota",
							limit, hours, rate, 96+part, out.needless+out.lesser, out.stalled)
					}
				}
			}
		}
	}
}

// TestQuotaThatLapsesFirstIsUsedFirst checks over simulated weeks, in which the
// sessions use 30% of the quota of nine accounts and five of them reset within
// a day, that the quota which lapses although it could have taken use that
// went to an account that resets later stays within a bound.
func TestQuotaThatLapsesFirstIsUsedFirst(t *testing.T) {
	const warmUp, days, accounts = 7 * 1440, 14, 9
	// The minutes of the week at which the 7 days of the accounts reset.
	ends := []int{5820, 5940, 6300, 6660, 7080, 8640, 120, 1620, 1860}
	seeds := []uint64{1, 2}
	results := make([]outcome, len(seeds))
	var runs sync.WaitGroup
	for i, seed := range seeds {
		runs.Go(func() {
			w := newWorld(account.DefaultGroup, alike(accounts), ends)
			results[i] = w.run(work(seed, days, 0.3*weekOfFive*accounts/811), warmUp)
		})
	}
	runs.Wait()
	lapsed, weeks := 0.0, 0.0
	for _, got := range results {
		lapsed, weeks = lapsed+got.lapsed, weeks+got.days/7
	}
	perWeek := lapsed / accounts / weeks
	t.Logf("%.1f points of the 7 days of an account lapsed a week that could have taken use which went to an account that resets later", perWeek)
	if perWeek > 21 {
		t.Errorf("%.1f points of the 7 days of an account lapsed a week that could have taken use which went to an account that resets later, want at most 21", perWeek)
	}
}

// TestSuddenBursts checks that a burst of many sessions does not run the account
// in use out of quota while another has room: also after no use at all, when a
// person chose it, when
// the other is a reserve, when its 5 hours reset during the burst, and when
// some queries fail.
func TestSuddenBursts(t *testing.T) {
	const trials = 300
	for name, test := range map[string]struct {
		pinned, reserve, nearReset, idle bool
		failing                          float64
		// most is the most trials that may end with a needless stop.
		most int
	}{
		"plain":               {false, false, false, false, 0, 0},
		"after no use":        {false, false, false, true, 0, 0},
		"chosen by a person":  {true, false, false, false, 0, 0},
		"followed by reserve": {false, true, false, false, 0, 0},
		"reset in the burst":  {false, false, true, false, 0, trials / 60},
		"one query in 50 bad": {false, false, false, false, 0.02, trials / 60},
		"one query in 10 bad": {false, false, false, false, 0.10, trials / 15},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewPCG(7, 1))
			needless := 0
			for range trials {
				settings := alike(2)
				if test.reserve {
					settings[1].Switching = account.SwitchingReserve
				}
				w := newWorld(account.DefaultGroup, settings, []int{5000, 6000})
				w.pinned, w.failing, w.chance = test.pinned, test.failing, rand.New(rand.NewPCG(random.Uint64(), 3))
				w.five[0], w.fiveEnd[0] = 40+48*random.Float64(), 60+random.IntN(220)
				w.five[1], w.fiveEnd[1] = 30*random.Float64(), 60+random.IntN(220)
				if test.nearReset {
					w.fiveEnd[0] = 35 + random.IntN(10)
				}
				w.seven[0], w.seven[1] = 30, 30
				calm, burst := (5+25*random.Float64())/60, (150+250*random.Float64())/60
				if test.idle {
					calm = 0
				}
				demand := slices.Concat(slices.Repeat([]float64{calm}, 30), slices.Repeat([]float64{burst}, 20), slices.Repeat([]float64{calm}, 10))
				if w.run(demand, 0).needless > 0 {
					needless++
				}
			}
			t.Logf("%d of %d bursts stopped the sessions while the other account had room", needless, trials)
			if needless > test.most {
				t.Errorf("%d of %d bursts stopped the sessions while the other account had room, want at most %d", needless, trials, test.most)
			}
		})
	}
}

// TestQuotaThatComesBack checks over simulated weeks in which the service resets
// windows early and gives quota back without announcing it, that the sessions
// are not without quota while another account has room again, and that the
// account in use does not change often.
func TestQuotaThatComesBack(t *testing.T) {
	const warmUp, days = 7 * 1440, 14
	for name, test := range map[string]struct {
		accounts int
		// week is the use of a week as a part of what the accounts have of their 7
		// days.
		week  float64
		often comesBack
		seeds []uint64
		// The most changes a day and in one hour, and the most minutes a day
		// without quota: at all, and while another account had room.
		aDay            float64
		anHour          int
		stalled, unused float64
	}{
		"five accounts with quota to spare": {5, 0.6, comesBack{fiveHours: 2, sevenDays: 0.3, all: 0.15, part: 4}, []uint64{1, 24}, 6, 4, 0, 0},
		"more use than three accounts have": {3, 1.8, comesBack{fiveHours: 2, sevenDays: 0.3, all: 0.15}, []uint64{1, 2}, 10, 7, 80, 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			results := make([]outcome, len(test.seeds))
			var runs sync.WaitGroup
			for i, seed := range test.seeds {
				runs.Go(func() {
					w := newWorld(account.DefaultGroup, alike(test.accounts), spread(test.accounts))
					w.giveBack(test.often, seed)
					results[i] = w.run(work(seed, days, test.week*weekOfFive*float64(test.accounts)/811), warmUp)
				})
			}
			runs.Wait()
			var total outcome
			for _, got := range results {
				total.days, total.changes = total.days+got.days, total.changes+got.changes
				total.stalled, total.unused = total.stalled+got.stalled, total.unused+got.unused
				total.mostInHour = max(total.mostInHour, got.mostInHour)
			}
			perDay, stalled, unused := float64(total.changes)/total.days, float64(total.stalled)/total.days, float64(total.unused)/total.days
			t.Logf("%.2f changes a day, %d in one hour; %.1f minutes a day without quota, %.2f of them while another account had room", perDay, total.mostInHour, stalled, unused)
			if stalled > test.stalled || unused > test.unused {
				t.Errorf("%.1f minutes a day without quota, %.2f of them while another account had room, want at most %.1f and %.2f", stalled, unused, test.stalled, test.unused)
			}
			if perDay > test.aDay || total.mostInHour > test.anHour {
				t.Errorf("%.2f changes a day and %d in one hour, want at most %.0f and %d", perDay, total.mostInHour, test.aDay, test.anHour)
			}
		})
	}
}

// TestAnAccountThatGetsRoomAgainIsUsed checks that sessions which are without
// quota, because every account is used up, go on within minutes after an
// account that is not in use got room again before its reset.
func TestAnAccountThatGetsRoomAgainIsUsed(t *testing.T) {
	const trials = 100
	for name, test := range map[string]struct {
		// used is what the account has used of its 5 hours after, and anew says
		// that the window begins anew.
		used float64
		anew bool
	}{
		"reset before its time": {0, true},
		"given back in part":    {60, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			random := rand.New(rand.NewPCG(11, 1))
			longest := 0
			for range trials {
				w := newWorld(account.DefaultGroup, alike(3), []int{5000, 6000, 7000})
				for i := range w.accounts {
					w.five[i], w.fiveEnd[i], w.seven[i] = 100, 200+random.IntN(80), 30
				}
				when, which := 40+random.IntN(30), 1+random.IntN(2)
				w.unannounced = func(minute int) {
					if minute != when {
						return
					}
					w.five[which] = test.used
					if test.anew {
						w.fiveEnd[which] = 0
					}
				}
				// The sessions are without quota from the first minute on.
				longest = max(longest, w.run(slices.Repeat([]float64{0.05}, 150), 0).stalled-when)
			}
			t.Logf("the sessions went on at most %d minutes after the account got room again", longest)
			// The account is queried within 5 minutes, and the sessions follow a
			// change 2 minutes later.
			if longest > 7 {
				t.Errorf("the sessions went on %d minutes after the account got room again, want at most 7", longest)
			}
		})
	}
}

// TestGroupsAreNeverCrossed checks over weeks of heavy use that baton stays in
// the group it began in and uses a reserve only there.
func TestGroupsAreNeverCrossed(t *testing.T) {
	settings := alike(5)
	settings[2].Switching = account.SwitchingReserve
	settings[3].Group, settings[4].Group = "company", "company"
	for group, inGroup := range map[string][]bool{
		account.DefaultGroup: {true, true, true, false, false},
		"company":            {false, false, false, true, true},
	} {
		t.Run(group, func(t *testing.T) {
			t.Parallel()
			w := newWorld(group, settings, spread(5))
			got := w.run(work(3, 7, 1.5*weekOfFive*2/811), 0)
			if !slices.Equal(got.visited, inGroup) {
				t.Errorf("accounts in use were %v, want %v", got.visited, inGroup)
			}
			if perDay := float64(got.changes) / got.days; perDay > 12 {
				t.Errorf("%.1f changes a day", perDay)
			}
		})
	}
}
