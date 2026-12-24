package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	querier, err := runner(params.Claude, params.Timeout)
	if err != nil {
		return err
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if service.Installed() {
		if err := service.Stop(ctx); err != nil {
			return err
		}
	}
	if h.DaemonRunning() {
		return errOtherDaemon
	}
	if err := service.Install(ctx, service.Definition{
		Command: []string{
			executable, "daemon", "--home", string(h), "--claude", querier.Claude,
			"--interval", params.Interval.String(), "--timeout", params.Timeout.String(),
		},
		Environment: serviceEnvironment(querier),
		Log:         serviceLog(h),
	}); err != nil {
		return fmt.Errorf("the service could not be installed: %w", err)
	}
	if err := awaitDaemon(ctx, h); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		p.note("note: the service ends when you log out; run loginctl enable-linger to keep it")
	}
	return p.printService("Installed and started the service: %s\n", true, true)
}

func serviceLog(h assembly.Home) string { return filepath.Join(string(h), "daemon.log") }

func awaitDaemon(ctx context.Context, h assembly.Home) error {
	for deadline := time.Now().Add(serviceStart); !h.DaemonRunning(); {
		if time.Now().After(deadline) {
			where := serviceLog(h)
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
	return p.printService("The service is running: %s\n", true, true)
}

func (p *program) stopService(ctx context.Context, in config.Invocation) error {
	h, err := p.serviceHome(in)
	if err != nil {
		return err
	}
	if err := service.Stop(ctx); err != nil {
		return err
	}
	p.noteStillSwitched(h)
	return p.printService("Stopped the service until the next login: %s\n", true, false)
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
	installed := service.Installed()
	format := "The service is not installed; its file would be %s\n"
	if running {
		format = "The service is running: %s\n"
	} else if installed {
		format = "The service is installed, but not running: %s\n"
	}
	return p.printService(format, installed, running)
}

func (p *program) serviceHome(in config.Invocation) (assembly.Home, error) {
	var params serviceParams
	if err := in.Decode(&params); err != nil {
		return "", err
	}
	p.json = params.JSON
	return assembly.Open(params.Home)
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
	return p.printService("Stopped and removed the service: %s\n", false, false)
}

func (p *program) printService(format string, installed, running bool) error {
	path, err := service.Path()
	if err != nil {
		return err
	}
	if p.json {
		return writeJSON(p.stdout, struct {
			Installed bool   `json:"installed"`
			Running   bool   `json:"running"`
			File      string `json:"file"`
		}{installed, running, path})
	}
	_, err = fmt.Fprintf(p.stdout, format, path)
	return err
}
