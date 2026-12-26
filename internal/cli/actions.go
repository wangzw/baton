package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/vislake/speed/pkg/clock"
	"github.com/vislake/speed/pkg/config"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/credential"
	"github.com/wangzw/baton/internal/filelock"
	"github.com/wangzw/baton/internal/poll"
	"github.com/wangzw/baton/internal/quota"
)

const (
	maxNameLength = 64
	maxTokenBytes = 4096
)

var errInterval = fmt.Errorf("--interval must be at least %s, because every query uses quota", minInterval)

// commandLog lets only errors through, because commands print their own messages.
var commandLog = assembly.Log{Level: "error", Format: "text"}

// runner resolves the program now, because a query runs in another directory.
func runner(claude string, timeout time.Duration) (quota.Runner, error) {
	if timeout <= 0 {
		return quota.Runner{}, errors.New("--timeout must be greater than 0")
	}
	path, err := exec.LookPath(claude)
	if err != nil {
		return quota.Runner{}, fmt.Errorf("claude program %q not found; set its path with --claude or BATON_CLAUDE", claude)
	}
	if path, err = filepath.Abs(path); err != nil {
		return quota.Runner{}, err
	}
	return quota.Runner{Claude: path, Timeout: timeout}, nil
}

func newPoller(h assembly.Home, store *account.Store, querier poll.Querier) *poll.Poller {
	return &poll.Poller{Store: store, Querier: querier, SignIns: credential.Store{}, Dir: h.Accounts(), Clock: clock.Real()}
}

func (p *program) daemon(ctx context.Context, in config.Invocation) error {
	var params daemonParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	if params.Interval < minInterval {
		return errInterval
	}
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	if err := h.TrimErrorLog(); err != nil {
		return err
	}
	querier, err := runner(params.Claude, params.Timeout)
	if err != nil {
		return err
	}
	// The wait outlasts a list command, which probes this lock for an instant.
	lockCtx, cancel := context.WithTimeout(ctx, time.Second)
	lock, _, err := filelock.Wait(lockCtx, h.DaemonLock())
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("the daemon is already running")
		}
		return err
	}
	defer lock.Release()
	output := assembly.Log{Level: "info", Format: "text", File: params.LogFile}
	if p.json {
		output.Format = "json"
	}
	return h.Run(ctx, output, func(ctx context.Context, _ *account.Store) error {
		<-ctx.Done()
		return nil
	}, poll.Module(querier, h.Accounts(), params.Interval))
}

func (p *program) add(ctx context.Context, in config.Invocation) error {
	var params tokenParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	if err := checkName(params.Name); err != nil {
		return err
	}
	return p.withStore(ctx, params.Home, params.Claude, params.Timeout, func(ctx context.Context, s session) error {
		if _, err := s.store.Get(ctx, params.Name); err == nil {
			return account.ErrNameTaken
		} else if !errors.Is(err, account.ErrNotFound) {
			return err
		}
		token, err := p.readToken(ctx, params.TokenFile)
		if err != nil {
			return err
		}
		return p.enroll(ctx, s, params.Name, nil, "", func(context.Context, string) (account.Credential, error) {
			return account.Credential{Token: token}, nil
		})
	})
}

func (p *program) setToken(ctx context.Context, in config.Invocation) error {
	var params tokenParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	return p.withStore(ctx, params.Home, params.Claude, params.Timeout, func(ctx context.Context, s session) error {
		current, err := s.store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		token, err := p.readToken(ctx, params.TokenFile)
		if err != nil {
			return err
		}
		return p.enroll(ctx, s, params.Name, &current, "", func(context.Context, string) (account.Credential, error) {
			return account.Credential{Token: token}, nil
		})
	})
}

func (p *program) login(ctx context.Context, in config.Invocation) error {
	var params loginParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	if err := checkName(params.Name); err != nil {
		return err
	}
	if params.Group != "" {
		if err := checkLabel("group", params.Group); err != nil {
			return err
		}
	}
	return p.withStore(ctx, params.Home, params.Claude, params.Timeout, func(ctx context.Context, s session) error {
		var current *account.Account
		email := params.Email
		found, err := s.store.Get(ctx, params.Name)
		switch {
		case err == nil:
			current = &found
			if params.Group != "" && params.Group != found.Settings.Group && found.Auth == account.AuthOAuth {
				return fmt.Errorf("account %q is in group %q already; use baton set %s --group to move it", found.Name, found.Settings.Group, strconv.Quote(found.Name))
			}
			if email == "" {
				email = found.Email
			}
		case !errors.Is(err, account.ErrNotFound):
			return err
		}
		return p.enroll(ctx, s, params.Name, current, params.Group, func(ctx context.Context, path string) (account.Credential, error) {
			// The sign-in talks to a person, so standard output stays free for the result.
			login, err := s.runner.Login(ctx, path, email, p.stdin, p.stderr)
			if err != nil {
				return account.Credential{}, err
			}
			if params.Email != "" && !strings.EqualFold(login.Email, params.Email) {
				return account.Credential{}, fmt.Errorf("you signed in as %s, not as %s; sign in again and choose that account in the browser",
					identity(login.Email, login.Organization), params.Email)
			}
			credential := account.Credential{Login: &login}
			if current != nil && current.Auth == account.AuthOAuth && !s.store.Same(*current, credential) {
				return account.Credential{}, fmt.Errorf("you signed in as %s, but account %q belongs to %s; sign in again with that account or use another name",
					identity(login.Email, login.Organization), current.Name, identity(current.Email, current.Organization))
			}
			return credential, nil
		})
	})
}

func identity(email, organization string) string {
	if organization == "" {
		return email
	}
	return email + " (" + organization + ")"
}

type session struct {
	home   assembly.Home
	store  *account.Store
	runner quota.Runner
}

func (p *program) withStore(ctx context.Context, path, claude string, timeout time.Duration, action func(context.Context, session) error) error {
	h, err := assembly.Open(path)
	if err != nil {
		return err
	}
	run, err := runner(claude, timeout)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		return action(ctx, session{home: h, store: store, runner: run})
	})
}

// enroll obtains a credential in a new directory, reads the quota with it and
// saves both, as a new account or in place of what current has. A group is given
// only for an account that is not in one yet. Until then
// current keeps working; when a step fails, nothing of the attempt remains.
func (p *program) enroll(
	ctx context.Context, s session, name string, current *account.Account, group string,
	obtain func(ctx context.Context, path string) (account.Credential, error),
) error {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return err
	}
	dir := hex.EncodeToString(random)
	path := filepath.Join(s.home.Accounts(), dir)

	obtained, err := obtain(ctx, path)
	if err == nil {
		err = p.save(ctx, s, name, current, group, dir, obtained)
	}
	if err != nil {
		return fmt.Errorf("nothing was saved: %w", errors.Join(err, discard(ctx, s.runner, path, signedIn(ctx, path))))
	}
	if obtained.Login != nil {
		p.note("Signed in as %s", identity(obtained.Login.Email, obtained.Login.Organization))
	}
	if current != nil {
		moved := dir
		if obtained.Login == nil {
			moved = ""
		}
		if err := p.moved(ctx, newPoller(s.home, s.store, nil), *current, moved); err != nil {
			return fmt.Errorf("the account was updated, but running sessions still use its old sign-in: %w", err)
		}
		old := filepath.Join(s.home.Accounts(), current.Dir)
		if err := discard(ctx, s.runner, old, current.Auth == account.AuthOAuth); err != nil {
			return fmt.Errorf("the account was updated, but its old sign-in was not removed completely: %w", err)
		}
	}
	if obtained.Login != nil {
		a, err := s.store.Get(ctx, name)
		if err != nil {
			return err
		}
		if err := p.noteShared(ctx, s.store, a); err != nil {
			return err
		}
	}
	return p.printNamed(ctx, s.home, s.store, name)
}

// moved tells when nothing could take the place of an account in use.
func (p *program) moved(ctx context.Context, poller *poll.Poller, from account.Account, to string) error {
	before := poller.Enabled()
	err := poller.Moved(ctx, from, to)
	if before && !poller.Enabled() {
		p.note("note: no other account of group %q could take over, so switching is off and Claude Code uses your own sign-in again", from.Settings.Group)
	}
	return err
}

func (p *program) save(ctx context.Context, s session, name string, current *account.Account, group string, dir string, obtained account.Credential) error {
	if err := s.store.CheckAvailable(ctx, obtained, name); err != nil {
		return err
	}
	p.note("reading the quota...")
	result, err := s.runner.Query(ctx, filepath.Join(s.home.Accounts(), dir), obtained.Token, false)
	if err != nil {
		return err
	}
	if current == nil {
		settings := account.DefaultSettings()
		settings.Group = cmp.Or(group, settings.Group)
		return s.store.Create(ctx, name, dir, obtained, result, settings, p.now())
	}
	// The lock lets a query that still uses the old directory end first.
	lock, _, err := newPoller(s.home, s.store, nil).Lock(ctx, *current)
	if err != nil {
		return err
	}
	defer lock.Release()
	latest, err := s.store.Reload(ctx, current.ID)
	if err != nil {
		return err
	}
	if latest.Dir != current.Dir {
		return errors.New("the account was changed by another command in the meantime")
	}
	if group == "" || latest.Auth == account.AuthOAuth {
		group = latest.Settings.Group
	}
	return s.store.Replace(ctx, latest, dir, obtained, result, group, p.now())
}

func signedIn(ctx context.Context, path string) bool {
	found, err := credential.Store{}.Read(context.WithoutCancel(ctx), filepath.Join(path, "config"))
	return err != nil || found != nil
}

// discard signs a directory out and deletes it, even after ctx has ended.
func discard(ctx context.Context, run quota.Runner, path string, signedIn bool) error {
	var logoutErr error
	if _, err := os.Stat(path); signedIn && err == nil {
		logoutErr = run.Logout(context.WithoutCancel(ctx), path)
	}
	return errors.Join(logoutErr, os.RemoveAll(path))
}

func (p *program) refresh(ctx context.Context, in config.Invocation) error {
	var params refreshParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	querier, err := runner(params.Claude, params.Timeout)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		var accounts []account.Account
		if params.Name != "" {
			one, err := store.Get(ctx, params.Name)
			if err != nil {
				return err
			}
			accounts = append(accounts, one)
		} else if accounts, err = store.List(ctx); err != nil {
			return err
		}
		poller := newPoller(h, store, querier)
		failed := 0
		for _, a := range accounts {
			p.note("querying %s...", a.Name)
			if err := poller.Refresh(ctx, a); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				failed++
				p.note("%s: %v", a.Name, err)
			}
		}
		if params.Name != "" {
			err = p.printNamed(ctx, h, store, params.Name)
		} else {
			err = p.printAll(ctx, h, store, false)
		}
		if err == nil && failed > 0 {
			err = fmt.Errorf("%d of %d accounts could not be queried", failed, len(accounts))
		}
		return err
	})
}

func (p *program) list(ctx context.Context, in config.Invocation) error {
	var params listParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		return p.printAll(ctx, h, store, true)
	})
}

func (p *program) show(ctx context.Context, in config.Invocation) error {
	var params showParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		a, err := store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		if params.JSON {
			return writeJSON(p.stdout, p.view(h, a))
		}
		return p.printDetail(p.view(h, a))
	})
}

func (p *program) remove(ctx context.Context, in config.Invocation) error {
	var params removeParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		a, err := store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		var run quota.Runner
		if a.Auth == account.AuthOAuth {
			// Only a sign-in needs claude, to be ended.
			if run, err = runner(params.Claude, defaultTimeout); err != nil {
				return err
			}
		}
		poller := newPoller(h, store, nil)
		lock, _, err := poller.Lock(ctx, a)
		if err != nil {
			return err
		}
		defer lock.Release()
		if a, err = store.Reload(ctx, a.ID); err != nil {
			return err
		}
		// While its sign-in is in use the account stays, so that this can be repeated.
		if err := p.moved(ctx, poller, a, ""); err != nil {
			return err
		}
		if err := store.Delete(ctx, a.ID); err != nil {
			return err
		}
		if err := errors.Join(discard(ctx, run, poller.AccountDir(a), a.Auth == account.AuthOAuth), poller.RemoveLock(a)); err != nil {
			return fmt.Errorf("the account was removed, but not all that belongs to it: %w", err)
		}
		if p.json {
			return writeJSON(p.stdout, struct {
				Removed string `json:"removed"`
			}{a.Name})
		}
		text := "Removed account %q and signed it out.\n"
		if a.Auth == account.AuthToken {
			text = "Removed account %q. Its token is still valid; revoke it in your Claude account settings if you no longer need it.\n"
		}
		_, err = fmt.Fprintf(p.stdout, text, a.Name)
		return err
	})
}

func checkName(name string) error { return checkLabel("account name", name) }

// checkLabel refuses a name that a table could not show.
func checkLabel(what, name string) error {
	switch {
	case strings.TrimSpace(name) != name || name == "":
		return fmt.Errorf("the %s must not be empty or start or end with a space", what)
	case utf8.RuneCountInString(name) > maxNameLength:
		return fmt.Errorf("the %s must not be longer than %d characters", what, maxNameLength)
	case !utf8.ValidString(name) || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }):
		return fmt.Errorf("the %s contains characters that cannot be displayed", what)
	}
	return nil
}

func (p *program) readToken(ctx context.Context, path string) (string, error) {
	var content []byte
	var err error
	terminal, isFile := p.stdin.(*os.File)
	switch {
	case path == "-":
		content, err = io.ReadAll(io.LimitReader(p.stdin, maxTokenBytes+1))
	case path != "":
		var file *os.File
		if file, err = os.Open(path); err != nil {
			return "", err
		}
		defer func() { _ = file.Close() }()
		content, err = io.ReadAll(io.LimitReader(file, maxTokenBytes+1))
	case isFile && term.IsTerminal(int(terminal.Fd())):
		_, _ = fmt.Fprint(p.stderr, "Paste the token from claude setup-token (input is hidden): ")
		content, err = readHidden(ctx, int(terminal.Fd()))
		_, _ = fmt.Fprintln(p.stderr)
	default:
		return "", errors.New("standard input is not a terminal; give the token with --token-file")
	}
	if err != nil {
		return "", err
	}
	if len(content) > maxTokenBytes {
		return "", errors.New("the token is too long")
	}
	// A token copied from a narrow terminal can carry line breaks.
	token := strings.Join(strings.Fields(string(content)), "")
	if token == "" {
		return "", errors.New("the token is empty")
	}
	if strings.HasPrefix(token, "sk-ant-api") {
		return "", errors.New("this is an API key, not a token from claude setup-token")
	}
	if strings.ContainsFunc(token, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return "", errors.New("the token contains invalid characters")
	}
	return token, nil
}

// readHidden reads one line without echo. When ctx ends first it restores the
// terminal, because the read itself cannot be interrupted.
func readHidden(ctx context.Context, fd int) ([]byte, error) {
	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}
	type line struct {
		content []byte
		err     error
	}
	read := make(chan line, 1)
	go func() {
		content, err := term.ReadPassword(fd)
		read <- line{content, err}
	}()
	select {
	case got := <-read:
		return got.content, got.err
	case <-ctx.Done():
		return nil, errors.Join(errors.New("cancelled"), term.Restore(fd, state))
	}
}
