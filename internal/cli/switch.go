package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
		return poller.Enable(ctx)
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
	var params enableParams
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
		return poller.Switch(ctx, &a)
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
		return p.printAll(ctx, h, store)
	})
}
