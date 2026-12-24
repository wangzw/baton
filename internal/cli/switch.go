package cli

import (
	"context"

	"github.com/vislake/speed/pkg/config"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/poll"
)

func (p *program) enable(ctx context.Context, in config.Invocation) error {
	var params enableParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	return p.change(ctx, params.Home, params.Claude, func(ctx context.Context, poller *poll.Poller) error {
		return poller.Enable(ctx)
	})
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
