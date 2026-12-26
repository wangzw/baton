// Package quota reads an account's quota by running Claude Code once and
// reading the rate limit event it prints.
package quota

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/vislake/speed/pkg/log"
)

// Window is one quota window. ResetsAt is in Unix seconds.
type Window struct {
	UsedPercentage float64
	ResetsAt       int64
}

// Result is what one query learned. A window Claude Code did not report is nil.
type Result struct {
	FiveHour *Window
	SevenDay *Window
}

// ErrLoginRequired reports a token or sign-in Anthropic no longer accepts.
var ErrLoginRequired = errors.New("the token or sign-in is invalid or has expired")

// ErrNoSignIn is an ErrLoginRequired for which Claude Code found no sign-in. It
// says the same when it could not read the one there is.
var ErrNoSignIn error = noSignIn{}

type noSignIn struct{}

func (noSignIn) Error() string { return ErrLoginRequired.Error() }
func (noSignIn) Unwrap() error { return ErrLoginRequired }

const notLoggedIn = "not logged in"

const (
	maxOutput    = 16 << 20
	maxStderr    = 64 << 10
	maxErrorText = 300
	killWait     = 5 * time.Second
)

// Runner runs Claude Code.
type Runner struct {
	// Claude is the program to run, a name on PATH or a path.
	Claude string
	// Timeout bounds one run.
	Timeout time.Duration
}

var arguments = []string{
	"-p", "Reply with only: ok",
	"--model", "haiku",
	"--system-prompt", "Reply briefly.",
	"--output-format", "stream-json", "--verbose",
	"--safe-mode", "--strict-mcp-config", "--no-session-persistence",
	"--tools", "",
}

// NetworkVariables are the variables that say how to reach Anthropic.
var NetworkVariables = []string{
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
	"http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE", "SSL_CERT_DIR",
}

// passedEnvironment lists the caller's variables a run keeps. Everything else is
// dropped, so no other credential or provider setting can replace the token.
var passedEnvironment = append([]string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ",
}, NetworkVariables...)

func environment(configDir, token string) []string {
	env := make([]string, 0, len(passedEnvironment)+3)
	for _, name := range passedEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, "CLAUDE_CONFIG_DIR="+configDir, "DISABLE_AUTOUPDATER=1")
	if token != "" {
		env = append(env, "CLAUDE_CODE_OAUTH_TOKEN="+token)
	}
	return env
}

// Longest is how long one Query takes at most.
func (r Runner) Longest() time.Duration { return r.Timeout + killWait }

// Query runs Claude Code once, keeping its files under dir. An empty token
// uses the sign-in kept there, or the default one of this user when shared.
func (r Runner) Query(ctx context.Context, dir, token string, shared bool) (Result, error) {
	configDir, workDir := filepath.Join(dir, "config"), filepath.Join(dir, "work")
	for _, path := range []string{configDir, workDir} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return Result{}, err
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, r.Claude, arguments...)
	cmd.Dir = workDir
	cmd.Env = environment(configDir, token)
	if shared {
		// Empty means the default sign-in. The configuration stays the account's,
		// because the user's own settings could name another credential.
		cmd.Env = append(cmd.Env, "CLAUDE_SECURESTORAGE_CONFIG_DIR=")
	}
	stdout, stderr := &limitedBuffer{limit: maxOutput}, &limitedBuffer{limit: maxStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// The run gets a process group of its own, so that a timeout also ends the
	// processes Claude Code started. It is asked to end first, because it may be
	// saving a renewed sign-in.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = killWait
	runErr := cmd.Run()
	if runCtx.Err() != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	out := parse(&stdout.kept)
	if out.result.FiveHour != nil || out.result.SevenDay != nil {
		return out.result, nil
	}
	detail := func(text string) string { return clean(text, token) }
	switch {
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		return Result{}, fmt.Errorf("claude did not finish within %s", r.Timeout)
	case errors.Is(runErr, exec.ErrNotFound) || errors.Is(runErr, os.ErrNotExist):
		return Result{}, fmt.Errorf("claude program %q not found; set its path with --claude or BATON_CLAUDE", r.Claude)
	case out.failed && strings.Contains(strings.ToLower(out.message), notLoggedIn):
		return Result{}, fmt.Errorf("%w: %s", ErrNoSignIn, detail(out.message))
	case out.loginRequired():
		return Result{}, fmt.Errorf("%w: %s", ErrLoginRequired, detail(out.message))
	case out.failed:
		return Result{}, fmt.Errorf("claude reported an error: %s", detail(out.message))
	case runErr != nil:
		return Result{}, fmt.Errorf("claude failed: %s", detail(runErr.Error()+" "+stderr.String()))
	default:
		return Result{}, errors.New("claude printed no quota")
	}
}

type output struct {
	result    Result
	failed    bool
	apiStatus int
	message   string
}

func (o output) loginRequired() bool {
	if !o.failed {
		return false
	}
	if o.apiStatus == 401 {
		return true
	}
	text := strings.ToLower(o.message)
	for _, sign := range []string{"api error: 401", "invalid bearer token", "token has expired", "token has been revoked", "reached its time limit", "claude auth login"} {
		if strings.Contains(text, sign) {
			return true
		}
	}
	return false
}

type event struct {
	Type string `json:"type"`

	RateLimit struct {
		Windows map[string]struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    int64    `json:"resetsAt"`
		} `json:"unifiedWindows"`
	} `json:"rate_limit_info"`

	IsError   bool            `json:"is_error"`
	Result    string          `json:"result"`
	APIStatus json.RawMessage `json:"api_error_status"`
}

func parse(r io.Reader) output {
	var out output
	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadBytes('\n')
		var e event
		if json.Unmarshal(line, &e) == nil {
			out.take(e)
		}
		if err != nil {
			return out
		}
	}
}

func (o *output) take(e event) {
	switch e.Type {
	case "rate_limit_event":
		for name, target := range map[string]**Window{
			"five_hour": &o.result.FiveHour, "seven_day": &o.result.SevenDay,
		} {
			window, ok := e.RateLimit.Windows[name]
			if !ok || window.Utilization == nil || window.ResetsAt <= 0 {
				continue
			}
			// Rounding removes the noise the conversion adds, such as 7.000000000000001.
			used := math.Round(*window.Utilization*10000) / 100
			*target = &Window{UsedPercentage: used, ResetsAt: window.ResetsAt}
		}
	case "result":
		o.failed, o.message = e.IsError, e.Result
		_ = json.Unmarshal(e.APIStatus, &o.apiStatus)
	}
}

// clean makes text safe to store and print: one line, bounded, no token.
func clean(text, token string) string {
	if token != "" {
		text = strings.ReplaceAll(text, token, log.MaskedText)
	}
	text = log.RedactString(text)
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if runes := []rune(text); len(runes) > maxErrorText {
		text = string(runes[:maxErrorText]) + "..."
	}
	return text
}

// limitedBuffer keeps the first limit bytes and discards the rest, so that the
// writer never blocks.
//
// The buffer is not embedded, because io.Copy would use its ReadFrom and pass by
// the limit.
type limitedBuffer struct {
	kept  bytes.Buffer
	limit int
}

func (b *limitedBuffer) Len() int       { return b.kept.Len() }
func (b *limitedBuffer) String() string { return b.kept.String() }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		b.kept.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
