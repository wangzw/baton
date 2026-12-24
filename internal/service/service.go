// Package service runs the daemon as a service of the user: a launchd agent on
// macOS and a systemd user unit on Linux.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	label       = "com.wangzw.baton"
	unit        = "baton.service"
	stopTimeout = 30 * time.Second
)

// ErrNotInstalled reports that there is no service to act on.
var ErrNotInstalled = errors.New("the service is not installed")

// Definition is what the service runs.
type Definition struct {
	// Command is the program, as an absolute path, and its arguments.
	Command []string
	// Environment holds entries of the form NAME=value.
	Environment []string
	// Errors is the file that receives standard error on macOS. systemd keeps
	// it in its journal.
	Errors string
}

// Path is the file that defines the service.
func Path() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", label+".plist"), nil
	case "linux":
		config := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(config) {
			config = filepath.Join(home, ".config")
		}
		return filepath.Join(config, "systemd", "user", unit), nil
	}
	return "", fmt.Errorf("services are not supported on %s", runtime.GOOS)
}

// Installed reports whether the service is defined.
func Installed() bool {
	path, err := Path()
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// Install defines the service, replacing an earlier definition, and starts it
// now and at every login.
func Install(ctx context.Context, d Definition) error {
	for _, value := range slices.Concat(d.Command, d.Environment, []string{d.Errors}) {
		if strings.ContainsFunc(value, func(r rune) bool { return r < ' ' }) {
			return errors.New("a path or variable of the service contains a control character")
		}
	}
	path, err := Path()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "darwin" {
		// launchd keeps running what it loaded, so the old service goes first.
		if err := unload(ctx); err != nil {
			return err
		}
		if err := write(path, plist(d)); err != nil {
			return err
		}
		return load(ctx, path)
	}
	if err := write(path, systemdUnit(d)); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "--user", "daemon-reload"); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "--user", "enable", unit); err != nil {
		return err
	}
	return run(ctx, "systemctl", "--user", "restart", unit)
}

// Running reports whether the program of the service runs.
func Running(ctx context.Context) (bool, error) {
	if !Installed() {
		return false, nil
	}
	if runtime.GOOS == "darwin" {
		output, err := exec.CommandContext(ctx, "launchctl", "print", target()).Output()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return false, err
		}
		return bytes.Contains(output, []byte("\n\tstate = running\n")), ctx.Err()
	}
	// The state is on standard output, with a failing status unless it is active.
	output, err := exec.CommandContext(ctx, "systemctl", "--user", "is-active", unit).Output()
	state := strings.TrimSpace(string(output))
	if state == "" && err != nil {
		return false, fmt.Errorf("systemctl --user is-active %s: %w", unit, err)
	}
	return state == "active", ctx.Err()
}

// Enabled reports whether the service starts at login.
func Enabled(ctx context.Context) (bool, error) {
	if !Installed() {
		return false, nil
	}
	if runtime.GOOS == "darwin" {
		// Unlike the domain of the desktop session, this one also exists for a
		// user who is only signed in over SSH. launchd starts a service unless it
		// is told otherwise.
		output, err := exec.CommandContext(ctx, "launchctl", "print-disabled", "user/"+strconv.Itoa(os.Getuid())).Output()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			return false, err
		}
		return !bytes.Contains(output, []byte(`"`+label+`" => disabled`)), ctx.Err()
	}
	output, err := exec.CommandContext(ctx, "systemctl", "--user", "is-enabled", unit).Output()
	state := strings.TrimSpace(string(output))
	if state == "" && err != nil {
		return false, fmt.Errorf("systemctl --user is-enabled %s: %w", unit, err)
	}
	return state == "enabled", ctx.Err()
}

// SetEnabled decides whether the service starts at login. It neither starts nor
// stops it now.
func SetEnabled(ctx context.Context, enabled bool) error {
	if !Installed() {
		return ErrNotInstalled
	}
	action := "disable"
	if enabled {
		action = "enable"
	}
	if runtime.GOOS == "darwin" {
		return run(ctx, "launchctl", action, target())
	}
	return run(ctx, "systemctl", "--user", action, unit)
}

// Start runs the installed service as it is defined.
func Start(ctx context.Context) error {
	if !Installed() {
		return ErrNotInstalled
	}
	if runtime.GOOS != "darwin" {
		return run(ctx, "systemctl", "--user", "start", unit)
	}
	path, err := Path()
	if err != nil {
		return err
	}
	// A loaded service that does not run is waiting to be restarted.
	if loaded(ctx) {
		return run(ctx, "launchctl", "kickstart", target())
	}
	enabled, err := Enabled(ctx)
	if err != nil {
		return err
	}
	err = load(ctx, path)
	if !enabled {
		// launchd only loads an enabled service.
		err = errors.Join(err, SetEnabled(context.WithoutCancel(ctx), false))
	}
	return err
}

// Stop ends the running service. An enabled one starts again at the next login.
func Stop(ctx context.Context) error {
	if !Installed() {
		return ErrNotInstalled
	}
	if runtime.GOOS == "darwin" {
		return unload(ctx)
	}
	return run(ctx, "systemctl", "--user", "stop", unit)
}

// Uninstall stops the service and removes its definition.
func Uninstall(ctx context.Context) error {
	path, err := Path()
	if err != nil {
		return err
	}
	if !Installed() {
		return ErrNotInstalled
	}
	if runtime.GOOS == "darwin" {
		if err := unload(ctx); err != nil {
			return err
		}
		return os.Remove(path)
	}
	if err := run(ctx, "systemctl", "--user", "disable", "--now", unit); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	return run(ctx, "systemctl", "--user", "daemon-reload")
}

func domain() string { return "gui/" + strconv.Itoa(os.Getuid()) }
func target() string { return domain() + "/" + label }

func loaded(ctx context.Context) bool {
	return exec.CommandContext(ctx, "launchctl", "print", target()).Run() == nil
}

func load(ctx context.Context, path string) error {
	if err := run(ctx, "launchctl", "enable", target()); err != nil {
		return err
	}
	return run(ctx, "launchctl", "bootstrap", domain(), path)
}

// unload removes the service from launchd and waits until it has ended, since
// launchd does not take a service in again before.
func unload(ctx context.Context) error {
	if !loaded(ctx) {
		return ctx.Err()
	}
	bootoutErr := run(ctx, "launchctl", "bootout", target())
	for deadline := time.Now().Add(stopTimeout); loaded(ctx); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return errors.Join(errors.New("the running service did not stop"), bootoutErr)
		}
	}
	return ctx.Err()
}

func run(ctx context.Context, name string, arguments ...string) error {
	output, err := exec.CommandContext(ctx, name, arguments...).CombinedOutput()
	if err == nil {
		return nil
	}
	detail := strings.Join(strings.Fields(string(output)), " ")
	return fmt.Errorf("%s %s: %w: %s", name, strings.Join(arguments, " "), err, detail)
}

// write keeps the file private, because a proxy address can hold a password.
func write(path string, content []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".baton-*")
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(content)
	err = errors.Join(writeErr, temporary.Close())
	if err == nil {
		err = os.Rename(temporary.Name(), path)
	}
	if err != nil {
		if removeErr := os.Remove(temporary.Name()); !errors.Is(removeErr, fs.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	return err
}

func plist(d Definition) []byte {
	var b bytes.Buffer
	text := func(indent, element, value string) {
		b.WriteString(indent + "<" + element + ">")
		_ = xml.EscapeText(&b, []byte(value))
		b.WriteString("</" + element + ">\n")
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>` + label + `</string>
	<key>ProgramArguments</key>
	<array>
`)
	for _, argument := range d.Command {
		text("\t\t", "string", argument)
	}
	b.WriteString("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, entry := range d.Environment {
		name, value, _ := strings.Cut(entry, "=")
		text("\t\t", "key", name)
		text("\t\t", "string", value)
	}
	b.WriteString(`	</dict>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>30</integer>
	<key>StandardErrorPath</key>
`)
	text("\t", "string", d.Errors)
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes()
}

func systemdUnit(d Definition) []byte {
	// systemd expands % everywhere and $ in commands.
	quote := func(value string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`).Replace(value) + `"`
	}
	var b bytes.Buffer
	b.WriteString("[Unit]\nDescription=Claude Code quota daemon\n\n[Service]\nExecStart=")
	for i, argument := range d.Command {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strings.ReplaceAll(quote(argument), "$", "$$"))
	}
	b.WriteByte('\n')
	for _, entry := range d.Environment {
		b.WriteString("Environment=" + quote(entry) + "\n")
	}
	b.WriteString("Restart=on-failure\nRestartSec=30\n\n[Install]\nWantedBy=default.target\n")
	return b.Bytes()
}

// Command is what the installed service runs, as Install was given it.
func Command() ([]string, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotInstalled
	}
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "darwin" {
		return plistCommand(content)
	}
	return systemdCommand(content), nil
}

func plistCommand(content []byte) ([]string, error) {
	var list struct {
		// Only the program arguments are an array.
		Command []string `xml:"dict>array>string"`
	}
	err := xml.Unmarshal(content, &list)
	return list.Command, err
}

func systemdCommand(content []byte) []string {
	_, rest, _ := strings.Cut(string(content), "\nExecStart=")
	line, _, _ := strings.Cut(rest, "\n")
	line = strings.NewReplacer("%%", "%", "$$", "$").Replace(line)
	var command []string
	var argument strings.Builder
	quoted := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == '"':
			if quoted = !quoted; !quoted {
				command = append(command, argument.String())
				argument.Reset()
			}
		case quoted && c == '\\' && i+1 < len(line):
			i++
			argument.WriteByte(line[i])
		case quoted:
			argument.WriteByte(c)
		}
	}
	return command
}
