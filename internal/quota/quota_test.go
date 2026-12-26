package quota

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const token = "sk-ant-oat01-test-token"

const windows = `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.07,"resetsAt":1798112400},"seven_day":{"utilization":0.43,"resetsAt":1798160400}}}}`

func fake(t *testing.T, script string) Runner {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	return Runner{Claude: path, Timeout: 20 * time.Second}
}

func say(lines ...string) string { return "cat <<'END'\n" + strings.Join(lines, "\n") + "\nEND\n" }

func TestQueryReadsBothWindows(t *testing.T) {
	r := fake(t, say("not json", windows, `{"type":"result","is_error":false,"result":"ok","api_error_status":null,"credential_expires_at":"2027-12-24T00:00:00Z"}`))
	got, err := r.Query(context.Background(), t.TempDir(), token, false)
	if err != nil {
		t.Fatal(err)
	}
	if *got.FiveHour != (Window{7, 1798112400}) || *got.SevenDay != (Window{43, 1798160400}) {
		t.Errorf("windows = %+v %+v", got.FiveHour, got.SevenDay)
	}
}

func TestQueryAcceptsAMissingWindow(t *testing.T) {
	r := fake(t, say(`{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"seven_day":{"utilization":1,"resetsAt":5}}}}`))
	got, err := r.Query(context.Background(), t.TempDir(), token, false)
	if err != nil || got.FiveHour != nil || got.SevenDay == nil || got.SevenDay.UsedPercentage != 100 {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestQueryKeepsTheQuotaOfAnExhaustedAccount(t *testing.T) {
	r := fake(t, say(windows, `{"type":"result","is_error":true,"api_error_status":429,"result":"limit reached"}`)+"exit 1\n")
	if got, err := r.Query(context.Background(), t.TempDir(), token, false); err != nil || got.FiveHour == nil {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestQueryFailures(t *testing.T) {
	cases := map[string]struct {
		script string
		login  bool
		text   string
	}{
		"rejected token": {say(`{"type":"result","is_error":true,"result":"Failed to authenticate. API Error: 401 Invalid bearer token"}`) + "exit 1\n", true, "401"},
		"expired login":  {say(`{"type":"result","is_error":true,"result":"Failed to authenticate: this login reached its time limit and cannot be renewed. Run claude auth login to sign in again"}`) + "exit 1\n", true, "time limit"},
		"401 status":     {say(`{"type":"result","is_error":true,"api_error_status":401,"result":"x"}`) + "exit 1\n", true, "x"},
		"other error":    {say(`{"type":"result","is_error":true,"api_error_status":500,"result":"overloaded"}`) + "exit 1\n", false, "overloaded"},
		"no quota":       {say(`{"type":"result","is_error":false,"result":"ok"}`), false, "printed no quota"},
		"crash":          {"echo broken >&2; exit 3\n", false, "broken"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := fake(t, c.script).Query(context.Background(), t.TempDir(), token, false)
			if err == nil || errors.Is(err, ErrLoginRequired) != c.login || !strings.Contains(err.Error(), c.text) {
				t.Errorf("error = %v, login required %v", err, errors.Is(err, ErrLoginRequired))
			}
		})
	}
}

func TestQueryErrorsNeverCarryTheToken(t *testing.T) {
	for _, script := range []string{
		`echo "bad $CLAUDE_CODE_OAUTH_TOKEN" >&2; exit 1`,
		`printf '{"type":"result","is_error":true,"result":"bad %s"}\n' "$CLAUDE_CODE_OAUTH_TOKEN"; exit 1`,
	} {
		_, err := fake(t, script).Query(context.Background(), t.TempDir(), token, false)
		if err == nil || !strings.Contains(err.Error(), "bad") || strings.Contains(err.Error(), token) {
			t.Errorf("error = %v", err)
		}
	}
}

func TestQueryIsolatesTheEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "other")
	t.Setenv("ANTHROPIC_BASE_URL", "other")
	dir := t.TempDir()
	r := fake(t, `[ -z "$ANTHROPIC_API_KEY$ANTHROPIC_BASE_URL" ] || exit 1
[ "$CLAUDE_CONFIG_DIR" = "`+dir+`/config" ] || exit 1
case "$*" in *sk-ant*) exit 1;; esac
`+say(windows))
	if _, err := r.Query(context.Background(), dir, token, false); err != nil {
		t.Error(err)
	}
}

// TestLongest checks that a query is given its timeout and the time to end the
// processes it started.
func TestLongest(t *testing.T) {
	if got := (Runner{Timeout: time.Minute}).Longest(); got != time.Minute+killWait {
		t.Errorf("Longest = %s", got)
	}
}

func TestQueryTimeoutEndsStartedProcesses(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "survived")
	r := fake(t, `(sleep 2; touch "`+marker+`") & wait`)
	r.Timeout = 300 * time.Millisecond
	start := time.Now()
	_, err := r.Query(context.Background(), t.TempDir(), token, false)
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1800*time.Millisecond {
		t.Errorf("returned after %s", elapsed)
	}
	time.Sleep(2500*time.Millisecond - time.Since(start))
	if _, err := os.Stat(marker); err == nil {
		t.Error("a process started by claude outlived the timeout")
	}
}

// The user's own settings could name another account, so a query of the default
// sign-in must not read them.
func TestASharedQueryKeepsItsOwnSettings(t *testing.T) {
	dir := t.TempDir()
	r := fake(t, `[ "$CLAUDE_CONFIG_DIR" = "`+dir+`/config" ] || exit 1
[ "${CLAUDE_SECURESTORAGE_CONFIG_DIR-unset}" = "" ] || exit 1
`+say(windows))
	if _, err := r.Query(context.Background(), dir, "", true); err != nil {
		t.Error(err)
	}
}

func TestOutputIsLimitedFromAProcess(t *testing.T) {
	buffer := &limitedBuffer{limit: 1000}
	cmd := exec.Command("head", "-c", "5000000", "/dev/zero")
	cmd.Stdout = buffer
	if err := cmd.Run(); err != nil || buffer.Len() != 1000 {
		t.Errorf("kept %d bytes, %v", buffer.Len(), err)
	}
}
