package poll

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vislake/speed/pkg/clock"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/quota"
)

type clockAt struct {
	clock.Clock
	at atomic.Int64
}

func (c *clockAt) Now() time.Time { return time.Unix(c.at.Load(), 0) }

type querier func(ctx context.Context, token string) (quota.Result, error)

func (q querier) Query(ctx context.Context, _, token string, _ bool) (quota.Result, error) {
	return q(ctx, token)
}

func result(used float64) quota.Result {
	return quota.Result{FiveHour: &quota.Window{UsedPercentage: used, ResetsAt: 9999999999}}
}

// with runs test against a store holding one account per name, each with the
// token "token-NAME" and last queried at second 1000.
func with(t *testing.T, q querier, names []string, test func(ctx context.Context, p *Poller, now *clockAt)) {
	t.Helper()
	h, err := assembly.Open(filepath.Join(t.TempDir(), "home"))
	if err != nil {
		t.Fatal(err)
	}
	now := &clockAt{Clock: clock.Real()}
	now.at.Store(1000)
	err = h.Run(context.Background(), assembly.Log{Level: "error", Format: "text"}, func(ctx context.Context, store *account.Store) error {
		for _, name := range names {
			if err := store.Create(ctx, name, "dir-"+name, account.Credential{Token: "token-" + name}, result(1), account.DefaultSettings(), now.Now()); err != nil {
				return err
			}
		}
		test(ctx, &Poller{Store: store, Querier: q, Dir: h.Accounts(), Clock: now}, now)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, ctx context.Context, p *Poller, name string) account.Account {
	t.Helper()
	a, err := p.Store.Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// bounded is a querier that says how long one of its queries takes at most.
type bounded struct {
	querier
	longest time.Duration
}

func (b bounded) Longest() time.Duration { return b.longest }

// TestAQueryAcrossAJumpOfTheClockFails checks that a query during which the
// clock went on by more than a query can take, as it does while the computer
// sleeps, counts as failed and leaves the quota and the readings as they were,
// and that a slow query within that time counts.
func TestAQueryAcrossAJumpOfTheClockFails(t *testing.T) {
	with(t, nil, []string{"a"}, func(ctx context.Context, p *Poller, now *clockAt) {
		jump := int64(8 * 3600)
		p.Querier = bounded{func(context.Context, string) (quota.Result, error) {
			now.at.Add(jump)
			return result(50), nil
		}, time.Minute}
		readings := func() int {
			all, err := p.Store.Readings(ctx, time.Unix(0, 0))
			if err != nil {
				t.Fatal(err)
			}
			return len(all)
		}
		if err := p.Refresh(ctx, get(t, ctx, p, "a")); err == nil || !strings.Contains(err.Error(), "the clock") {
			t.Errorf("a query across a jump of the clock: %v", err)
		}
		if a := get(t, ctx, p, "a"); a.Status != account.StatusError || *a.FiveHourUsed != 1 || readings() != 0 {
			t.Errorf("after a query across a jump of the clock: status %s, %v%% used, %d readings", a.Status, *a.FiveHourUsed, readings())
		}
		jump = 120
		if err := p.Refresh(ctx, get(t, ctx, p, "a")); err != nil {
			t.Errorf("a query of two minutes: %v", err)
		}
		if a := get(t, ctx, p, "a"); a.Status != account.StatusOK || *a.FiveHourUsed != 50 || readings() != 1 {
			t.Errorf("after a query of two minutes: status %s, %v%% used, %d readings", a.Status, *a.FiveHourUsed, readings())
		}
	})
}

func TestRunDueFollowsTheInterval(t *testing.T) {
	var queried []string
	q := func(_ context.Context, token string) (quota.Result, error) {
		queried = append(queried, token)
		return result(50), nil
	}
	with(t, q, []string{"a", "b"}, func(ctx context.Context, p *Poller, now *clockAt) {
		for _, step := range []struct {
			at   int64
			want int
		}{{1000 + 1799, 0}, {1000 + 1800, 2}, {1000 + 1860, 2}, {1000 + 3600, 4}} {
			now.at.Store(step.at)
			if err := p.RunDue(ctx, 30*time.Minute); err != nil {
				t.Fatal(err)
			}
			if len(queried) != step.want {
				t.Fatalf("at %d: queried %v, want %d queries", step.at, queried, step.want)
			}
		}
		if queried[0] != "token-a" || queried[1] != "token-b" {
			t.Errorf("tokens = %v", queried)
		}
		if a := get(t, ctx, p, "a"); *a.FiveHourUsed != 50 || a.FetchedAt != 4600 {
			t.Errorf("stored %v at %d", *a.FiveHourUsed, a.FetchedAt)
		}
	})
}

func TestAFailureKeepsTheQuotaAndBacksOff(t *testing.T) {
	calls := 0
	q := func(_ context.Context, token string) (quota.Result, error) {
		calls++
		if token == "token-a" {
			return quota.Result{}, errors.New("broken")
		}
		return result(2), nil
	}
	with(t, q, []string{"a", "b"}, func(ctx context.Context, p *Poller, now *clockAt) {
		now.at.Store(2800)
		_ = p.RunDue(ctx, 30*time.Minute)
		a := get(t, ctx, p, "a")
		if calls != 2 || a.Status != account.StatusError || a.LastError != "broken" || *a.FiveHourUsed != 1 || a.FetchedAt != 1000 {
			t.Fatalf("calls %d, account %+v", calls, a)
		}
		for _, step := range []struct {
			after int64
			want  int
		}{{299, 2}, {300, 3}, {300 + 599, 3}, {300 + 600, 4}} {
			now.at.Store(2800 + step.after)
			_ = p.RunDue(ctx, 30*time.Minute)
			if calls != step.want {
				t.Fatalf("%d s after the failure: %d calls, want %d", step.after, calls, step.want)
			}
		}
	})
}

func TestARejectedTokenStopsTheSchedule(t *testing.T) {
	calls := 0
	q := func(context.Context, string) (quota.Result, error) {
		calls++
		return quota.Result{}, fmt.Errorf("%w: 401", quota.ErrLoginRequired)
	}
	with(t, q, []string{"a"}, func(ctx context.Context, p *Poller, now *clockAt) {
		for _, at := range []int64{10000, 1000000} {
			now.at.Store(at)
			_ = p.RunDue(ctx, 30*time.Minute)
		}
		if a := get(t, ctx, p, "a"); calls != 1 || a.Status != account.StatusLoginRequired {
			t.Errorf("calls %d, status %s", calls, a.Status)
		}
	})
}

func TestConcurrentRefreshesShareOneQuery(t *testing.T) {
	var calls atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	q := func(context.Context, string) (quota.Result, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return result(9), nil
	}
	with(t, q, []string{"a"}, func(ctx context.Context, p *Poller, now *clockAt) {
		a := get(t, ctx, p, "a")
		now.at.Store(2000000)
		var group sync.WaitGroup
		refresh := func() {
			if err := p.Refresh(ctx, a); err != nil {
				t.Error(err)
			}
		}
		group.Go(refresh)
		<-entered
		group.Go(refresh)
		// The schedule skips an account that is being queried.
		if err := p.RunDue(ctx, time.Hour); err != nil {
			t.Error(err)
		}
		time.Sleep(200 * time.Millisecond)
		close(release)
		group.Wait()
		if calls.Load() != 1 {
			t.Errorf("%d queries ran, want 1", calls.Load())
		}
	})
}

func TestAResultForAReplacedTokenIsDropped(t *testing.T) {
	with(t, nil, []string{"a"}, func(ctx context.Context, p *Poller, now *clockAt) {
		old := get(t, ctx, p, "a")
		if err := p.Store.Replace(ctx, old, "dir-new", account.Credential{Token: "token-new"}, result(1), account.DefaultGroup, now.Now()); err != nil {
			t.Fatal(err)
		}
		if err := p.Store.SaveFailure(ctx, old, account.StatusLoginRequired, "401", now.Now()); err != nil {
			t.Fatal(err)
		}
		if a := get(t, ctx, p, "a"); a.Status != account.StatusOK || a.Token != "token-new" {
			t.Errorf("account = %+v", a)
		}
	})
}

func TestACancelledQueryIsNotAFailure(t *testing.T) {
	q := func(ctx context.Context, _ string) (quota.Result, error) {
		<-ctx.Done()
		return quota.Result{}, ctx.Err()
	}
	with(t, q, []string{"a"}, func(ctx context.Context, p *Poller, _ *clockAt) {
		queryCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
		defer cancel()
		if err := p.Refresh(queryCtx, get(t, ctx, p, "a")); err == nil {
			t.Error("a cancelled refresh reported success")
		}
		if a := get(t, ctx, p, "a"); a.Status != account.StatusOK || a.Failures != 0 {
			t.Errorf("account = %+v", a)
		}
	})
}

func TestRetriesGetRarer(t *testing.T) {
	for _, test := range []struct {
		interval time.Duration
		want     []int64
	}{
		{time.Minute, []int64{1, 2, 4, 8, 16, 30, 30}},
		{5 * time.Minute, []int64{5, 10, 20, 30, 30}},
		{30 * time.Minute, []int64{5, 10, 20, 30, 30}},
		{2 * time.Hour, []int64{5, 10, 20, 40, 80, 120, 120}},
	} {
		for i, minutes := range test.want {
			a := account.Account{Status: account.StatusError, Failures: i + 1, AttemptedAt: 1000}
			at := time.Unix(1000+minutes*60, 0)
			if due(a, test.interval, at.Add(-time.Second)) || !due(a, test.interval, at) {
				t.Errorf("interval %s, failure %d: the retry is not after %d minutes", test.interval, i+1, minutes)
			}
		}
	}
}

// TestReadingsFollowTheAccount checks that every successful query leaves a
// reading, that old readings are dropped, and that they go when the account or
// its sign-in does.
func TestReadingsFollowTheAccount(t *testing.T) {
	q := func(context.Context, string) (quota.Result, error) { return result(7), nil }
	with(t, q, []string{"a", "b"}, func(ctx context.Context, p *Poller, now *clockAt) {
		count := func(name string) int {
			readings, err := p.Store.Readings(ctx, time.Unix(0, 0))
			if err != nil {
				t.Fatal(err)
			}
			id, found := get(t, ctx, p, name).ID, 0
			for _, r := range readings {
				if r.AccountID == id && *r.FiveHourUsed == 7 && !r.InUse {
					found++
				}
			}
			return found
		}
		kept := int64(account.ReadingsKept / time.Second)
		for _, step := range []struct {
			at   int64
			want int
		}{{2800, 1}, {6400, 2}, {2800 + kept, 3}, {2800 + kept + 3600, 3}} {
			now.at.Store(step.at)
			if err := p.RunDue(ctx, 30*time.Minute); err != nil {
				t.Fatal(err)
			}
			if a, b := count("a"), count("b"); a != step.want || b != step.want {
				t.Fatalf("at %d: %d and %d readings, want %d", step.at, a, b, step.want)
			}
		}
		if later, err := p.Store.Readings(ctx, time.Unix(6401, 0)); err != nil || len(later) != 4 || later[0].TakenAt > later[1].TakenAt {
			t.Errorf("readings since 6401: %v, %+v", err, later)
		}

		same, other := account.Credential{Token: "token-b"}, account.Credential{Token: "token-other"}
		if err := p.Store.Replace(ctx, get(t, ctx, p, "b"), "dir-b2", same, result(1), account.DefaultGroup, now.Now()); err != nil || count("b") != 3 {
			t.Errorf("the same token in a new directory: %v, %d readings", err, count("b"))
		}
		if err := p.Store.Replace(ctx, get(t, ctx, p, "b"), "dir-b3", other, result(1), account.DefaultGroup, now.Now()); err != nil || count("b") != 0 {
			t.Errorf("another token: %v, %d readings", err, count("b"))
		}
		a := get(t, ctx, p, "a")
		if err := p.Store.Delete(ctx, a.ID); err != nil {
			t.Fatal(err)
		}
		if readings, err := p.Store.Readings(ctx, time.Unix(0, 0)); err != nil || len(readings) != 0 {
			t.Errorf("after the account was removed: %v, %d readings", err, len(readings))
		}
	})
}

// byDir answers a query by the directory of the account.
type byDir func(dir string) (quota.Result, error)

func (q byDir) Query(_ context.Context, dir, _ string, _ bool) (quota.Result, error) {
	return q(filepath.Base(dir))
}

// TestTheAccountInUseIsWatched checks that an account that sessions use fast is
// queried sooner, is left before it reaches its limit, and is not gone back to
// while it has little left.
func TestTheAccountInUseIsWatched(t *testing.T) {
	used, queries := map[string]float64{"dir-a": 60, "dir-b": 10}, map[string]int{}
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, _ *memory, now *clockAt) {
		p.Querier = byDir(func(dir string) (quota.Result, error) {
			queries[dir]++
			return result(used[dir]), nil
		})
		if err := p.Enable(ctx, ""); err != nil || p.ActiveDir() != "dir-a" {
			t.Fatalf("Enable: %v, %s", err, p.ActiveDir())
		}
		round := func(after int64) {
			now.at.Add(after)
			if err := p.RunDue(ctx, 5*time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		round(300)
		used["dir-a"] = 80
		round(300)
		// 4 points a minute and 10 points left make two and a half minutes. The
		// query before took some seconds of the minute between two rounds.
		used["dir-a"] = 84
		round(55)
		if queries["dir-a"] != 3 || queries["dir-b"] != 2 {
			t.Errorf("queries = %v, want 3 of the account in use and 2 of the other", queries)
		}
		if err := p.Rotate(ctx); err != nil || p.ActiveDir() != "dir-b" {
			t.Fatalf("Rotate: %v, %s", err, p.ActiveDir())
		}
		if s, err := p.load(); err != nil || s.Since != now.Now().Unix() {
			t.Errorf("state = %+v, %v", s, err)
		}
		if err := p.Rotate(ctx); err != nil || p.ActiveDir() != "dir-b" {
			t.Errorf("Rotate went back: %v, %s", err, p.ActiveDir())
		}
	})
}

// TestAFailedQueryOfTheAccountInUseIsRepeatedSoon checks that after a failure
// the account in use is queried again at its own pace, and then more rarely.
func TestAFailedQueryOfTheAccountInUseIsRepeatedSoon(t *testing.T) {
	queries := 0
	signedIn(t, nil, 70, 10, func(ctx context.Context, p *Poller, _ *memory, now *clockAt) {
		p.Querier = byDir(func(dir string) (quota.Result, error) {
			if dir != "dir-a" {
				return result(10), nil
			}
			queries++
			return quota.Result{}, errors.New("broken")
		})
		if err := p.Enable(ctx, ""); err != nil || p.ActiveDir() != "dir-a" {
			t.Fatalf("Enable: %v, %s", err, p.ActiveDir())
		}
		// With 20 points left the account is queried every 2 minutes.
		for _, step := range []struct {
			after int64
			want  int
		}{{120, 1}, {120, 2}, {120, 2}, {120, 3}} {
			now.at.Add(step.after)
			_ = p.RunDue(ctx, 5*time.Minute)
			if queries != step.want {
				t.Fatalf("at %d: %d queries of the account in use, want %d", now.at.Load(), queries, step.want)
			}
		}
	})
}

// TestAnAccountThatNoneCanFollowIsNotWatched checks that the account in use is
// queried like the others while no account could take over from it.
func TestAnAccountThatNoneCanFollowIsNotWatched(t *testing.T) {
	queries := 0
	signedIn(t, nil, 70, 95, func(ctx context.Context, p *Poller, _ *memory, now *clockAt) {
		p.Querier = byDir(func(dir string) (quota.Result, error) {
			queries++
			return result(map[string]float64{"dir-a": 70, "dir-b": 95}[dir]), nil
		})
		if err := p.Enable(ctx, ""); err != nil || p.ActiveDir() != "dir-a" {
			t.Fatalf("Enable: %v, %s", err, p.ActiveDir())
		}
		for _, step := range []struct {
			after int64
			want  int
		}{{300, 0}, {1500, 2}} {
			now.at.Add(step.after)
			if err := p.RunDue(ctx, 30*time.Minute); err != nil {
				t.Fatal(err)
			}
			if queries != step.want {
				t.Fatalf("at %d: %d queries, want %d", now.at.Load(), queries, step.want)
			}
		}
	})
}

// TestTheAccountInUseIsDecidedOnFirst checks that the account in use is left
// before a query of another account, which may hang, is begun.
func TestTheAccountInUseIsDecidedOnFirst(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	signedIn(t, nil, 95, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		if err := p.Store.Create(ctx, "c", "dir-c", account.Credential{Login: &quota.Login{Email: "c@x.test"}}, result(1), account.DefaultSettings(), now.Now()); err != nil {
			t.Fatal(err)
		}
		m.stored[p.place("dir-c")] = signIn("c", 90_000, 4_000_000)
		p.Querier = byDir(func(dir string) (quota.Result, error) {
			switch dir {
			case "dir-a":
				close(entered)
				<-release
			case "dir-b":
				return result(95), nil
			}
			return result(1), nil
		})
		if err := p.Enable(ctx, ""); err != nil || p.ActiveDir() != "dir-b" {
			t.Fatalf("Enable: %v, %s", err, p.ActiveDir())
		}
		now.at.Add(300)
		done := make(chan error)
		go func() { done <- p.Round(ctx, 5*time.Minute) }()
		<-entered
		if active := p.ActiveDir(); active != "dir-c" {
			t.Errorf("while another account is queried, the one in use is %s, want dir-c", active)
		}
		close(release)
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}
