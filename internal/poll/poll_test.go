package poll

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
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
