// Package cli is baton's command line.
package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/vislake/speed/pkg/config"
	"github.com/vislake/speed/pkg/core"
)

// Version is the program's version, which the Makefile sets.
var Version = "dev"

const (
	defaultTimeout = 2 * time.Minute
	// oldInterval is the interval that earlier versions wrote into the service
	// when none was given.
	oldInterval = 5 * time.Minute
)

const intervalIgnored = "--interval and BATON_INTERVAL are deprecated and ignored; baton chooses the time between two queries itself"

type (
	daemonParams struct {
		Home    string        `config:"home"`
		Claude  string        `config:"claude"`
		Timeout time.Duration `config:"timeout"`
		// Interval is accepted and ignored, because the definitions of services
		// installed by earlier versions contain it.
		Interval time.Duration `config:"interval"`
		JSON     bool          `config:"json"`
		LogFile  string        `config:"log-file"`
	}
	installParams struct {
		Home    string        `config:"home"`
		Claude  string        `config:"claude"`
		Timeout time.Duration `config:"timeout"`
		// Interval is accepted and ignored, because the definitions of services
		// installed by earlier versions contain it.
		Interval time.Duration `config:"interval"`
		JSON     bool          `config:"json"`
	}
	tokenParams struct {
		Home      string        `config:"home"`
		Claude    string        `config:"claude"`
		Timeout   time.Duration `config:"timeout"`
		TokenFile string        `config:"token-file"`
		Name      string        `config:"name"`
		JSON      bool          `config:"json"`
	}
	loginParams struct {
		Home    string        `config:"home"`
		Claude  string        `config:"claude"`
		Timeout time.Duration `config:"timeout"`
		Email   string        `config:"email"`
		Group   string        `config:"group"`
		Name    string        `config:"name"`
		JSON    bool          `config:"json"`
	}
	refreshParams struct {
		Home    string        `config:"home"`
		Claude  string        `config:"claude"`
		Timeout time.Duration `config:"timeout"`
		Name    string        `config:"name"`
		JSON    bool          `config:"json"`
	}
	listParams struct {
		Home string `config:"home"`
		JSON bool   `config:"json"`
	}
	showParams struct {
		Home string `config:"home"`
		JSON bool   `config:"json"`
		Name string `config:"name"`
	}
	serviceParams struct {
		Home string `config:"home"`
		JSON bool   `config:"json"`
	}
	versionParams struct {
		JSON bool `config:"json"`
	}
	enableParams struct {
		Home   string `config:"home"`
		Claude string `config:"claude"`
		JSON   bool   `config:"json"`
		Group  string `config:"group"`
	}
	disableParams struct {
		Home   string `config:"home"`
		Claude string `config:"claude"`
		JSON   bool   `config:"json"`
	}
	setParams struct {
		Home      string `config:"home"`
		JSON      bool   `config:"json"`
		Name      string `config:"name"`
		Switching string `config:"switching"`
		Group     string `config:"group"`
		Max5h     string `config:"max-5h"`
		Max7d     string `config:"max-7d"`
	}
	switchParams struct {
		Home   string `config:"home"`
		Claude string `config:"claude"`
		Name   string `config:"name"`
		JSON   bool   `config:"json"`
	}
	removeParams struct {
		Home   string `config:"home"`
		Claude string `config:"claude"`
		JSON   bool   `config:"json"`
		Name   string `config:"name"`
	}
)

// items declares the options named by keys.
func items(keys ...string) map[string]config.Item {
	flagOnly := func(name, placeholder, description string) config.Item {
		return config.Item{Origins: config.OriginFlag, FlagName: name, Placeholder: placeholder, Description: description}
	}
	withEnv := func(name, env, placeholder, description string) config.Item {
		item := flagOnly(name, placeholder, description+" (environment variable "+env+")")
		item.Origins |= config.OriginEnv
		item.EnvName = env
		return item
	}
	all := map[string]config.Item{
		"home":       withEnv("home", "BATON_HOME", "DIR", "data directory, ~/.baton when not given"),
		"claude":     withEnv("claude", "BATON_CLAUDE", "PATH", "name or path of the claude program"),
		"timeout":    withEnv("timeout", "BATON_TIMEOUT", "DURATION", "longest time one query may take"),
		"interval":   withEnv("interval", "BATON_INTERVAL", "DURATION", "deprecated and ignored: baton chooses the time between two queries itself"),
		"log-file":   flagOnly("log-file", "PATH", "write the log to this file, which is rotated, instead of standard error"),
		"group":      flagOnly("group", "NAME", "group of accounts that baton switches between; it never leaves one by itself"),
		"switching":  flagOnly("switching", "MODE", "auto takes part in switching, reserve only when no auto account has quota left, off never"),
		"max-5h":     flagOnly("max-5h", "PERCENT", "leave the account when it has used this much of its 5 hours, 1 to 100 or default"),
		"max-7d":     flagOnly("max-7d", "PERCENT", "leave the account when it has used this much of its 7 days, 1 to 100 or default"),
		"json":       flagOnly("json", "", "print JSON"),
		"email":      flagOnly("email", "EMAIL", "fill in this email address on the sign-in page and accept no other account"),
		"token-file": flagOnly("token-file", "PATH", "read the token from this file, - for standard input; prompts when not given"),
	}
	chosen := make(map[string]config.Item, len(keys))
	for _, key := range keys {
		chosen[key] = all[key]
	}
	return chosen
}

type program struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	now            func() time.Time
	// json is the command's --json option.
	json bool
	// failure is an action's error, which Main reports itself.
	failure error
}

// Main runs the command line and returns the exit status: 0 for success, 1 for
// a failed command and 2 for a command line that cannot be read.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	p := &program{stdin: stdin, stdout: stdout, stderr: stderr, now: time.Now}
	return p.run(ctx, args)
}

func (p *program) run(ctx context.Context, args []string) int {
	err := p.app(args).Execute(ctx)
	if p.failure != nil {
		p.printFailure()
		return 1
	}
	if err != nil {
		return 2
	}
	return 0
}

func (p *program) app(args []string) *config.App {
	reg := core.New()
	reg.Register(config.Module())
	app := config.NewApp(reg).WithArgs(args...).WithStreams(p.stdout, p.stderr)
	root := app.Root()
	name := []config.Arg{{Path: "name", Name: "NAME", Required: true}}

	p.command(root, "daemon", p.daemon, config.ClientSpec{
		Short:  "run in the foreground and query every account on a schedule",
		Params: daemonParams{Claude: "claude", Timeout: defaultTimeout},
		Items:  items("home", "claude", "timeout", "interval", "log-file", "json"),
	})
	service := root.Sub("service")
	service.Describe("run the daemon as a service of this user", "")
	p.command(service, "install", p.installService, config.ClientSpec{
		Short:  "install the service and start it now and at every login, or update it and keep the options not given",
		Params: installParams{}, Items: items("home", "claude", "timeout", "interval", "json"),
	})
	p.command(service, "start", p.startService, config.ClientSpec{
		Short: "start the installed service", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(service, "stop", p.stopService, config.ClientSpec{
		Short: "stop the service; it starts again at the next login unless it is disabled", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(service, "enable", p.enableService, config.ClientSpec{
		Short: "start the service at every login", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(service, "disable", p.disableService, config.ClientSpec{
		Short: "do not start the service at login", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(service, "status", p.serviceStatus, config.ClientSpec{
		Short: "show whether the service is installed, running and started at login", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(service, "uninstall", p.uninstallService, config.ClientSpec{
		Short: "stop the service and remove it", Params: serviceParams{}, Items: items("home", "json"),
	})
	p.command(root, "login", p.login, config.ClientSpec{
		Short:  "sign in to an account in the browser, adding it when it is new",
		Params: loginParams{Claude: "claude", Timeout: defaultTimeout},
		Items:  items("home", "claude", "timeout", "email", "group", "json"),
		Args:   name,
	})
	p.command(root, "add", p.add, config.ClientSpec{
		Short:  "add an account with a token from claude setup-token",
		Params: tokenParams{Claude: "claude", Timeout: defaultTimeout},
		Items:  items("home", "claude", "timeout", "token-file", "json"),
		Args:   name,
	})
	p.command(root, "set-token", p.setToken, config.ClientSpec{
		Short:  "replace the token of an account",
		Params: tokenParams{Claude: "claude", Timeout: defaultTimeout},
		Items:  items("home", "claude", "timeout", "token-file", "json"),
		Args:   name,
	})
	p.command(root, "refresh", p.refresh, config.ClientSpec{
		Short:  "query one account now, or all of them without a name",
		Params: refreshParams{Claude: "claude", Timeout: defaultTimeout},
		Items:  items("home", "claude", "timeout", "json"),
		Args:   []config.Arg{{Path: "name", Name: "NAME"}},
	})
	p.command(root, "set", p.set, config.ClientSpec{
		Short: "decide how baton may use an account when it switches", Params: setParams{},
		Items: items("home", "switching", "group", "max-5h", "max-7d", "json"), Args: name,
	})
	p.command(root, "enable", p.enable, config.ClientSpec{
		Short:  "let baton choose the account that Claude Code uses",
		Params: enableParams{Claude: "claude"}, Items: items("home", "claude", "group", "json"),
	})
	p.command(root, "disable", p.disable, config.ClientSpec{
		Short:  "stop choosing and put the original sign-in of Claude Code back",
		Params: disableParams{Claude: "claude"}, Items: items("home", "claude", "json"),
	})
	p.command(root, "switch", p.switchTo, config.ClientSpec{
		Short:  "change the account that Claude Code uses, to the best one without a name",
		Params: switchParams{Claude: "claude"},
		Items:  items("home", "claude", "json"),
		Args:   []config.Arg{{Path: "name", Name: "NAME"}},
	})
	p.command(root, "list", p.list, config.ClientSpec{
		Short: "show the quota of every account", Params: listParams{}, Items: items("home", "json"),
	})
	p.command(root, "show", p.show, config.ClientSpec{
		Short: "show one account in detail", Params: showParams{}, Items: items("home", "json"), Args: name,
	})
	p.command(root, "remove", p.remove, config.ClientSpec{
		Short: "remove an account and its token or sign-in", Params: removeParams{Claude: "claude"}, Items: items("home", "claude", "json"), Args: name,
	})
	p.command(root, "version", p.version, config.ClientSpec{Short: "print the version", Params: versionParams{}, Items: items("json")})
	return app
}

func (p *program) command(root *config.Command, use string, action config.ClientAction, spec config.ClientSpec) {
	root.Sub(use).Client(spec, func(ctx context.Context, in config.Invocation) error {
		// The library would print a returned error as well.
		p.failure = action(ctx, in)
		return nil
	})
}

func (p *program) printFailure() {
	if p.json {
		_ = writeJSON(p.stderr, struct {
			Error string `json:"error"`
		}{p.failure.Error()})
		return
	}
	_, _ = fmt.Fprintln(p.stderr, "baton:", p.failure)
}

// note tells a person what is happening. With --json it says nothing.
func (p *program) note(format string, args ...any) {
	if !p.json {
		_, _ = fmt.Fprintf(p.stderr, format+"\n", args...)
	}
}

func (p *program) version(_ context.Context, in config.Invocation) error {
	var params versionParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	if p.json = params.JSON; p.json {
		return writeJSON(p.stdout, struct {
			Version string `json:"version"`
		}{Version})
	}
	_, err := fmt.Fprintln(p.stdout, "baton", Version)
	return err
}
