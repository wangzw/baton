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
		return errors.New("a daemon is already running outside the service; stop it first")
	}
	logFile := filepath.Join(string(h), "daemon.log")
	if err := service.Install(ctx, service.Definition{
		Command: []string{
			executable, "daemon", "--home", string(h), "--claude", querier.Claude,
			"--interval", params.Interval.String(), "--timeout", params.Timeout.String(),
		},
		Environment: serviceEnvironment(querier),
		Log:         logFile,
	}); err != nil {
		return fmt.Errorf("the service could not be installed: %w", err)
	}
	for deadline := time.Now().Add(serviceStart); !h.DaemonRunning(); {
		if time.Now().After(deadline) {
			where := logFile
			if runtime.GOOS != "darwin" {
				where = "journalctl --user -u baton"
			}
			return fmt.Errorf("the service is installed, but its daemon did not start; see %s", where)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	if runtime.GOOS == "linux" {
		p.note("note: the service ends when you log out; run loginctl enable-linger to keep it")
	}
	return p.printService("Installed and started the service: %s\n", true)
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
	var params uninstallParams
	if err := in.Decode(&params); err != nil {
		return err
	}
	p.json = params.JSON
	h, err := assembly.Open(params.Home)
	if err != nil {
		return err
	}
	if err := service.Uninstall(ctx); err != nil {
		return err
	}
	if newPoller(h, nil, nil).Enabled() {
		p.note("note: Claude Code still uses the account baton chose; run baton disable to put your own sign-in back")
	}
	return p.printService("Stopped and removed the service: %s\n", false)
}

func (p *program) printService(format string, installed bool) error {
	path, err := service.Path()
	if err != nil {
		return err
	}
	if p.json {
		return writeJSON(p.stdout, struct {
			Installed bool   `json:"installed"`
			File      string `json:"file"`
		}{installed, path})
	}
	_, err = fmt.Fprintf(p.stdout, format, path)
	return err
}
