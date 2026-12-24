// Package poll refreshes the stored quota, on demand and on a schedule.
package poll

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	tick         = time.Minute
	firstBackoff = 5 * time.Minute
	// longestBackoff bounds the wait between retries unless the interval is longer.
	longestBackoff = 30 * time.Minute
	stopTimeout    = 15 * time.Second
	saveTimeout    = 10 * time.Second
)

// Querier reads the quota of the account a token belongs to.
type Querier interface {
	Query(ctx context.Context, dir, token string, shared bool) (quota.Result, error)
}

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
	if queryErr == nil {
		return p.Store.SaveResult(saveCtx, a, result, now)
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

// due reports whether the schedule asks for a query at now.
func due(a account.Account, interval time.Duration, now time.Time) bool {
	wait := interval
	switch a.Status {
	case account.StatusLoginRequired:
		return false
	case account.StatusError:
		wait = min(firstBackoff<<min(max(a.Failures-1, 0), 10), max(interval, longestBackoff))
	}
	return !now.Before(time.Unix(a.AttemptedAt, 0).Add(wait))
}

// RunDue queries the accounts that are due, one after another.
func (p *Poller) RunDue(ctx context.Context, interval time.Duration) error {
	accounts, err := p.Store.List(ctx)
	if err != nil {
		return err
	}
	logger := log.FromContext(ctx)
	for _, a := range accounts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !due(a, interval, p.Clock.Now()) {
			continue
		}
		if err := p.runOne(ctx, a, interval); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			logger.Warn("quota query failed", "account", a.Name, "error", err)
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
	if !due(current, interval, p.Clock.Now()) {
		return nil
	}
	if err := p.query(ctx, current); err != nil {
		return err
	}
	log.FromContext(ctx).Info("quota updated", "account", current.Name)
	return nil
}

// Module polls every due account until it is stopped.
func Module(querier Querier, dir string, interval time.Duration) core.Module {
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
				if err := poller.RunDue(ctx, interval); err != nil {
					return err
				}
				if !poller.Enabled() {
					return nil
				}
				return poller.Rotate(ctx)
			}, loop.Options{Name: ModuleName, Interval: tick, RunAtStart: true, Clock: poller.Clock}), nil
		},
		Start: func(ctx context.Context, reg *core.Registry, instance any) error {
			runCtx, err := log.ContextFor(ctx, reg, ModuleName)
			if err != nil {
				return err
			}
			log.FromContext(runCtx).Info("daemon started", "interval", interval.String(), "accounts-dir", dir)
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
