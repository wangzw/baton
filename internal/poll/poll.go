// Package poll refreshes the stored quota, on demand and on a schedule.
package poll

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/vislake/speed/pkg/clock"
	"github.com/vislake/speed/pkg/core"
	"github.com/vislake/speed/pkg/db"
	"github.com/vislake/speed/pkg/log"
	"github.com/vislake/speed/pkg/loop"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/credential"
	"github.com/wangzw/baton/internal/filelock"
	"github.com/wangzw/baton/internal/quota"
)

// ModuleName is the name of the module that polls on a schedule.
const ModuleName = "baton.poll"

const (
	tick = time.Minute
	// early is how much sooner than due an account is queried. The last query
	// ended some seconds after its round began, and the next one must not wait a
	// whole round for that.
	early        = tick / 2
	firstBackoff = 5 * time.Minute
	// longestBackoff bounds the wait between retries.
	longestBackoff = 30 * time.Minute
	stopTimeout    = 15 * time.Second
	saveTimeout    = 10 * time.Second
	clockSlack     = 30 * time.Second
)

// Querier reads the quota of the account a token belongs to.
type Querier interface {
	Query(ctx context.Context, dir, token string, shared bool) (quota.Result, error)
}

// limited is a Querier that says how long one query takes at most.
type limited interface{ Longest() time.Duration }

var _ limited = quota.Runner{}

// Poller refreshes accounts. At most one query per account runs at a time,
// across every process that shares Dir.
type Poller struct {
	Store   *account.Store
	Querier Querier
	SignIns SignIns
	// Dir holds one directory per account.
	Dir   string
	Clock clock.Clock
}

// AccountDir is where Claude Code keeps an account's files.
func (p *Poller) AccountDir(a account.Account) string { return filepath.Join(p.Dir, a.Dir) }

// Lock waits for the account's running query to end and keeps others out until
// the lock is released. It reports whether it had to wait.
func (p *Poller) Lock(ctx context.Context, a account.Account) (*filelock.Lock, bool, error) {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return nil, false, err
	}
	return filelock.Wait(ctx, p.lockPath(a))
}

// tryLock is Lock without the wait. It fails with filelock.ErrHeld.
func (p *Poller) tryLock(a account.Account) (*filelock.Lock, error) {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return nil, err
	}
	return filelock.Try(p.lockPath(a))
}

// The lock is named after the account, not its directory, which a new sign-in
// replaces.
func (p *Poller) lockPath(a account.Account) string {
	return filepath.Join(p.Dir, "account-"+strconv.FormatInt(a.ID, 10)+".lock")
}

// RemoveLock deletes the lock file of a removed account. The caller holds the
// lock.
func (p *Poller) RemoveLock(a account.Account) error { return os.Remove(p.lockPath(a)) }

// Refresh queries one account now and stores the outcome. When another process
// was already querying the account, it takes over that outcome.
func (p *Poller) Refresh(ctx context.Context, a account.Account) error {
	lock, waited, err := p.Lock(ctx, a)
	if err != nil {
		return err
	}
	defer lock.Release()
	current, err := p.Store.Reload(ctx, a.ID)
	if err != nil {
		return err
	}
	if waited && current.AttemptedAt > a.AttemptedAt && current.Status == account.StatusOK {
		return nil
	}
	return p.query(ctx, current)
}

// query needs the account's lock.
func (p *Poller) query(ctx context.Context, a account.Account) error {
	began := p.Clock.Now()
	result, queryErr := p.ask(ctx, a)
	if err := ctx.Err(); err != nil {
		return err
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	if a.Auth == account.AuthOAuth && errors.Is(queryErr, quota.ErrNoSignIn) {
		queryErr = p.explain(saveCtx, a, queryErr)
	}
	now := p.Clock.Now()
	// The time of day goes on while the computer sleeps. A query that took
	// longer by it than it can, even after waiting for another one, was asleep,
	// and it is not known whether it read the quota before or after.
	if q, ok := p.Querier.(limited); ok && queryErr == nil {
		if took := now.Round(0).Sub(began.Round(0)); took > 2*q.Longest()+clockSlack {
			queryErr = fmt.Errorf("the clock went on by %s during the query, as it does while the computer sleeps", took.Round(time.Second))
		}
	}
	if queryErr == nil {
		return p.Store.SaveResult(saveCtx, a, result, p.ActiveDir() == a.Dir, now)
	}
	status := account.StatusError
	if errors.Is(queryErr, quota.ErrLoginRequired) {
		status = account.StatusLoginRequired
	}
	return errors.Join(queryErr, p.Store.SaveFailure(saveCtx, a, status, queryErr.Error(), now))
}

// explain tells a sign-in that is gone from one that claude could not read, for
// example because the Keychain was locked. Only the first must be renewed by a
// person.
func (p *Poller) explain(ctx context.Context, a account.Account, queryErr error) error {
	place := p.place(a.Dir)
	if p.ActiveDir() == a.Dir {
		place = ""
	}
	signIn, err := p.SignIns.Read(ctx, place)
	switch {
	case err != nil:
		return fmt.Errorf("the stored sign-in could not be read: %w", err)
	case signIn != nil && !signIn.Dead():
		return errors.New("claude did not find the stored sign-in; the Keychain may have been locked")
	}
	return queryErr
}

func (p *Poller) ask(ctx context.Context, a account.Account) (quota.Result, error) {
	if p.ActiveDir() == a.Dir {
		// The default sign-in must stay this account's until the query ends.
		lock, err := p.lockSwitch(ctx)
		if err != nil {
			return quota.Result{}, err
		}
		defer lock.Release()
		current, err := p.settle(ctx)
		if err != nil {
			return quota.Result{}, err
		}
		if current != nil && current.Active == a.Dir {
			if _, err := p.shared(ctx, current); err != nil {
				return quota.Result{}, err
			}
			return p.Querier.Query(ctx, p.AccountDir(a), "", true)
		}
	}
	return p.Querier.Query(ctx, p.AccountDir(a), a.Token, false)
}

// due reports whether the schedule asks for a query at now. After a failure the
// wait begins at interval, or at firstBackoff when that is shorter, and doubles
// with every further failure up to longestBackoff, but is not longer than the
// failures have lasted. An attempt in the future means that the clock was set
// back.
func due(a account.Account, interval time.Duration, now time.Time) bool {
	wait, attempted := interval, time.Unix(a.AttemptedAt, 0)
	switch a.Status {
	case account.StatusLoginRequired:
		return false
	case account.StatusError:
		first := min(interval, firstBackoff)
		lasted := attempted.Sub(time.Unix(a.FetchedAt, 0))
		wait = min(first<<min(max(a.Failures-1, 0), 10), longestBackoff, max(first, lasted))
	}
	return attempted.After(now) || !now.Before(attempted.Add(wait))
}

// paces returns the Dir of the account in use, which is empty when there is
// none, and the time between two queries of each account by its ID.
func (p *Poller) paces(ctx context.Context, accounts []account.Account) (string, map[int64]time.Duration, error) {
	now := p.Clock.Now()
	var active, group string
	if s, err := p.load(); err == nil && s != nil {
		active, group = s.Active, s.group(accounts)
	}
	readings, err := p.Store.Readings(ctx, now.Add(-sevenDays))
	if err != nil {
		return active, nil, err
	}
	split := byAccount(readings)
	taken := make(map[int64][]account.Reading, len(split))
	for _, of := range split {
		taken[of[0].AccountID] = of
	}
	u := measure(split, len(members(accounts, group, now)), now)
	return active, schedule(accounts, taken, active, group, u, now), nil
}

// RunDue queries the accounts that are due, one after another. The account in
// use comes first. An account is due the sooner the faster it is used, and the
// one in use also the sooner the closer it is to a limit.
func (p *Poller) RunDue(ctx context.Context) error {
	return p.runDue(ctx, func() {})
}

// Round queries the accounts that are due and changes the account in use when
// the stored quota asks for it and switching is on. It decides right after the
// query of the account in use as well, so that a query of another account,
// which may hang, does not hold a change up.
func (p *Poller) Round(ctx context.Context) error {
	rotate := func() error {
		if !p.Enabled() {
			return nil
		}
		return p.Rotate(ctx)
	}
	// What fails after the first query fails again at the end, which reports it.
	if err := p.runDue(ctx, func() { _ = rotate() }); err != nil {
		return err
	}
	return rotate()
}

// runDue calls queried after the query of the account in use.
func (p *Poller) runDue(ctx context.Context, queried func()) error {
	accounts, err := p.Store.List(ctx)
	if err != nil {
		return err
	}
	logger := log.FromContext(ctx)
	inUse, paces, err := p.paces(ctx, accounts)
	if err != nil {
		logger.Warn("the use of the accounts could not be read", "error", err)
	}
	if i := slices.IndexFunc(accounts, func(a account.Account) bool { return inUse != "" && a.Dir == inUse }); i > 0 {
		accounts = slices.Concat(accounts[i:i+1], accounts[:i], accounts[i+1:])
	}
	for _, a := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		interval, known := paces[a.ID]
		if !known {
			interval = readyPace
		}
		if !due(a, interval, p.Clock.Now().Add(early)) {
			continue
		}
		if err := p.runOne(ctx, a, interval); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logger.Warn("quota query failed", "account", a.Name, "error", err)
		}
		if inUse != "" && a.Dir == inUse {
			queried()
		}
	}
	return nil
}

func (p *Poller) runOne(ctx context.Context, a account.Account, interval time.Duration) error {
	lock, err := p.tryLock(a)
	if errors.Is(err, filelock.ErrHeld) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Release()
	current, err := p.Store.Reload(ctx, a.ID)
	if errors.Is(err, account.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !due(current, interval, p.Clock.Now().Add(early)) {
		return nil
	}
	if err := p.query(ctx, current); err != nil {
		return err
	}
	log.FromContext(ctx).Info("quota updated", "account", current.Name)
	return nil
}

// Module polls every due account until it is stopped.
func Module(querier Querier, dir string) core.Module {
	return core.Module{
		Name:     ModuleName,
		Requires: []core.Requirement{{Token: (*db.Database)(nil)}},
		New: func(_ context.Context, reg *core.Registry) (any, error) {
			database, err := core.Resolve[db.Database](reg)
			if err != nil {
				return nil, err
			}
			poller := &Poller{Store: account.NewStore(database), Querier: querier, SignIns: credential.Store{}, Dir: dir, Clock: clock.Of(reg)}
			return loop.New(func(ctx context.Context) error {
				return poller.Round(ctx)
			}, loop.Options{Name: ModuleName, Interval: tick, RunAtStart: true, Clock: poller.Clock}), nil
		},
		Start: func(ctx context.Context, reg *core.Registry, instance any) error {
			runCtx, err := log.ContextFor(ctx, reg, ModuleName)
			if err != nil {
				return err
			}
			log.FromContext(runCtx).Info("daemon started", "accounts-dir", dir)
			instance.(*loop.Loop).Start(runCtx)
			return nil
		},
		Stop: func(ctx context.Context, _ *core.Registry, instance any) error {
			stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
			defer cancel()
			return instance.(*loop.Loop).Stop(stopCtx)
		},
	}
}
