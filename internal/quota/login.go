package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Login is the account a directory is signed in to. ExpiresAt is in Unix
// seconds and nil when Claude Code did not report it.
type Login struct {
	Email          string
	Organization   string
	OrganizationID string
	Plan           string
	ExpiresAt      *int64
}

// loginEnvironment lists the further variables a sign-in needs to open a
// browser and to draw its prompt.
var loginEnvironment = []string{
	"TERM", "BROWSER", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR",
	"DBUS_SESSION_BUS_ADDRESS", "SSH_CONNECTION", "SSH_TTY",
}

func (r Runner) command(ctx context.Context, dir string, arguments ...string) (*exec.Cmd, error) {
	configDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, r.Claude, arguments...)
	cmd.Dir = dir
	cmd.Env = environment(configDir, "")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = killWait
	return cmd, nil
}

// Login runs Claude Code's own browser sign-in and keeps the result under dir.
// The person answers on in and reads out.
func (r Runner) Login(ctx context.Context, dir, email string, in io.Reader, out io.Writer) (Login, error) {
	arguments := []string{"auth", "login", "--claudeai"}
	if email != "" {
		arguments = append(arguments, "--email", email)
	}
	if err := r.interact(ctx, dir, in, out, arguments...); err != nil {
		return Login{}, err
	}
	return r.status(ctx, dir)
}

func (r Runner) interact(ctx context.Context, dir string, in io.Reader, out io.Writer, arguments ...string) error {
	cmd, err := r.command(ctx, dir, arguments...)
	if err != nil {
		return err
	}
	for _, name := range loginEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	// The sign-in stays in this process group, because a background group
	// cannot read from the terminal.
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("the sign-in was cancelled")
		}
		return fmt.Errorf("the sign-in failed: %w", err)
	}
	return nil
}

func (r Runner) status(ctx context.Context, dir string) (Login, error) {
	statusCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	cmd, err := r.command(statusCtx, dir, "auth", "status", "--json")
	if err != nil {
		return Login{}, err
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	runErr := cmd.Run()
	var status struct {
		LoggedIn     bool   `json:"loggedIn"`
		Method       string `json:"authMethod"`
		Email        string `json:"email"`
		Organization string `json:"orgName"`
		ID           string `json:"orgId"`
		Plan         string `json:"subscriptionType"`
		ExpiresAt    string `json:"loginExpiresAt"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &status); err != nil {
		return Login{}, fmt.Errorf("claude auth status could not be read: %w", errors.Join(runErr, err))
	}
	switch {
	case !status.LoggedIn:
		return Login{}, errors.New("claude is not signed in after the sign-in")
	case status.Method != "claude.ai":
		return Login{}, fmt.Errorf("the sign-in is of type %q, not a Claude subscription", status.Method)
	case status.Email == "":
		return Login{}, errors.New("claude did not report which account is signed in")
	}
	login := Login{
		Email: status.Email, Organization: status.Organization, OrganizationID: status.ID, Plan: status.Plan,
	}
	if at, err := time.Parse(time.RFC3339, status.ExpiresAt); err == nil {
		seconds := at.Unix()
		login.ExpiresAt = &seconds
	}
	return login, nil
}

// Logout ends the sign-in that belongs to dir.
func (r Runner) Logout(ctx context.Context, dir string) error {
	logoutCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	cmd, err := r.command(logoutCtx, dir, "auth", "logout")
	if err != nil {
		return err
	}
	output := &limitedBuffer{limit: maxStderr}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("claude auth logout failed: %s", clean(err.Error()+" "+output.String(), ""))
	}
	return nil
}
