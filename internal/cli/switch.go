package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vislake/speed/pkg/config"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/poll"
)

// accountDialogVariable lets a session go on after its account changed. Without
// it Claude Code stops the session and asks.
const accountDialogVariable = "CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG"

func (p *program) enable(ctx context.Context, in config.Invocation) error {
	var params enableParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	err := p.change(ctx, params.Home, params.Claude, func(ctx context.Context, poller *poll.Poller) error {
		return poller.Enable(ctx, params.Group)
	})
	if err == nil && !accountDialogOff() {
		p.note(`note: Claude Code stops a running session when its account changes, until you answer.
To let sessions go on, add this to ~/.claude/settings.json and restart open sessions:
  "env": {"%s": "1"}
Their earlier messages are then sent with the new account, and the administrators
of its organization may be able to read them.`, accountDialogVariable)
	}
	return err
}

func (p *program) set(ctx context.Context, in config.Invocation) error {
	var params setParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	change, err := settingsChange(params)
	if err != nil {
		return err
	}
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		poller := newPoller(h, store, nil)
		before, err := store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		if err := poller.Configure(ctx, params.Name, change); err != nil {
			return err
		}
		a, err := store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		if a.Settings.Switching != account.SwitchingAuto && a.Settings.Switching != before.Settings.Switching && poller.ActiveDir() == a.Dir {
			when := "another account of group %q has room"
			if a.Settings.Switching == account.SwitchingReserve {
				when = "an auto account of group %q can serve for 15 minutes"
			}
			p.note("note: Claude Code uses %s now; the daemon leaves it when "+when, a.Name, a.Settings.Group)
		}
		if params.Group != "" {
			if err := p.noteShared(ctx, store, a); err != nil {
				return err
			}
		}
		return p.printNamed(ctx, h, store, params.Name)
	})
}

// settingsChange checks the options of set and returns what they change.
func settingsChange(params setParams) (func(*account.Settings), error) {
	mode := account.Switching(params.Switching)
	switch mode {
	case "", account.SwitchingAuto, account.SwitchingReserve, account.SwitchingOff:
	default:
		return nil, errors.New("--switching must be auto, reserve or off")
	}
	if params.Group != "" {
		if err := checkLabel("group", params.Group); err != nil {
			return nil, err
		}
	}
	// limit reads a limit that was given: a percentage, or 0 for the default.
	limit := func(option, text string) (value float64, given bool, err error) {
		switch text {
		case "":
			return 0, false, nil
		case "default":
			return 0, true, nil
		}
		percent, err := strconv.Atoi(strings.TrimSuffix(text, "%"))
		if err != nil || percent < 1 || percent > 100 {
			return 0, false, fmt.Errorf("%s must be a whole number from 1 to 100, or default", option)
		}
		return float64(percent), true, nil
	}
	five, fiveGiven, err := limit("--max-5h", params.Max5h)
	if err != nil {
		return nil, err
	}
	seven, sevenGiven, err := limit("--max-7d", params.Max7d)
	if err != nil {
		return nil, err
	}
	if mode == "" && params.Group == "" && !fiveGiven && !sevenGiven {
		return nil, errors.New("nothing to change; give --switching, --group, --max-5h or --max-7d")
	}
	return func(s *account.Settings) {
		s.Switching = cmp.Or(mode, s.Switching)
		s.Group = cmp.Or(params.Group, s.Group)
		if fiveGiven {
			s.FiveHourLimit = five
		}
		if sevenGiven {
			s.SevenDayLimit = seven
		}
	}, nil
}

// noteShared tells when baton may switch between a and an account of another
// organization, because a session then takes its conversation along.
func (p *program) noteShared(ctx context.Context, store *account.Store, a account.Account) error {
	accounts, err := store.List(ctx)
	if err != nil {
		return err
	}
	for _, other := range accounts {
		if other.ID != a.ID && other.Auth == account.AuthOAuth && other.Settings.Group == a.Settings.Group && other.Organization != a.Organization {
			p.note(`note: group %q has accounts of different organizations, such as %s and %s. A session that
is switched sends its earlier messages with the new account. To keep them apart, run
  baton set %s --group OTHER`, a.Settings.Group, a.Name, other.Name, strconv.Quote(a.Name))
			return nil
		}
	}
	return nil
}

// accountDialogOff reads the user settings, which apply to every session, and
// the environment that sessions started from this shell inherit.
func accountDialogOff() bool {
	value := os.Getenv(accountDialogVariable)
	if home, err := os.UserHomeDir(); err == nil {
		content, _ := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
		var settings struct {
			Env map[string]any `json:"env"`
		}
		if json.Unmarshal(content, &settings) == nil {
			if set, ok := settings.Env[accountDialogVariable].(string); ok {
				value = set
			}
		}
	}
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (p *program) disable(ctx context.Context, in config.Invocation) error {
	var params disableParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	return p.change(ctx, params.Home, params.Claude, func(ctx context.Context, poller *poll.Poller) error {
		return poller.Disable(ctx)
	})
}

func (p *program) switchTo(ctx context.Context, in config.Invocation) error {
	var params switchParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	return p.change(ctx, params.Home, params.Claude, func(ctx context.Context, poller *poll.Poller) error {
		if params.Name == "" {
			return poller.Switch(ctx, nil)
		}
		a, err := poller.Store.Get(ctx, params.Name)
		if err != nil {
			return err
		}
		accounts, err := poller.Store.List(ctx)
		if err != nil {
			return err
		}
		before := poller.Group(accounts)
		if err := poller.Switch(ctx, &a); err != nil {
			return err
		}
		if after := poller.Group(accounts); after != before {
			p.note("note: baton now switches within group %q; open sessions send their earlier messages with account %q", after, a.Name)
		}
		return nil
	})
}

func (p *program) change(ctx context.Context, path, claude string, action func(context.Context, *poll.Poller) error) error {
	h, err := assembly.Open(path)
	if err != nil {
		return err
	}
	querier, err := runner(claude, defaultTimeout)
	if err != nil {
		return err
	}
	return h.Run(ctx, commandLog, func(ctx context.Context, store *account.Store) error {
		if err := action(ctx, newPoller(h, store, querier)); err != nil {
			return err
		}
		return p.printAll(ctx, h, store, false)
	})
}
