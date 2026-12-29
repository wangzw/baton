package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vislake/speed/pkg/config"

	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/quota"
	"github.com/wangzw/baton/internal/service"
)

const serviceStart = 15 * time.Second

var errOtherDaemon = errors.New("a daemon is already running outside the service; stop it first")

func (p *program) installService(ctx context.Context, in config.Invocation) error {
	var params installParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	installed := service.Installed()
	p.keepOptions(&params)
	if params.Interval != 0 {
		p.note("note: %s", intervalIgnored)
	}
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	querier, err := runner(params.Claude, params.Timeout)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	enabled, err := service.Enabled(ctx)
	if err != nil {
		return err
	}
	running, err := service.Running(ctx)
	if err != nil {
		return err
	}
	if running {
		if err := service.Stop(ctx); err != nil {
			return err
		}
	}
	if h.DaemonRunning() {
		if running {
			return errors.Join(errOtherDaemon, service.Start(ctx))
		}
		return errOtherDaemon
	}
	command := []string{
		executable, "daemon", "--home", string(h), "--claude", querier.Claude,
		"--timeout", params.Timeout.String(),
	}
	if runtime.GOOS == "darwin" {
		// launchd never shortens a file. On Linux the journal limits itself.
		command = append(command, "--log-file", serviceLog(h))
	}
	if err := service.Install(ctx, service.Definition{
		Command:     command,
		Environment: serviceEnvironment(querier),
		Errors:      h.ErrorLog(),
	}); err != nil {
		return fmt.Errorf("the service could not be installed: %w", err)
	}
	if installed && !enabled {
		if err := service.SetEnabled(ctx, false); err != nil {
			return err
		}
		p.note("note: the service is still disabled, so it does not start at login; run baton service enable to change that")
	}
	if err := awaitDaemon(ctx, h); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		p.note("note: the service ends when you log out; run loginctl enable-linger to keep it")
	}
	return p.printService("Installed and started the service: %s\n", serviceState{Installed: true, Enabled: !installed || enabled, Running: true})
}

// keepOptions fills in the options that were not given, from the installed
// service where there is one.
func (p *program) keepOptions(params *installParams) {
	old := installedOptions()
	var kept []string
	keep := func(name string) string {
		if old[name] != "" {
			kept = append(kept, "--"+name+" "+strconv.Quote(old[name]))
		}
		return old[name]
	}
	if params.Home == "" {
		params.Home = keep("home")
	}
	if params.Claude == "" {
		params.Claude = "claude"
		// A program that is gone is looked for again.
		if _, err := exec.LookPath(old["claude"]); err == nil {
			params.Claude = keep("claude")
		}
	}
	duration := func(value *time.Duration, name string, usual time.Duration) {
		if *value != 0 {
			return
		}
		*value = usual
		if parsed, err := time.ParseDuration(old[name]); err == nil {
			*value = parsed
			keep(name)
		}
	}
	if old, err := time.ParseDuration(old["interval"]); err == nil && old != oldInterval && params.Interval == 0 {
		params.Interval = old
	}
	duration(&params.Timeout, "timeout", defaultTimeout)
	if len(kept) > 0 {
		p.note("note: kept from the installed service: %s", strings.Join(kept, " "))
	}
}

// installedOptions are the options of the installed daemon by name. It is empty
// when there is no service or its definition was not written by baton.
func installedOptions() map[string]string {
	command, err := service.Command()
	if err != nil || len(command) < 2 {
		return nil
	}
	options := map[string]string{}
	for i := 2; i+1 < len(command); i += 2 {
		options[strings.TrimPrefix(command[i], "--")] = command[i+1]
	}
	return options
}

func serviceLog(h assembly.Home) string { return filepath.Join(string(h), "daemon.log") }

func awaitDaemon(ctx context.Context, h assembly.Home) error {
	for deadline := time.Now().Add(serviceStart); !h.DaemonRunning(); {
		if time.Now().After(deadline) {
			where := h.ErrorLog() + " and " + serviceLog(h)
			if runtime.GOOS != "darwin" {
				where = "journalctl --user -u baton"
			}
			return fmt.Errorf("the service is installed, but no daemon started for %s; see %s", h, where)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}

func (p *program) startService(ctx context.Context, in config.Invocation) error {
	h, err := p.serviceHome(in)
	if err != nil {
		return err
	}
	running, err := service.Running(ctx)
	if err != nil {
		return err
	}
	if !running {
		if service.Installed() && h.DaemonRunning() {
			return errOtherDaemon
		}
		if err := service.Start(ctx); err != nil {
			return err
		}
	}
	if err := awaitDaemon(ctx, h); err != nil {
		return err
	}
	enabled, err := service.Enabled(ctx)
	if err != nil {
		return err
	}
	return p.printService("The service is running: %s\n", serviceState{Installed: true, Enabled: enabled, Running: true})
}

func (p *program) enableService(ctx context.Context, in config.Invocation) error {
	return p.setServiceEnabled(ctx, in, true)
}

func (p *program) disableService(ctx context.Context, in config.Invocation) error {
	return p.setServiceEnabled(ctx, in, false)
}

func (p *program) setServiceEnabled(ctx context.Context, in config.Invocation, enabled bool) error {
	if _, err := p.serviceHome(in); err != nil {
		return err
	}
	if err := service.SetEnabled(ctx, enabled); err != nil {
		return err
	}
	running, err := service.Running(ctx)
	if err != nil {
		return err
	}
	format := "The service no longer starts at login: %s\n"
	switch {
	case enabled:
		format = "The service starts at login: %s\n"
		if !running {
			p.note("note: it is not running now; run baton service start to start it")
		}
	case running:
		p.note("note: it is still running; run baton service stop to stop it")
	}
	return p.printService(format, serviceState{Installed: true, Enabled: enabled, Running: running})
}

func (p *program) stopService(ctx context.Context, in config.Invocation) error {
	h, err := p.serviceHome(in)
	if err != nil {
		return err
	}
	if err := service.Stop(ctx); err != nil {
		return err
	}
	enabled, err := service.Enabled(ctx)
	if err != nil {
		return err
	}
	p.noteStillSwitched(h)
	format := "Stopped the service: %s\n"
	if enabled {
		format = "Stopped the service until the next login: %s\n"
	}
	return p.printService(format, serviceState{Installed: true, Enabled: enabled})
}

func (p *program) serviceStatus(ctx context.Context, in config.Invocation) error {
	h, err := p.serviceHome(in)
	if err != nil {
		return err
	}
	running, err := service.Running(ctx)
	if err != nil {
		return err
	}
	if !running && h.DaemonRunning() {
		p.note("note: a daemon is running outside the service")
	}
	enabled, err := service.Enabled(ctx)
	if err != nil {
		return err
	}
	state := serviceState{Installed: service.Installed(), Enabled: enabled, Running: running}
	format := "The service is not installed; its file would be %s\n"
	if state.Installed {
		format = "The service is stopped"
		if running {
			format = "The service is running"
		}
		if enabled {
			format += " and starts at login: %s\n"
		} else {
			format += " and does not start at login: %s\n"
		}
	}
	return p.printService(format, state)
}

// serviceHome is the data directory of the installed service, whatever the
// command line says, because the service keeps to its own.
func (p *program) serviceHome(in config.Invocation) (assembly.Home, error) {
	var params serviceParams
	if err := in.Decode(&params); err != nil {
		return "", err
	}
	p.json = params.JSON
	return assembly.Open(cmp.Or(installedOptions()["home"], params.Home))
}

func (p *program) noteStillSwitched(h assembly.Home) {
	if newPoller(h, nil, nil).Enabled() {
		p.note("note: Claude Code still uses the account baton chose; run baton disable to put your own sign-in back")
	}
}

// serviceEnvironment keeps what a query needs from this environment, because a
// service does not read the shell's configuration.
func serviceEnvironment(querier quota.Runner) []string {
	directories := []string{filepath.Dir(querier.Claude), "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	environment := []string{"PATH=" + strings.Join(slices.Compact(directories), ":")}
	for _, name := range quota.NetworkVariables {
		if value, ok := os.LookupEnv(name); ok {
			environment = append(environment, name+"="+value)
		}
	}
	return environment
}

func (p *program) uninstallService(ctx context.Context, in config.Invocation) error {
	h, err := p.serviceHome(in)
	if err != nil {
		return err
	}
	if err := service.Uninstall(ctx); err != nil {
		return err
	}
	p.noteStillSwitched(h)
	return p.printService("Stopped and removed the service: %s\n", serviceState{})
}

type serviceState struct {
	Installed bool   `json:"installed"`
	Enabled   bool   `json:"enabled"`
	Running   bool   `json:"running"`
	File      string `json:"file"`
}

func (p *program) printService(format string, state serviceState) error {
	path, err := service.Path()
	if err != nil {
		return err
	}
	if p.json {
		state.File = path
		return writeJSON(p.stdout, state)
	}
	_, err = fmt.Fprintf(p.stdout, format, path)
	return err
}
