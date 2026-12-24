package poll

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vislake/speed/pkg/log"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/credential"
	"github.com/wangzw/baton/internal/filelock"
)

const (
	// An account below its limits is left for one that has used this many
	// percentage points less, for the 5 hours as fiveHourLoad counts them. Every
	// change costs the running conversations their prompt cache, so smaller
	// differences are accepted.
	fiveHourGap = 30
	sevenDayGap = 20
	// Claude Code renews an access token during its last five minutes, and a
	// session notices a changed sign-in after up to half a minute.
	renewalMargin = 7 * time.Minute
	// sameLogin is how far two expiries of one sign-in may be apart.
	sameLogin = time.Minute
)

// noAccount says where nothing was found.
func noAccount(group string) error { return fmt.Errorf("%w in group %q", ErrNoAccount, group) }

var (
	ErrNoAccount  = errors.New("no signed-in account has quota left")
	ErrNotEnabled = errors.New("switching is off; turn it on with baton enable")
	errRenewing   = errors.New("the sign-in in use is being renewed; try again in a few minutes")
	errUnusable   = errors.New("the account has no usable sign-in; sign in again with baton login")
	errForeign    = errors.New("the default sign-in of Claude Code was changed outside baton; run baton enable to go on with it as the original, or baton disable")
)

// SignIns stores sign-ins by configuration directory. The empty one is the
// default, which every ordinary Claude Code session uses.
type SignIns interface {
	Read(ctx context.Context, dir string) (credential.SignIn, error)
	Write(ctx context.Context, dir string, signIn credential.SignIn) error
	// Lock keeps Claude Code from changing the default sign-in until release.
	Lock(ctx context.Context) (release func(), err error)
}

// busyError names an account that a query keeps from being put in use.
type busyError struct{ account account.Account }

func (e busyError) Error() string { return fmt.Sprintf("account %q is being queried", e.account.Name) }

// whenFree repeats action until the account it puts in use is not being queried.
// The wait is outside action, because a query takes the switch lock second.
func (p *Poller) whenFree(ctx context.Context, action func() error) error {
	for {
		err := action()
		var busy busyError
		if !errors.As(err, &busy) {
			return err
		}
		lock, _, err := p.Lock(ctx, busy.account)
		if err != nil {
			return err
		}
		lock.Release()
	}
}

// state says whose sign-in the default one is. A sign-in is kept in one place
// only, because renewing it invalidates every copy.
type state struct {
	// Active is the Dir of the account in use. Empty means the original
	// sign-in, which is the default one unless baton is changing it.
	Active string `json:"active"`
	// Group is the group of the account in use. baton never leaves it by itself.
	Group string `json:"group"`
	// Login identifies the default sign-in; 0 is none.
	Login int64 `json:"login"`
	// Pinned is set when a person chose the account by name.
	Pinned bool `json:"pinned"`
	// Changing is set while the default sign-in is replaced by the one of Next.
	Changing  bool   `json:"changing"`
	Next      string `json:"next"`
	NextGroup string `json:"next_group"`
	NextLogin int64  `json:"next_login"`
}

func (p *Poller) file(name string) string { return filepath.Join(filepath.Dir(p.Dir), name) }

func (p *Poller) stateFile() string { return p.file("active.json") }

func (p *Poller) load() (*state, error) {
	content, err := os.ReadFile(p.stateFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(content, &s); err != nil {
		return nil, fmt.Errorf("%s cannot be read: %w", p.stateFile(), err)
	}
	return &s, nil
}

func (p *Poller) save(s *state) error {
	content, err := json.Marshal(s)
	if err != nil {
		return err
	}
	next := p.stateFile() + ".next"
	if err := os.WriteFile(next, content, 0o600); err != nil {
		return err
	}
	return os.Rename(next, p.stateFile())
}

// Enabled reports whether baton chooses the default sign-in.
func (p *Poller) Enabled() bool {
	_, err := os.Stat(p.stateFile())
	return err == nil
}

// ActiveDir is the Dir of the account in use, or empty.
func (p *Poller) ActiveDir() string {
	s, err := p.load()
	if err != nil || s == nil {
		return ""
	}
	return s.Active
}

// Group is the group of the account in use, or empty while switching is off.
func (p *Poller) Group(accounts []account.Account) string {
	s, err := p.load()
	if err != nil || s == nil {
		return ""
	}
	return s.group(accounts)
}

// group is that of the account in use. The record counts only when the account
// is gone, because a daemon from before there were groups writes none.
func (s *state) group(accounts []account.Account) string {
	for _, a := range accounts {
		if a.Dir == s.Active {
			return a.Settings.Group
		}
	}
	return cmp.Or(s.Group, account.DefaultGroup)
}

// place is where the sign-in of dir is kept while it is not in use.
func (p *Poller) place(dir string) string {
	if dir == "" {
		return p.file("original")
	}
	return filepath.Join(p.Dir, dir, "config")
}

func distance(a, b int64) int64 { return max(a, b) - min(a, b) }

func same(a, b int64) bool { return distance(a, b) <= sameLogin.Milliseconds() }

// shared returns the default sign-in after checking that it is the one s names.
func (p *Poller) shared(ctx context.Context, s *state) (credential.SignIn, error) {
	signIn, err := p.SignIns.Read(ctx, "")
	if err != nil {
		return nil, err
	}
	if !same(signIn.LoginExpiresAt(), s.Login) {
		return nil, errForeign
	}
	return signIn, nil
}

// settle returns the state after completing or undoing a change that was cut
// short. The caller holds the switch lock.
func (p *Poller) settle(ctx context.Context) (*state, error) {
	s, err := p.load()
	if err != nil || s == nil || !s.Changing {
		return s, err
	}
	signIn, err := p.SignIns.Read(ctx, "")
	if err != nil {
		return nil, err
	}
	switch login := signIn.LoginExpiresAt(); {
	case same(login, s.NextLogin) && distance(login, s.NextLogin) < distance(login, s.Login):
		return p.arrive(ctx, s)
	case same(login, s.Login):
		s.Changing, s.Next, s.NextGroup, s.NextLogin = false, "", "", 0
		if s.Active == "" {
			return nil, errors.Join(p.SignIns.Write(ctx, p.place(""), nil), os.Remove(p.stateFile()))
		}
		return s, p.save(s)
	}
	return nil, errForeign
}

// change puts the sign-in of the account to in use and stores the one used so far
// in its own place. The zero account is the original sign-in. It fails with a
// busyError while to is being queried.
func (p *Poller) change(ctx context.Context, s *state, to account.Account) (*state, error) {
	if to.Dir != "" {
		// A query reads the sign-in from the place it is about to leave.
		lock, err := p.tryLock(to)
		if errors.Is(err, filelock.ErrHeld) {
			return s, busyError{to}
		}
		if err != nil {
			return s, err
		}
		defer lock.Release()
	}
	release, err := p.SignIns.Lock(ctx)
	if err != nil {
		return s, err
	}
	defer release()
	current, err := p.shared(ctx, s)
	if err != nil {
		return s, err
	}
	next, err := p.SignIns.Read(ctx, p.place(to.Dir))
	if err != nil {
		return s, err
	}
	if (next == nil || next.Dead()) && to.Dir != "" {
		return s, errUnusable
	}
	if current != nil {
		if err := p.SignIns.Write(ctx, p.place(s.Active), current); err != nil {
			return s, err
		}
	}
	s.Changing, s.Next, s.NextGroup, s.NextLogin = true, to.Dir, to.Settings.Group, next.LoginExpiresAt()
	if err := p.save(s); err != nil {
		return s, err
	}
	if err := p.SignIns.Write(ctx, "", next); err != nil {
		settled, settleErr := p.settle(context.WithoutCancel(ctx))
		return settled, errors.Join(err, settleErr)
	}
	return p.arrive(ctx, s)
}

// arrive records a change whose default sign-in is written and removes the copy
// it was made from.
func (p *Poller) arrive(ctx context.Context, s *state) (*state, error) {
	arrived := &state{Active: s.Next, Group: s.NextGroup, Login: s.NextLogin}
	if arrived.Active == "" {
		return nil, errors.Join(os.Remove(p.stateFile()), p.SignIns.Write(ctx, p.place(""), nil))
	}
	if err := p.save(arrived); err != nil {
		return s, err
	}
	return arrived, p.SignIns.Write(ctx, p.place(arrived.Active), nil)
}

// used is a window's percentage at now, which is 0 after its reset.
func used(percentage *float64, resetsAt *int64, now time.Time) float64 {
	if percentage == nil || resetsAt == nil || now.Unix() >= *resetsAt {
		return 0
	}
	return *percentage
}

func fiveHour(a account.Account, now time.Time) float64 {
	return used(a.FiveHourUsed, a.FiveHourResetsAt, now)
}

// fiveHourLoad is the use of the 5 hours scaled by the part of them that is
// left. What was used matters less the sooner it is given back.
func fiveHourLoad(a account.Account, now time.Time) float64 {
	percentage := fiveHour(a, now)
	if percentage == 0 {
		return 0
	}
	left := time.Unix(*a.FiveHourResetsAt, 0).Sub(now)
	return percentage * min(left.Hours()/5, 1)
}

func sevenDay(a account.Account, now time.Time) float64 {
	return used(a.SevenDayUsed, a.SevenDayResetsAt, now)
}

func exhausted(a account.Account, now time.Time) bool {
	return fiveHour(a, now) >= a.Settings.FiveHourLimit || sevenDay(a, now) >= a.Settings.SevenDayLimit
}

// expired reports whether the account must sign in again.
func expired(a account.Account, now time.Time) bool {
	return a.Status == account.StatusLoginRequired || a.LoginExpiresAt != nil && now.Unix() >= *a.LoginExpiresAt
}

// candidates are the accounts of group that baton may put in use. Those in
// reserve count only while no other one has quota left.
func candidates(accounts []account.Account, group string, now time.Time) []account.Account {
	usable := map[account.Switching][]account.Account{}
	for _, a := range accounts {
		if a.Auth == account.AuthOAuth && a.Settings.Group == group && a.Status == account.StatusOK && !expired(a, now) && !exhausted(a, now) {
			usable[a.Settings.Switching] = append(usable[a.Settings.Switching], a)
		}
	}
	if chosen := usable[account.SwitchingAuto]; len(chosen) > 0 {
		return chosen
	}
	return usable[account.SwitchingReserve]
}

func lowestLoad(accounts []account.Account, now time.Time) float64 {
	lowest := 100.0
	for _, a := range accounts {
		lowest = min(lowest, fiveHourLoad(a, now))
	}
	return lowest
}

// best picks among the candidates whose fiveHourLoad is about as low as the
// lowest one, since that window runs out first. Of those it is the account with
// the most quota left per hour until its 7 days reset, so that quota about to
// lapse is used first.
func best(accounts []account.Account, group string, now time.Time) (account.Account, bool) {
	usable := candidates(accounts, group, now)
	lowest := lowestLoad(usable, now)
	var chosen account.Account
	highest := -1.0
	for _, a := range usable {
		if fiveHourLoad(a, now)-lowest >= fiveHourGap {
			continue
		}
		hours := 7 * 24.0
		if a.SevenDayResetsAt != nil && *a.SevenDayResetsAt > now.Unix() {
			hours = max(time.Unix(*a.SevenDayResetsAt, 0).Sub(now).Hours(), 1)
		}
		if score := (100 - sevenDay(a, now)) / hours; score > highest {
			chosen, highest = a, score
		}
	}
	return chosen, highest >= 0
}

// decide returns the account of group to change to and why. An empty reason
// means that the active one stays.
func decide(accounts []account.Account, active, group string, pinned bool, now time.Time) (account.Account, string) {
	target, ok := best(accounts, group, now)
	if !ok || target.Dir == active {
		return account.Account{}, ""
	}
	lowest := lowestLoad(candidates(accounts, group, now), now)
	for _, a := range accounts {
		if a.Dir != active {
			continue
		}
		switch {
		case expired(a, now):
			return target, "sign-in expired"
		case exhausted(a, now):
			return target, "quota nearly used up"
		case pinned:
		case a.Settings.Switching == account.SwitchingOff:
			return target, "taken out of switching"
		case a.Settings.Switching != target.Settings.Switching:
			// An automatic account whose query failed is not left for a reserve.
			if target.Settings.Switching == account.SwitchingAuto {
				return target, "reserve no longer needed"
			}
		case fiveHourLoad(a, now)-lowest >= fiveHourGap:
			return target, "balance of the 5 hours"
		// A target with a higher load would soon be left again.
		case sevenDay(a, now)-sevenDay(target, now) >= sevenDayGap && fiveHourLoad(target, now) <= fiveHourLoad(a, now):
			return target, "balance of the 7 days"
		}
		return account.Account{}, ""
	}
	return target, "no active account"
}

// Rotate changes the account in use when the stored quota asks for it.
func (p *Poller) Rotate(ctx context.Context) error {
	return p.update(ctx, func(s *state, accounts []account.Account) (string, bool, error) {
		if s == nil {
			return "", false, nil
		}
		target, reason := decide(accounts, s.Active, s.group(accounts), s.Pinned, p.Clock.Now())
		if reason == "" {
			return s.Active, s.Pinned, nil
		}
		log.FromContext(ctx).Info("changing the account in use", "account", target.Name, "reason", reason)
		return target.Dir, false, nil
	})
}

// Switch puts a in use until its quota is nearly used up, or the best account
// of the current group when a is nil. The group of a becomes the current one.
func (p *Poller) Switch(ctx context.Context, a *account.Account) error {
	return p.update(ctx, func(s *state, accounts []account.Account) (string, bool, error) {
		if s == nil {
			return "", false, ErrNotEnabled
		}
		if a == nil {
			group := s.group(accounts)
			target, ok := best(accounts, group, p.Clock.Now())
			if !ok {
				return "", false, noAccount(group)
			}
			return target.Dir, false, nil
		}
		if a.Auth != account.AuthOAuth {
			return "", false, takesNoPart(*a)
		}
		if expired(*a, p.Clock.Now()) {
			return "", false, fmt.Errorf("account %q must sign in again first, with baton login %q", a.Name, a.Name)
		}
		return a.Dir, true, nil
	})
}

// Disable puts the original sign-in back.
func (p *Poller) Disable(ctx context.Context) error {
	err := p.update(ctx, func(*state, []account.Account) (string, bool, error) { return "", false, nil })
	if !errors.Is(err, errForeign) {
		return err
	}
	lock, err := p.lockSwitch(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	return p.abandon(ctx)
}

// abandon turns switching off after the default sign-in was changed outside
// baton. A new sign-in stays; after a sign-out the original one returns.
func (p *Poller) abandon(ctx context.Context) error {
	release, err := p.SignIns.Lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	current, err := p.SignIns.Read(ctx, "")
	if err != nil {
		return err
	}
	if current == nil {
		original, err := p.SignIns.Read(ctx, p.place(""))
		if err != nil {
			return err
		}
		if err := p.SignIns.Write(ctx, "", original); err != nil {
			return err
		}
	}
	return errors.Join(p.SignIns.Write(ctx, p.place(""), nil), os.Remove(p.stateFile()))
}

// startGroup is the group that switching begins with: the only one with accounts
// that take part, unless one is named.
func startGroup(accounts []account.Account, named string) (string, error) {
	var groups []string
	for _, a := range accounts {
		if a.Auth == account.AuthOAuth && a.Settings.Switching != account.SwitchingOff && !slices.Contains(groups, a.Settings.Group) {
			groups = append(groups, a.Settings.Group)
		}
	}
	slices.Sort(groups)
	switch {
	case named != "" && slices.Contains(groups, named):
		return named, nil
	case named != "":
		return "", fmt.Errorf("group %q has no signed-in account that takes part in switching", named)
	case len(groups) > 1:
		return "", fmt.Errorf("there are several groups of accounts (%s); say which one to begin with, with --group", strings.Join(groups, ", "))
	case len(groups) == 1:
		return groups[0], nil
	}
	return account.DefaultGroup, nil
}

// Enable keeps the default sign-in as the original and puts the best account of
// group in use. The group may be empty when there is only one.
func (p *Poller) Enable(ctx context.Context, group string) error {
	return p.whenFree(ctx, func() error { return p.enable(ctx, &group) })
}

// enable sets named to the group it finds, for when it has to be repeated: the
// record of the group may be gone by then.
func (p *Poller) enable(ctx context.Context, named *string) error {
	group := *named
	lock, err := p.lockSwitch(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	accounts, err := p.Store.List(ctx)
	if err != nil {
		return err
	}
	s, err := p.settle(ctx)
	if err == nil && s != nil {
		_, err = p.shared(ctx, s)
		current := s.group(accounts)
		if err == nil {
			if group != "" && group != current {
				return fmt.Errorf("switching is already on for group %q; run baton switch with an account of group %q to change", current, group)
			}
			return nil
		}
		group = cmp.Or(group, current)
	}
	if err != nil && !errors.Is(err, errForeign) {
		return err
	}
	group, groupErr := startGroup(accounts, group)
	if groupErr != nil {
		return groupErr
	}
	target, ok := best(accounts, group, p.Clock.Now())
	if !ok {
		return noAccount(group)
	}
	if err != nil {
		*named = group
		if err := p.abandon(ctx); err != nil {
			return err
		}
	}
	current, err := p.SignIns.Read(ctx, "")
	if err != nil {
		return err
	}
	if left := current.AccessExpiresAt().Sub(p.Clock.Now()); current != nil && left > 0 && left < renewalMargin {
		return errRenewing
	}
	_, err = p.change(ctx, &state{Login: current.LoginExpiresAt()}, target)
	return err
}

// Moved puts the sign-in in directory to in use when the one of from is,
// because the account signed in again. An empty to means that the account takes
// no part any more. The sign-in of from is in its own directory after.
func (p *Poller) Moved(ctx context.Context, from account.Account, to string) error {
	return p.whenFree(ctx, func() error { return p.move(ctx, from, to) })
}

func (p *Poller) move(ctx context.Context, from account.Account, to string) error {
	lock, err := p.lockSwitch(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	s, err := p.settle(ctx)
	if err != nil || s == nil || s.Active != from.Dir {
		return err
	}
	accounts, err := p.Store.List(ctx)
	if err != nil {
		return err
	}
	if to == "" {
		for {
			accounts = slices.DeleteFunc(accounts, func(a account.Account) bool { return a.Dir == from.Dir })
			// Without another account of the group the original sign-in returns.
			target, _ := best(accounts, from.Settings.Group, p.Clock.Now())
			if _, err = p.change(ctx, s, target); !errors.Is(err, errUnusable) {
				return err
			}
			from.Dir = target.Dir
		}
	}
	pinned := s.Pinned
	i := slices.IndexFunc(accounts, func(a account.Account) bool { return a.Dir == to })
	if i < 0 {
		return account.ErrNotFound
	}
	if s, err = p.change(ctx, s, accounts[i]); err == nil && s != nil && pinned {
		s.Pinned = true
		err = p.save(s)
	}
	return err
}

// Configure applies change to the settings of the named account. The account in
// use cannot change its group, because baton would then go on in the new one.
func (p *Poller) Configure(ctx context.Context, name string, change func(*account.Settings)) error {
	lock, err := p.lockSwitch(ctx)
	if err != nil {
		return err
	}
	defer lock.Release()
	a, err := p.Store.Get(ctx, name)
	if err != nil {
		return err
	}
	if a.Auth != account.AuthOAuth {
		return takesNoPart(a)
	}
	s, err := p.settle(ctx)
	if err != nil && !errors.Is(err, errForeign) {
		return err
	}
	settings := a.Settings
	change(&settings)
	inUse := s != nil && s.Active == a.Dir
	if inUse && settings.Group != a.Settings.Group {
		return fmt.Errorf("account %q is in use; change to another account with baton switch before you move it to group %q", a.Name, settings.Group)
	}
	if err := p.Store.Configure(ctx, a.ID, settings); err != nil {
		return err
	}
	// Someone who takes the account back or saves it no longer wants it in use.
	if inUse && s.Pinned && settings.Switching != account.SwitchingAuto && settings.Switching != a.Settings.Switching {
		s.Pinned = false
		return p.save(s)
	}
	return nil
}

func takesNoPart(a account.Account) error {
	return fmt.Errorf("account %q uses a token and takes no part in switching; sign in with baton login %q first", a.Name, a.Name)
}

func (p *Poller) lockSwitch(ctx context.Context) (*filelock.Lock, error) {
	lock, _, err := filelock.Wait(ctx, p.file("active.lock"))
	return lock, err
}

// update changes to the account that choose returns. It does not while a
// session may be renewing the sign-in in use: the renewal would then overwrite
// the next account's. A token that has expired and cannot be renewed, as without
// a network, does not hold the account.
func (p *Poller) update(ctx context.Context, choose func(*state, []account.Account) (dir string, pin bool, err error)) error {
	var renewing *account.Account
	try := func(force bool) error {
		return p.whenFree(ctx, func() (err error) {
			renewing, err = p.tryUpdate(ctx, choose, force)
			return err
		})
	}
	if err := try(false); err != nil || renewing == nil {
		return err
	}
	// A query renews the sign-in when it is time to. It takes the account's lock
	// before the switch lock, so the switch lock is free here.
	refreshErr := p.Refresh(ctx, *renewing)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := try(refreshErr != nil); err != nil || renewing == nil {
		return err
	}
	if refreshErr != nil {
		return refreshErr
	}
	return errRenewing
}

func (p *Poller) tryUpdate(ctx context.Context, choose func(*state, []account.Account) (string, bool, error), force bool) (renewing *account.Account, err error) {
	lock, err := p.lockSwitch(ctx)
	if err != nil {
		return nil, err
	}
	defer lock.Release()
	accounts, err := p.Store.List(ctx)
	if err != nil {
		return nil, err
	}
	s, err := p.settle(ctx)
	if err != nil {
		return nil, err
	}
	dir, pin, err := choose(s, accounts)
	if err != nil || s == nil {
		return nil, err
	}
	if dir != s.Active {
		current, err := p.shared(ctx, s)
		if err != nil {
			return nil, err
		}
		if left := current.AccessExpiresAt().Sub(p.Clock.Now()); left < renewalMargin && (left > 0 || !force) {
			for _, a := range accounts {
				if a.Dir == s.Active && a.Status != account.StatusLoginRequired {
					return &a, nil
				}
			}
		}
		var target account.Account
		if i := slices.IndexFunc(accounts, func(a account.Account) bool { return a.Dir == dir }); i >= 0 {
			target = accounts[i]
		} else if dir != "" {
			return nil, account.ErrNotFound
		}
		if s, err = p.change(ctx, s, target); err != nil || s == nil {
			return nil, err
		}
	}
	if s.Pinned != pin {
		s.Pinned = pin
		return nil, p.save(s)
	}
	return nil, nil
}
