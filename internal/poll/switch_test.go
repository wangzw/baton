package poll

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/credential"
	"github.com/wangzw/baton/internal/quota"
)

// memory keeps sign-ins by directory. It fails at write number stop, before or
// after storing it.
type memory struct {
	stored map[string]credential.SignIn
	writes int
	stop   int
	after  bool
	// locked is set while Claude Code cannot change the default sign-in.
	locked   bool
	unlocked int
}

var errStopped = errors.New("stopped")

func (m *memory) Read(_ context.Context, dir string) (credential.SignIn, error) {
	return m.stored[dir], nil
}

func (m *memory) Write(_ context.Context, dir string, signIn credential.SignIn) error {
	if m.writes++; dir == "" && !m.locked {
		m.unlocked++
	}
	if m.writes == m.stop && !m.after {
		return errStopped
	}
	if m.stored[dir] = signIn; signIn == nil {
		delete(m.stored, dir)
	}
	if m.writes == m.stop {
		return errStopped
	}
	return nil
}

func signIn(name string, access, login int64) credential.SignIn {
	return credential.SignIn(fmt.Sprintf(`{"accessToken":"%s","expiresAt":%d,"refreshTokenExpiresAt":%d}`, name, access*1000, login*1000))
}

// signedIn runs test with the accounts a and b and an original sign-in.
func signedIn(t *testing.T, q querier, usedA, usedB float64, test func(ctx context.Context, p *Poller, m *memory, now *clockAt)) {
	t.Helper()
	with(t, q, nil, func(ctx context.Context, p *Poller, now *clockAt) {
		m := &memory{stored: map[string]credential.SignIn{"": signIn("own", 90_000, 3_000_000)}}
		p.SignIns = m
		for i, name := range []string{"a", "b"} {
			login := &quota.Login{Email: name + "@x.test"}
			if err := p.Store.Create(ctx, name, "dir-"+name, account.Credential{Login: login}, result([]float64{usedA, usedB}[i]), account.DefaultSettings(), now.Now()); err != nil {
				t.Fatal(err)
			}
			m.stored[p.place("dir-"+name)] = signIn(name, 90_000, int64(1_000_000*(i+1)))
		}
		test(ctx, p, m, now)
	})
}

func TestAnInterruptedChangeLosesNoSignIn(t *testing.T) {
	for stop := 1; stop <= 3; stop++ {
		for _, after := range []bool{false, true} {
			signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, _ *clockAt) {
				if err := p.Enable(ctx, ""); err != nil {
					t.Fatal(err)
				}
				a, b := get(t, ctx, p, "a"), get(t, ctx, p, "b")
				if err := p.Switch(ctx, &a); err != nil {
					t.Fatal(err)
				}
				m.stop, m.after = m.writes+stop, after
				if err := p.Switch(ctx, &b); !errors.Is(err, errStopped) {
					t.Fatalf("stop %d: %v", stop, err)
				}
				// The sign-in in use is renewed before baton runs again.
				var fields struct{ AccessToken string }
				if err := json.Unmarshal(m.stored[""], &fields); err != nil {
					t.Fatal(err)
				}
				inUse := fields.AccessToken
				m.stored[""] = signIn(inUse+"-renewed", 95_000, m.stored[""].LoginExpiresAt()/1000)

				if err := p.Rotate(ctx); err != nil {
					t.Fatal(err)
				}
				if p.ActiveDir() != "dir-"+inUse {
					t.Errorf("stop %d %v: %s is recorded while %s is in use", stop, after, p.ActiveDir(), inUse)
				}
				if err := p.Disable(ctx); err != nil {
					t.Fatal(err)
				}
				for dir, want := range map[string]string{"": "own", p.place("dir-a"): "a", p.place("dir-b"): "b"} {
					if want == inUse {
						want += "-renewed"
					}
					if !strings.Contains(string(m.stored[dir]), `"`+want+`"`) {
						t.Errorf("stop %d %v: %q holds %s, want %s", stop, after, dir, m.stored[dir], want)
					}
				}
				if len(m.stored) != 3 {
					t.Errorf("stop %d %v: %d copies, want 3", stop, after, len(m.stored))
				}
			})
		}
	}
}

func TestRotateWaitsForARenewal(t *testing.T) {
	queries, renews := 0, false
	var m *memory
	q := func(context.Context, string) (quota.Result, error) {
		if queries++; renews {
			m.stored[""] = signIn("a-renewed", 90_000, 1_000_000)
		}
		return result(95), nil
	}
	signedIn(t, q, 95, 1, func(ctx context.Context, p *Poller, stored *memory, now *clockAt) {
		m = stored
		if err := p.Rotate(ctx); err != nil || p.Enabled() {
			t.Fatalf("Rotate turned switching on: %v", err)
		}
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		a := get(t, ctx, p, "a")
		if err := p.Switch(ctx, &a); err != nil {
			t.Fatal(err)
		}
		m.stored[""] = signIn("a", now.Now().Unix()+60, 1_000_000)
		if err := p.Rotate(ctx); !errors.Is(err, errRenewing) || p.ActiveDir() != "dir-a" || queries != 1 {
			t.Errorf("during a renewal: %v, %s, %d queries", err, p.ActiveDir(), queries)
		}
		renews = true
		if err := p.Rotate(ctx); err != nil || p.ActiveDir() != "dir-b" {
			t.Errorf("after the renewal: %v, %s", err, p.ActiveDir())
		}
		if !strings.Contains(string(m.stored[p.place("dir-a")]), "a-renewed") {
			t.Errorf("the renewed sign-in was lost: %s", m.stored[p.place("dir-a")])
		}
	})
}

func TestSigningOutKeepsTheOriginal(t *testing.T) {
	signedIn(t, nil, 1, 50, func(ctx context.Context, p *Poller, m *memory, _ *clockAt) {
		for _, step := range []func(context.Context) error{p.Disable, func(ctx context.Context) error { return p.Enable(ctx, "") }} {
			if err := p.Enable(ctx, ""); err != nil {
				t.Fatal(err)
			}
			active := p.ActiveDir()
			delete(m.stored, "")
			m.stored[p.place(active)] = signIn("again", 90_000, 1_500_000)
			if err := p.Rotate(ctx); err != nil && !errors.Is(err, errForeign) {
				t.Fatal(err)
			}
			if err := step(ctx); err != nil {
				t.Fatal(err)
			}
			if err := p.Disable(ctx); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(m.stored[""]), `"own"`) {
				t.Fatalf("the original sign-in was lost: %s", m.stored)
			}
		}
	})
}

func TestAFailedChangeIsUndoneAtOnce(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, _ *clockAt) {
		m.stop = 2
		if err := p.Enable(ctx, ""); !errors.Is(err, errStopped) {
			t.Fatal(err)
		}
		if p.Enabled() || len(m.stored) != 3 || !strings.Contains(string(m.stored[""]), `"own"`) {
			t.Errorf("enabled %v, stored %s", p.Enabled(), m.stored)
		}
	})
}

func TestAnExpiredSignInIsNoTarget(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		a, b := get(t, ctx, p, "a"), get(t, ctx, p, "b")
		if err := p.Switch(ctx, &a); err != nil {
			t.Fatal(err)
		}
		// Claude Code empties the tokens of a sign-in it could not renew.
		m.stored[p.place("dir-b")] = credential.SignIn(`{"accessToken":"","refreshToken":"","expiresAt":0,"refreshTokenExpiresAt":2000000000}`)
		if err := p.Switch(ctx, &b); err == nil || p.ActiveDir() != "dir-a" {
			t.Errorf("changed to a dead sign-in: %v", err)
		}
		if err := p.Store.SaveFailure(ctx, b, account.StatusLoginRequired, "expired", now.Now()); err != nil {
			t.Fatal(err)
		}
		m.stored[p.place("dir-b")] = signIn("b", 90_000, 2_000_000)
		b = get(t, ctx, p, "b")
		if err := p.Switch(ctx, &b); err == nil || p.ActiveDir() != "dir-a" {
			t.Errorf("changed to an account that must sign in: %v", err)
		}

		past, later := now.Now().Unix()-1, now.Now().Unix()+1000
		a.LoginExpiresAt, b.LoginExpiresAt, b.Status = &later, &past, account.StatusOK
		if got, ok := best([]account.Account{b}, account.DefaultGroup, use{}, now.Now()); ok {
			t.Errorf("best = %s, whose sign-in has expired", got.Name)
		}
		if target, _ := decide(situation{accounts: []account.Account{a, b}, active: "dir-b", group: account.DefaultGroup, pinned: true, now: now.Now()}); target.Name != "a" {
			t.Errorf("an expired sign-in stays in use")
		}
	})
}

func TestAnExpiredSignInIsLeftAtOnce(t *testing.T) {
	q := func(context.Context, string) (quota.Result, error) { return quota.Result{}, quota.ErrLoginRequired }
	signedIn(t, q, 1, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		m.stored[""] = signIn("dead", 0, m.stored[""].LoginExpiresAt()/1000)
		if err := p.Disable(ctx); err != nil || p.Enabled() {
			t.Errorf("Disable: %v", err)
		}
	})
}

func TestGroupsInUse(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		set := func(name string, change func(*account.Settings)) error { return p.Configure(ctx, name, change) }
		company := func(s *account.Settings) { s.Group = "company" }
		if err := set("b", company); err != nil {
			t.Fatal(err)
		}
		if err := p.Enable(ctx, ""); err == nil || !strings.Contains(err.Error(), "company, default") || p.Enabled() {
			t.Errorf("Enable guessed a group: %v", err)
		}
		if err := p.Enable(ctx, "none"); err == nil || p.Enabled() {
			t.Errorf("Enable accepted an unknown group: %v", err)
		}
		if err := p.Enable(ctx, account.DefaultGroup); err != nil || p.ActiveDir() != "dir-a" || p.Group(nil) != account.DefaultGroup {
			t.Fatalf("Enable: %v, %s in %s", err, p.ActiveDir(), p.Group(nil))
		}
		if err := p.Enable(ctx, "company"); err == nil || p.ActiveDir() != "dir-a" {
			t.Errorf("Enable changed the group: %v", err)
		}
		if err := set("a", company); err == nil {
			t.Error("the account in use changed its group")
		}
		if err := p.Store.SaveResult(ctx, get(t, ctx, p, "a"), result(99), true, now.Now()); err != nil {
			t.Fatal(err)
		}
		if err := p.Rotate(ctx); err != nil || p.ActiveDir() != "dir-a" {
			t.Errorf("Rotate left the group: %v, %s", err, p.ActiveDir())
		}
		b := get(t, ctx, p, "b")
		if err := p.Switch(ctx, &b); err != nil || p.ActiveDir() != "dir-b" || p.Group(nil) != "company" {
			t.Errorf("Switch: %v, %s in %s", err, p.ActiveDir(), p.Group(nil))
		}
		// Taking the chosen account out of switching ends that choice.
		if err := set("b", func(s *account.Settings) { s.Switching = account.SwitchingOff }); err != nil {
			t.Fatal(err)
		}
		if s, err := p.load(); err != nil || s.Pinned || s.Group != "company" {
			t.Errorf("state = %+v, %v", s, err)
		}
		// An account that is replaced or removed is followed by one of its group,
		// or by the original sign-in.
		if err := p.Moved(ctx, get(t, ctx, p, "b"), ""); err != nil || p.Enabled() || !strings.Contains(string(m.stored[""]), `"own"`) {
			t.Errorf("Moved: %v, enabled %v, default %s", err, p.Enabled(), m.stored[""])
		}
	})
}

func (m *memory) Lock(context.Context) (func(), error) {
	m.locked = true
	return func() { m.locked = false }, nil
}

func TestTheDefaultSignInIsChangedUnderTheLockOfClaudeCode(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, _ *clockAt) {
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		a, b := get(t, ctx, p, "a"), get(t, ctx, p, "b")
		steps := []error{p.Switch(ctx, &a), p.Switch(ctx, &b), p.Moved(ctx, b, ""), p.Disable(ctx)}
		if err := errors.Join(steps...); err != nil || p.Enabled() {
			t.Fatal(err)
		}
		if m.unlocked > 0 || m.locked {
			t.Errorf("%d writes without the lock, still locked %v", m.unlocked, m.locked)
		}
	})
}

// A running query reads the account's own sign-in, which a change takes away.
func TestAnAccountBeingQueriedIsNotPutInUse(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, _ *clockAt) {
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		a, b := get(t, ctx, p, "a"), get(t, ctx, p, "b")
		if err := p.Switch(ctx, &a); err != nil {
			t.Fatal(err)
		}
		lock, _, err := p.Lock(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if err := p.Switch(short, &b); err == nil || p.ActiveDir() != "dir-a" {
			t.Errorf("changed during a query: %v, %s", err, p.ActiveDir())
		}
		done := make(chan error)
		go func() { done <- p.Switch(ctx, &b) }()
		time.Sleep(100 * time.Millisecond)
		lock.Release()
		if err := <-done; err != nil || p.ActiveDir() != "dir-b" {
			t.Errorf("after the query: %v, %s", err, p.ActiveDir())
		}
	})
}

func TestAnExpiredTokenDoesNotHoldTheAccount(t *testing.T) {
	offline := errors.New("offline")
	q := func(context.Context, string) (quota.Result, error) { return quota.Result{}, offline }
	signedIn(t, q, 1, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		login := m.stored[""].LoginExpiresAt() / 1000
		// Shortly before it expires a session may renew it, so baton waits.
		m.stored[""] = signIn("old", now.Now().Unix()+60, login)
		if err := p.Disable(ctx); err == nil || !p.Enabled() {
			t.Errorf("Disable during a renewal: %v", err)
		}
		m.stored[""] = signIn("old", now.Now().Unix()-3600, login)
		if err := p.Disable(ctx); err != nil || p.Enabled() || !strings.Contains(string(m.stored[""]), `"own"`) {
			t.Errorf("Disable: %v, default %s", err, m.stored[""])
		}
	})
}

func TestADeadSuccessorIsPassedOver(t *testing.T) {
	signedIn(t, nil, 1, 1, func(ctx context.Context, p *Poller, m *memory, now *clockAt) {
		if err := p.Store.Create(ctx, "c", "dir-c", account.Credential{Login: &quota.Login{Email: "c@x.test"}}, result(1), account.DefaultSettings(), now.Now()); err != nil {
			t.Fatal(err)
		}
		m.stored[p.place("dir-c")] = signIn("c", 90_000, 5_000_000)
		if err := p.Enable(ctx, ""); err != nil {
			t.Fatal(err)
		}
		c := get(t, ctx, p, "c")
		if err := p.Switch(ctx, &c); err != nil {
			t.Fatal(err)
		}
		dead := credential.SignIn(`{"accessToken":"","refreshToken":"","expiresAt":0,"refreshTokenExpiresAt":2000000000}`)
		first, _ := best([]account.Account{get(t, ctx, p, "a"), get(t, ctx, p, "b")}, account.DefaultGroup, use{}, now.Now())
		m.stored[p.place(first.Dir)] = dead
		if err := p.Moved(ctx, c, ""); err != nil || p.ActiveDir() == "dir-c" || p.ActiveDir() == first.Dir {
			t.Fatalf("Moved: %v, %s", err, p.ActiveDir())
		}
		last := get(t, ctx, p, strings.TrimPrefix(p.ActiveDir(), "dir-"))
		delete(m.stored, p.place("dir-c"))
		if err := p.Moved(ctx, last, ""); err != nil || p.Enabled() || !strings.Contains(string(m.stored[""]), `"own"`) {
			t.Errorf("Moved without a successor: %v, default %s", err, m.stored[""])
		}
	})
}
