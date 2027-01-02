package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/filelock"
	"github.com/wangzw/baton/internal/quota"
	"github.com/wangzw/baton/internal/service"
)

const goodToken = "sk-ant-oat01-good-account-token"

type fixture struct {
	t            *testing.T
	home, claude string
}

type outcome struct {
	status         int
	stdout, stderr string
}

// newFixture installs a claude that answers by token: one holding "bad" is
// rejected, any other gets a quota.
func newFixture(t *testing.T) fixture {
	t.Helper()
	dir := t.TempDir()
	reset := time.Now().Add(90 * time.Minute).Unix()
	script := fmt.Sprintf(`#!/bin/sh
place="${CLAUDE_SECURESTORAGE_CONFIG_DIR-$CLAUDE_CONFIG_DIR}"
who="${place:-$HOME/.claude}/.credentials.json"
email() { sed 's/.*"accessToken":"\([^"]*\)".*/\1/' "$who"; }
case "$1 $2" in
"auth login")
	[ -z "$CLAUDE_CODE_OAUTH_TOKEN" ] || exit 9
	echo "open https://example.invalid/sign-in"; echo "$*" >> "%[1]s/logins"
	read answer; [ -n "$answer" ] || exit 1
	printf '{"claudeAiOauth":{"accessToken":"%%s","expiresAt":4102444800000,"refreshTokenExpiresAt":%%s}}' "$answer" "$(printf %%s "$answer" | cksum | sed 's/ .*/000/')" > "$who"; exit;;
"auth status")
	[ -f "$who" ] || { echo '{"loggedIn":false,"authMethod":"none"}'; exit 1; }
	printf '{"loggedIn":true,"authMethod":"claude.ai","email":"%%s","orgId":"o1","orgName":"%%s","subscriptionType":"team","loginExpiresAt":"2099-01-23T06:18:26.763Z"}' "$(email)" "$(email | grep -q @work && echo Work || echo Org)"; exit;;
"auth logout") echo "$(email)" >> "%[1]s/logouts"; rm "$who"; exit;;
esac
if [ -f "%[1]s/keychain-locked" ]; then echo '{"type":"result","is_error":true,"result":"Not logged in"}'; exit 1; fi
if [ -z "$CLAUDE_CODE_OAUTH_TOKEN" ]; then
	[ -f "$who" ] && ! grep -q noquota "$who" || { echo '{"type":"result","is_error":true,"result":"Not logged in"}'; exit 1; }
fi
case "$CLAUDE_CODE_OAUTH_TOKEN" in
*bad*) echo '{"type":"result","is_error":true,"result":"API Error: 401 Invalid bearer token"}'; exit 1;;
esac
echo '{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.41,"resetsAt":%[2]d},"seven_day":{"utilization":0.24,"resetsAt":%[2]d}}}}'
echo '{"type":"result","is_error":false,"result":"ok"}'
`, dir, reset)
	claude := filepath.Join(dir, "claude")
	if err := os.WriteFile(claude, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "a home?#%")
	// Without a Keychain, baton and Claude Code keep sign-ins in files.
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte("#!/bin/sh\nexit 44\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(dir, "user"))
	t.Setenv("BATON_HOME", home)
	t.Setenv("BATON_CLAUDE", claude)
	return fixture{t: t, home: home, claude: claude}
}

func (f fixture) run(stdin string, args ...string) outcome {
	f.t.Helper()
	var stdout, stderr bytes.Buffer
	status := Main(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr)
	return outcome{status, stdout.String(), stderr.String()}
}

func (f fixture) must(stdin string, args ...string) outcome {
	f.t.Helper()
	got := f.run(stdin, args...)
	if got.status != 0 {
		f.t.Fatalf("%v: status %d\n%s%s", args, got.status, got.stdout, got.stderr)
	}
	return got
}

func (f fixture) refused(want, stdin string, args ...string) {
	f.t.Helper()
	got := f.run(stdin, args...)
	if got.status != 1 || !strings.Contains(got.stderr, want) || strings.Count(got.stderr, want) != 1 {
		f.t.Errorf("%v: status %d, stderr %q, want %q once", args, got.status, got.stderr, want)
	}
}

func TestAccountLifecycle(t *testing.T) {
	f := newFixture(t)
	if got := f.must("", "list"); !strings.Contains(got.stdout, "No accounts yet") {
		t.Errorf("empty list: %q", got.stdout)
	}
	got := f.must(goodToken[:10]+"\n"+goodToken[10:]+"\n", "add", "--token-file", "-", "main")
	for _, want := range []string{"main", "41%", "24%", "ok", "just now"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("add output lacks %q:\n%s", want, got.stdout)
		}
	}
	f.refused("account name already exists", "sk-ant-oat01-x", "add", "--token-file", "-", "main")
	f.refused("already used by account \"main\"", goodToken, "add", "--token-file", "-", "spare")
	f.must("sk-ant-oat01-second", "add", "--token-file", "-", "spare")
	f.must("sk-ant-oat01-third", "set-token", "--token-file", "-", "spare")
	f.refused("nothing was saved", "sk-ant-oat01-bad", "set-token", "--token-file", "-", "spare")
	f.must("", "refresh")
	f.must("", "refresh", "spare")
	f.refused("account not found", "", "refresh", "missing")

	var all listing
	if err := json.Unmarshal([]byte(f.must("", "list", "--json").stdout), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Accounts) != 2 || all.DaemonRunning || *all.Accounts[0].FiveHour.UsedPercentage != 41 {
		t.Errorf("listing = %+v", all)
	}
	if got := f.must("", "show", "spare"); !strings.Contains(got.stdout, "estimated: one year") {
		t.Errorf("show: %s", got.stdout)
	}
	f.must("", "remove", "spare")
	f.refused("account not found", "", "show", "spare")
	if got := f.accountDirs(); got != 1 {
		t.Errorf("%d account directories remain, want 1", got)
	}
}

func (f fixture) accountDirs() int {
	f.t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.home, "accounts"))
	if err != nil {
		f.t.Fatal(err)
	}
	count := 0
	for _, entry := range entries {
		if entry.IsDir() {
			count++
		}
	}
	return count
}

func (f fixture) recorded(name string) string {
	content, _ := os.ReadFile(filepath.Join(filepath.Dir(f.claude), name))
	return string(content)
}

func TestLogin(t *testing.T) {
	f := newFixture(t)
	got := f.must("a@x.test\n", "login", "--json", "main")
	var v view
	if err := json.Unmarshal([]byte(got.stdout), &v); err != nil {
		t.Fatalf("%v\n%s", err, got.stdout)
	}
	if v.Auth != "oauth" || *v.Email != "a@x.test" || *v.Organization != "Org" || *v.Plan != "team" ||
		v.LoginExpiresAt.Year() != 2099 || v.TokenExpiresAt != nil || *v.FiveHour.UsedPercentage != 41 {
		t.Errorf("view = %s", got.stdout)
	}
	if !strings.Contains(got.stderr, "https://example.invalid/sign-in") {
		t.Errorf("the sign-in address was not shown: %q", got.stderr)
	}
	f.must("", "refresh", "main")
	if got := f.must("", "show", "main"); !strings.Contains(got.stdout, "a@x.test") {
		t.Errorf("show: %s", got.stdout)
	}

	// Another account's sign-in must neither replace this one nor be added twice.
	f.refused("belongs to a@x.test", "b@x.test\n", "login", "main")
	f.refused("already used by account \"main\"", "a@x.test\n", "login", "other")
	f.refused("the sign-in failed", "\n", "login", "main")
	f.must("", "refresh", "main")

	f.must("a@x.test\n", "login", "main")
	if logins := f.recorded("logins"); !strings.HasSuffix(logins, "--email a@x.test\n") {
		t.Errorf("logins = %q", logins)
	}
	if got := f.accountDirs(); got != 1 {
		t.Errorf("%d account directories, want 1", got)
	}
	f.must("", "refresh", "main")
	f.must("", "remove", "main")
	if got, want := f.recorded("logouts"), "b@x.test\na@x.test\na@x.test\na@x.test\n"; got != want {
		t.Errorf("signed out %q, want %q", got, want)
	}
	if got := f.accountDirs(); got != 0 {
		t.Errorf("%d account directories remain", got)
	}
}

// signIn is how the fake claude stores the sign-in of an email address.
func signIn(email string, login int64) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"%s","expiresAt":4102444800000,"refreshTokenExpiresAt":%d},"mcpOAuth":{"kept":1}}`, email, login)
}

func (f fixture) defaultSignIn() string {
	content, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".claude", ".credentials.json"))
	return string(content)
}

func (f fixture) setDefault(email string, login int64) {
	f.t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(signIn(email, login)), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f fixture) uses(email string) {
	f.t.Helper()
	got := f.defaultSignIn()
	if !strings.Contains(got, `"accessToken":"`+email+`"`) || !strings.Contains(got, `"mcpOAuth":{"kept":1}`) {
		f.t.Errorf("the default sign-in is %s, want %s beside the MCP sign-in", got, email)
	}
}

func TestSwitching(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must(goodToken, "add", "--token-file", "-", "token")
	f.refused("switching is off", "", "switch")
	f.refused("no signed-in account", "", "enable")
	f.uses("own@x.test")
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")

	f.must("", "enable")
	f.must("", "switch", "b")
	f.uses("b@x.test")
	if got := f.must("", "list"); !strings.Contains(got.stdout, "*  b") {
		t.Errorf("list does not mark the account in use:\n%s", got.stdout)
	}
	f.refused("takes no part in switching", "", "switch", "token")
	f.must("", "refresh")
	f.must("", "switch", "a")
	f.uses("a@x.test")
	f.must("", "refresh")

	// The account in use may sign in again, change to a token and be removed.
	f.must("a@x.test\n", "login", "a")
	f.uses("a@x.test")
	f.must("", "refresh", "a")
	f.must("sk-ant-oat01-a", "set-token", "--token-file", "-", "a")
	f.uses("b@x.test")
	f.must("", "remove", "b")
	f.uses("own@x.test")
	if got, want := f.recorded("logouts"), "a@x.test\na@x.test\nb@x.test\n"; got != want {
		t.Errorf("signed out %q, want %q", got, want)
	}
	f.refused("switching is off", "", "switch")
}

func TestDisableRestoresTheOriginalSignIn(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("", "enable")
	f.must("", "enable")
	f.uses("a@x.test")
	f.must("", "disable")
	f.uses("own@x.test")
	f.must("", "refresh", "a")
}

func TestASignInOutsideBatonIsKept(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")
	f.must("", "enable")
	f.must("", "switch", "a")
	f.setDefault("new@x.test", 3_500_000_000_000)
	f.refused("changed outside baton", "", "switch", "b")
	f.uses("new@x.test")
	f.must("", "disable")
	f.uses("new@x.test")
	f.must("", "refresh", "b")
}

func TestASignInWithoutQuotaIsUndone(t *testing.T) {
	f := newFixture(t)
	f.refused("nothing was saved", "noquota@x.test\n", "login", "a")
	if f.recorded("logouts") != "noquota@x.test\n" || f.accountDirs() != 0 {
		t.Errorf("signed out %q, %d directories", f.recorded("logouts"), f.accountDirs())
	}
}

func TestSwitchingBetweenTokenAndLogin(t *testing.T) {
	f := newFixture(t)
	f.must(goodToken, "add", "--token-file", "-", "a")
	f.must("a@x.test\n", "login", "a")
	if got := f.must("", "show", "--json", "a"); !strings.Contains(got.stdout, `"auth": "oauth"`) {
		t.Errorf("after login: %s", got.stdout)
	}
	f.must(goodToken, "set-token", "--token-file", "-", "a")
	got := f.must("", "show", "--json", "a")
	if !strings.Contains(got.stdout, `"auth": "token"`) || !strings.Contains(got.stdout, `"email": null`) {
		t.Errorf("after set-token: %s", got.stdout)
	}
	if f.recorded("logouts") != "a@x.test\n" || f.accountDirs() != 1 {
		t.Errorf("signed out %q, %d directories", f.recorded("logouts"), f.accountDirs())
	}
}

func TestARejectedTokenIsNotSaved(t *testing.T) {
	f := newFixture(t)
	f.refused("nothing was saved", "sk-ant-oat01-bad", "add", "--token-file", "-", "a")
	if got := f.must("", "list"); !strings.Contains(got.stdout, "No accounts yet") {
		t.Errorf("list: %s", got.stdout)
	}
	if got := f.accountDirs(); got != 0 {
		t.Errorf("%d account directories remain", got)
	}
}

func TestRefusedInput(t *testing.T) {
	f := newFixture(t)
	f.refused("this is an API key", "sk-ant-api03-x", "add", "--token-file", "-", "a")
	f.refused("the token is empty", " \n", "add", "--token-file", "-", "a")
	f.refused("standard input is not a terminal", "", "add", "a")
	f.refused("start or end with a space", "", "add", " a")
	f.refused("cannot be displayed", "", "add", "a\x1b[31m")
	f.refused("not found; set its path", "", "refresh", "--claude", "no-such-claude")
	for _, args := range [][]string{{"nonsense"}, {"add"}, {"list", "--nonsense"}} {
		if got := f.run("", args...); got.status == 0 || got.stderr == "" {
			t.Errorf("%v: status %d, stderr %q", args, got.status, got.stderr)
		}
	}
}

func TestSecretsStayPrivate(t *testing.T) {
	f := newFixture(t)
	out := f.must(goodToken, "add", "--token-file", "-", "a")
	out.stdout += f.must("", "list", "--json").stdout + f.must("", "show", "--json", "a").stdout
	if strings.Contains(out.stdout+out.stderr, goodToken) {
		t.Error("the token was printed")
	}
	err := filepath.WalkDir(f.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if top := filepath.Dir(path) == f.home || path == f.home; top && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", path, info.Mode())
		}
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		if bytes.Contains(content, []byte(goodToken)) {
			t.Errorf("%s holds the token in clear text", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestALostKeyIsNotReplaced(t *testing.T) {
	f := newFixture(t)
	f.must(goodToken, "add", "--token-file", "-", "a")
	if err := os.Rename(filepath.Join(f.home, "key"), filepath.Join(f.home, "key.moved")); err != nil {
		t.Fatal(err)
	}
	f.refused("is missing, so the saved tokens", "", "list")
}

func TestConcurrentFirstUse(t *testing.T) {
	f := newFixture(t)
	var group sync.WaitGroup
	for i := range 6 {
		group.Go(func() {
			got := f.run(fmt.Sprintf("sk-ant-oat01-%d", i), "add", "--token-file", "-", fmt.Sprint("a", i))
			if got.status != 0 {
				t.Errorf("add %d: %s", i, got.stderr)
			}
		})
	}
	group.Wait()
	if got := f.must("", "list"); strings.Count(got.stdout, " ok ") != 6 {
		t.Errorf("list:\n%s", got.stdout)
	}
}

func TestDaemon(t *testing.T) {
	f := newFixture(t)
	f.must(goodToken, "add", "--token-file", "-", "a")
	// The log goes to the process's standard error, not to the writer Main gets.
	logFile, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	os.Stderr = logFile
	t.Cleanup(func() { os.Stderr = original; _ = logFile.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		status := Main(ctx, []string{"daemon", "--json"}, strings.NewReader(""), &stdout, &stderr)
		done <- outcome{status, stdout.String(), stderr.String()}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(f.must("", "list", "--json").stdout, `"daemon_running": true`) {
		if time.Now().After(deadline) {
			t.Fatal("the daemon did not start")
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.refused("the daemon is already running", "", "daemon")
	f.must("", "refresh", "a")
	cancel()
	select {
	case got := <-done:
		content, err := os.ReadFile(logFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		output := string(content)
		if got.status != 0 || got.stderr != "" || strings.Contains(output, goodToken) {
			t.Errorf("daemon: status %d, stderr %q, log\n%s", got.status, got.stderr, output)
		}
		for line := range strings.Lines(output) {
			if !json.Valid([]byte(line)) {
				t.Errorf("log line is not JSON: %s", line)
			}
		}
		if !strings.Contains(output, "daemon started") {
			t.Errorf("log lacks the start record: %s", output)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

func TestJSONFromEveryCommand(t *testing.T) {
	f := newFixture(t)
	decode := func(text string) map[string]any {
		t.Helper()
		var value map[string]any
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			t.Fatalf("not one JSON object: %v\n%s", err, text)
		}
		return value
	}
	for _, c := range []struct {
		stdin string
		key   string
		want  any
		args  []string
	}{
		{goodToken, "name", "a", []string{"add", "--json", "--token-file", "-", "a"}},
		{"sk-ant-oat01-next", "name", "a", []string{"set-token", "--json", "--token-file", "-", "a"}},
		{"", "status", "ok", []string{"refresh", "--json", "a"}},
		{"", "daemon_running", false, []string{"refresh", "--json"}},
		{"", "daemon_running", false, []string{"list", "--json"}},
		{"", "name", "a", []string{"show", "--json", "a"}},
		{"", "removed", "a", []string{"remove", "--json", "a"}},
		{"", "version", Version, []string{"version", "--json"}},
	} {
		got := f.must(c.stdin, c.args...)
		if value := decode(got.stdout)[c.key]; value != c.want || got.stderr != "" {
			t.Errorf("%v: %s = %v, stderr %q", c.args, c.key, value, got.stderr)
		}
	}
	if got := f.must("", "list", "--json"); !strings.Contains(got.stdout, `"accounts": []`) {
		t.Errorf("empty list: %s", got.stdout)
	}
	got := f.run("", "show", "--json", "a")
	if got.status != 1 || got.stdout != "" || decode(got.stderr)["error"] != "account not found" {
		t.Errorf("failure: %+v", got)
	}
}

func TestAResetWindowHidesItsOldPercentage(t *testing.T) {
	used, resetsAt := 80.0, int64(1000)
	if w := windowOf(&used, &resetsAt, time.Unix(999, 0)); w.Reset || *w.UsedPercentage != 80 {
		t.Errorf("before the reset: %+v", w)
	}
	w := windowOf(&used, &resetsAt, time.Unix(1000, 0))
	if !w.Reset || w.UsedPercentage != nil || usedText(w) != "reset" {
		t.Errorf("after the reset: %+v", w)
	}
	if windowOf(nil, nil, time.Now()) != nil {
		t.Error("a missing window is not nil")
	}
}

func TestTableAlignsWideCharacters(t *testing.T) {
	var out bytes.Buffer
	if err := writeTable(&out, [][]string{{"\u540d\u79f0", "x"}, {"abcd", "y"}, {"a", "z"}}); err != nil {
		t.Fatal(err)
	}
	if want := "\u540d\u79f0  x\nabcd  y\na     z\n"; out.String() != want {
		t.Errorf("got\n%swant\n%s", out.String(), want)
	}
}

// TestTableAlignsToTheRight checks that the cells of the columns that are named
// stand at the right of their column, and that no line ends with spaces.
func TestTableAlignsToTheRight(t *testing.T) {
	var out bytes.Buffer
	if err := writeTable(&out, [][]string{{"NAME", "5H", "RESETS"}, {"a", "100%", "today"}, {"b", "5%", ""}}, 1); err != nil {
		t.Fatal(err)
	}
	if want := "NAME    5H  RESETS\na     100%  today\nb       5%\n"; out.String() != want {
		t.Errorf("got\n%swant\n%s", out.String(), want)
	}
}

// TestListAlignsTheQuotaToTheRight checks that the used quota of the accounts
// stands at the right of its columns.
func TestListAlignsTheQuotaToTheRight(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	window := func(used float64) *windowView {
		return &windowView{UsedPercentage: &used, ResetsAt: now.Add(time.Hour)}
	}
	var out bytes.Buffer
	p := &program{stdout: &out, stderr: &bytes.Buffer{}, now: func() time.Time { return now }}
	views := []view{
		{Name: "a", Active: true, Status: account.StatusOK, FiveHour: window(5), SevenDay: window(100), FetchedAt: now},
		{Name: "b", Status: account.StatusOK, FiveHour: window(41), SevenDay: &windowView{Reset: true}, FetchedAt: now},
	}
	if err := p.printTable(assembly.Home(t.TempDir()), views); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(out.String(), "\n")
	for _, want := range []struct {
		line        int
		five, seven string
	}{{0, " 5H", "   7D"}, {1, " 5%", " 100%"}, {2, "41%", "reset"}} {
		if line := lines[want.line]; !strings.Contains(line, "  "+want.five+"  ") || !strings.Contains(line, "  "+want.seven+"  ") {
			t.Errorf("line %d does not have %q and %q at the right of their columns:\n%s", want.line, want.five, want.seven, out.String())
		}
	}
}

func TestLoginNamesTheAccount(t *testing.T) {
	f := newFixture(t)
	if got := f.must("a@x.test\n", "login", "--email", "A@X.test", "a"); !strings.Contains(got.stderr, "Signed in as a@x.test (Org)") {
		t.Errorf("the account is not named: %q", got.stderr)
	}
	if got := f.must("a@x.test\n", "login", "--json", "a"); strings.Contains(got.stderr, "Signed in as") {
		t.Errorf("--json prints a note: %q", got.stderr)
	}
	f.refused("you signed in as c@x.test (Org), not as b@x.test", "c@x.test\n", "login", "--email", "b@x.test", "b")
	f.refused("account not found", "", "show", "b")
	if got := f.accountDirs(); got != 1 {
		t.Errorf("%d account directories, want 1", got)
	}
	if !strings.HasSuffix(f.recorded("logouts"), "c@x.test\n") {
		t.Errorf("signed out %q", f.recorded("logouts"))
	}
}

// TestMain lets the test binary stand in for baton when a service starts it.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "daemon" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		status := Main(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
		stop()
		os.Exit(status)
	}
	os.Exit(m.Run())
}

// serviceManager installs a launchctl and a systemctl that run the command in
// the service file.
func (f fixture) serviceManager() {
	f.t.Helper()
	dir := filepath.Dir(f.claude)
	common := fmt.Sprintf(`#!/bin/sh
state='%s'
echo "$*" >> "$state/service-calls"
start() {
	"$@" </dev/null >/dev/null 2>"$state/service-log" &
	echo $! > "$state/pid"
}
stop() {
	[ -f "$state/pid" ] || return 0
	pid=$(cat "$state/pid"); rm "$state/pid"; kill "$pid"
	while kill -0 "$pid" 2>/dev/null; do sleep 0.05; done
}
`, dir)
	scripts := map[string]string{
		"launchctl": common + `case $1 in
print) [ -f "$state/pid" ] && printf 'x = {\n\tstate = running\n}\n';;
bootout) stop;;
enable) rm -f "$state/disabled";;
disable) touch "$state/disabled";;
print-disabled) [ ! -f "$state/no-domain" ] || exit 112; if [ -f "$state/disabled" ]; then printf '\t\t"com.wangzw.baton" => disabled\n'; fi;;
bootstrap)
	[ ! -f "$state/disabled" ] || exit 5
	sed -n '/<array>/,/<.array>/s/.*<string>\(.*\)<.string>.*/\1/p' "$3" | sed 's/&#34;/"/g; s/&lt;/</g; s/&gt;/>/g; s/&#39;/'"'"'/g; s/&amp;/\&/g' > "$state/arguments"
	set --
	while IFS= read -r line; do set -- "$@" "$line"; done < "$state/arguments"
	start "$@";;
esac
`,
		"systemctl": common + `case $2 in
enable) touch "$state/enabled";;
disable) rm -f "$state/enabled"; [ "$3" != --now ] || stop;;
is-enabled) if [ -f "$state/enabled" ]; then echo enabled; else echo disabled; exit 1; fi;;
stop) stop;;
is-active) if [ -f "$state/pid" ]; then echo active; else echo inactive; exit 3; fi;;
start|restart)
	stop
	line=$(sed -n 's/^ExecStart=//p' "$XDG_CONFIG_HOME/systemd/user/baton.service" | sed 's/%%/%/g; s/\$\$/\\$/g')
	eval "set -- $line"
	start "$@";;
esac
`,
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(script), 0o700); err != nil {
			f.t.Fatal(err)
		}
	}
	f.t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "user config"))
	f.t.Cleanup(func() { _ = service.Uninstall(context.Background()) })
}

func TestService(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	t.Setenv("HTTPS_PROXY", `http://user:p"a$s%&<@proxy.test`)
	f.refused("the service is not installed", "", "service", "uninstall")
	running := func(want bool) {
		t.Helper()
		if got := f.must("", "list", "--json"); strings.Contains(got.stdout, `"daemon_running": true`) != want {
			t.Errorf("daemon running is not %v:\n%s", want, got.stdout)
		}
	}
	f.must("", "service", "install")
	running(true)
	// Installing again updates the running service.
	f.must("", "service", "install", "--timeout", "3m")
	running(true)
	path, err := service.Path()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if content, err := os.ReadFile(filepath.Join(f.home, "daemon.log")); err != nil || !strings.Contains(string(content), "daemon started") {
			t.Errorf("log of the service = %q, %v", content, err)
		}
	}
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "3m0s") || !strings.Contains(string(content), "HTTPS_PROXY") {
		t.Errorf("definition = %s, %v", content, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", info.Mode(), err)
	}
	got := f.must("", "service", "uninstall", "--json")
	if !strings.Contains(got.stdout, `"installed": false`) {
		t.Errorf("uninstall: %s", got.stdout)
	}
	running(false)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the definition remains: %v", err)
	}
}

func TestServiceStartAndStop(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	status := func(installed, running bool) {
		t.Helper()
		var got struct{ Installed, Running bool }
		if err := json.Unmarshal([]byte(f.must("", "service", "status", "--json").stdout), &got); err != nil {
			t.Fatal(err)
		}
		if got.Installed != installed || got.Running != running {
			t.Errorf("status = %+v, want installed %v and running %v", got, installed, running)
		}
	}
	status(false, false)
	f.refused("the service is not installed", "", "service", "start")
	f.refused("the service is not installed", "", "service", "stop")
	f.must("", "service", "install", "--timeout", "3m")
	status(true, true)
	for range 2 {
		f.must("", "service", "stop")
		status(true, false)
	}
	if got := f.must("", "list", "--json"); strings.Contains(got.stdout, `"daemon_running": true`) {
		t.Errorf("the daemon still runs:\n%s", got.stdout)
	}
	path, err := service.Path()
	if err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(path); err != nil || !strings.Contains(string(content), "3m0s") {
		t.Errorf("stopping changed the definition: %s, %v", content, err)
	}

	lock, err := filelock.Try(filepath.Join(f.home, "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	f.refused("already running outside the service", "", "service", "start")
	status(true, false)
	lock.Release()

	for range 2 {
		f.must("", "service", "start")
		status(true, true)
	}
	if got := f.must("", "list", "--json"); !strings.Contains(got.stdout, `"daemon_running": true`) {
		t.Errorf("the daemon does not run:\n%s", got.stdout)
	}
	if got := f.must("", "service", "status"); !strings.Contains(got.stdout, "running") || !strings.Contains(got.stdout, path) {
		t.Errorf("status: %s", got.stdout)
	}
}

func TestServiceEnableAndDisable(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	status := func(enabled, running bool) {
		t.Helper()
		var got struct{ Installed, Enabled, Running bool }
		if err := json.Unmarshal([]byte(f.must("", "service", "status", "--json").stdout), &got); err != nil {
			t.Fatal(err)
		}
		if got.Enabled != enabled || got.Running != running {
			t.Errorf("status = %+v, want enabled %v and running %v", got, enabled, running)
		}
	}
	f.refused("the service is not installed", "", "service", "enable")
	f.refused("the service is not installed", "", "service", "disable")
	status(false, false)
	f.must("", "service", "install")
	status(true, true)
	// Neither command starts or stops the daemon.
	for range 2 {
		f.must("", "service", "disable")
		status(false, true)
	}
	if got := f.must("", "service", "stop"); strings.Contains(got.stdout, "login") {
		t.Errorf("stop announces a start at the next login: %s", got.stdout)
	}
	status(false, false)
	f.must("", "service", "start")
	status(false, true)
	f.must("", "service", "stop")
	for range 2 {
		f.must("", "service", "enable")
		status(true, false)
	}
	if got := f.must("", "service", "stop"); !strings.Contains(got.stdout, "until the next login") {
		t.Errorf("stop does not mention the next login: %s", got.stdout)
	}
	f.must("", "service", "disable")
	f.must("", "service", "install")
	status(false, true)
	f.must("", "service", "uninstall")
	status(false, false)
}

func TestDaemonLimitsItsLogs(t *testing.T) {
	f := newFixture(t)
	f.must("", "list")
	logFile := filepath.Join(f.home, "daemon.log")
	size := func(pattern string) (total int64, count int) {
		t.Helper()
		files, err := filepath.Glob(filepath.Join(filepath.Dir(f.home), "*", pattern))
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range files {
			info, err := os.Stat(name)
			if err != nil {
				t.Fatal(err)
			}
			total, count = total+info.Size(), count+1
		}
		return total, count
	}
	errorFile := filepath.Join(f.home, "daemon-errors.log")
	const mb = 1 << 20
	for range 6 {
		// Every start writes at least one record, which finds the file full.
		if err := os.WriteFile(logFile, bytes.Repeat([]byte("x"), 5*mb), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(errorFile, bytes.Repeat([]byte("x"), mb+1), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
		var stdout, stderr bytes.Buffer
		if status := Main(ctx, []string{"daemon", "--log-file", logFile}, strings.NewReader(""), &stdout, &stderr); status != 0 {
			t.Fatalf("daemon: status %d, %s", status, stderr.String())
		}
		cancel()
	}
	if content, err := os.ReadFile(logFile); err != nil || !strings.Contains(string(content), "daemon started") {
		t.Errorf("the log lacks the start: %.200q, %v", content, err)
	}
	if total, count := size("daemon-2*.log"); count != 3 || total > 16*mb {
		t.Errorf("%d archives with %d bytes remain, want 3", count, total)
	}
	if total, _ := size("daemon-errors.log"); total != 0 {
		t.Errorf("the error file holds %d bytes", total)
	}
}

func TestServiceLeavesAnotherDaemonAlone(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	f.must("", "list")
	lock, err := filelock.Try(filepath.Join(f.home, "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	f.refused("already running outside the service", "", "service", "install")
	if service.Installed() {
		t.Error("the service was installed")
	}
}

func TestAccountSettings(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must(goodToken, "add", "--token-file", "-", "token")
	f.must("a@x.test\n", "login", "a")
	if got := f.must("b@work.test\n", "login", "b"); !strings.Contains(got.stderr, "different organizations") {
		t.Errorf("login does not tell that conversations are shared: %s", got.stderr)
	}
	if got := f.must("", "set", "b", "--group", "company"); strings.Contains(got.stderr, "different organizations") {
		t.Errorf("set warns about a group of one: %s", got.stderr)
	}
	if got := f.must("c@work.test\n", "login", "--group", "company", "c"); strings.Contains(got.stderr, "different organizations") {
		t.Errorf("login warns about one organization: %s", got.stderr)
	}
	f.refused("in group \"company\" already", "", "login", "--group", "other", "b")

	f.refused("nothing to change", "", "set", "a")
	f.refused("must be auto, reserve or off", "", "set", "a", "--switching", "maybe")
	for _, value := range []string{"0", "101", "x", "1.5"} {
		f.refused("whole number from 1 to 100", "", "set", "a", "--max-7d", value)
	}
	f.refused("the group must not be empty", "", "set", "a", "--group", " x")
	f.refused("uses a token", "", "set", "token", "--switching", "off")
	f.refused("account not found", "", "set", "missing", "--switching", "off")

	var shown view
	read := func(name string) view {
		t.Helper()
		shown = view{}
		if err := json.Unmarshal([]byte(f.must("", "show", "--json", name).stdout), &shown); err != nil {
			t.Fatal(err)
		}
		return shown
	}
	f.must("", "set", "c", "--switching", "reserve", "--max-5h", "70", "--max-7d", "60%")
	check := func() {
		t.Helper()
		if v := read("c"); *v.Switching != "reserve" || *v.Group != "company" || *v.FiveHourLimit != 70 || *v.SevenDayLimit != 60 {
			t.Errorf("settings of c = %s %s %v %v", *v.Switching, *v.Group, *v.FiveHourLimit, *v.SevenDayLimit)
		}
	}
	check()
	f.must("c@work.test\n", "login", "c")
	check()
	if v := read("token"); v.Switching != nil || v.Group != nil {
		t.Errorf("a token account has settings: %+v", v)
	}
	if got := f.must("", "show", "c"); !strings.Contains(got.stdout, "70% of the 5 hours, 60% of the 7 days\n") {
		t.Errorf("show: %s", got.stdout)
	}
	// Without limits of its own, an account is left at 90% of its 5 hours, and
	// at 95% of its 7 days or more, the more the nearer their reset is. Here
	// they reset in 90 minutes, which is nearly 100%.
	unset := func(name string) {
		t.Helper()
		if v := read(name); *v.FiveHourLimit != 90 || *v.SevenDayLimit != 100 {
			t.Errorf("limits of %s = %v and %v", name, *v.FiveHourLimit, *v.SevenDayLimit)
		}
		if got := f.must("", "show", name); !strings.Contains(got.stdout, "90% of the 5 hours, 100% of the 7 days now, 100% at their reset\n") {
			t.Errorf("show %s: %s", name, got.stdout)
		}
	}
	unset("a")
	f.must("", "set", "c", "--max-5h", "default", "--max-7d", "default")
	unset("c")
	f.must("", "set", "c", "--max-5h", "70", "--max-7d", "60")
	check()

	f.refused("several groups of accounts (company, default)", "", "enable")
	f.uses("own@x.test")
	f.must("", "enable", "--group", "company")
	f.uses("b@work.test")
	var all listing
	if err := json.Unmarshal([]byte(f.must("", "list", "--json").stdout), &all); err != nil {
		t.Fatal(err)
	}
	if !all.Switching || all.Group == nil || *all.Group != "company" {
		t.Errorf("listing = %+v", all)
	}
	f.refused("is in use", "", "set", "b", "--group", "default")
	if got := f.must("", "set", "b", "--switching", "off"); !strings.Contains(got.stderr, "uses b now") {
		t.Errorf("set does not tell that b is in use: %s", got.stderr)
	}
	f.must("", "switch")
	f.uses("c@work.test")
	if got := f.must("", "switch", "a"); !strings.Contains(got.stderr, `within group "default"`) {
		t.Errorf("switch does not tell about the other group: %s", got.stderr)
	}
	f.uses("a@x.test")
	// No account of its group is left, and baton does not take one of another.
	if got := f.must("", "remove", "a"); !strings.Contains(got.stderr, "switching is off") {
		t.Errorf("remove does not tell that switching is off: %s", got.stderr)
	}
	f.uses("own@x.test")
}

// Accounts registered before there were settings behave as before.
func TestSettingsOfAnOlderDatabase(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")
	f.must("", "enable")
	f.must("", "switch", "a")
	stateFile := filepath.Join(f.home, "active.json")
	content, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(content, &state); err != nil {
		t.Fatal(err)
	}
	delete(state, "group")
	delete(state, "next_group")
	if content, err = json.Marshal(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stateFile, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.must("", "list", "--json"); !strings.Contains(got.stdout, `"group": "default"`) {
		t.Errorf("list: %s", got.stdout)
	}
	f.must("", "remove", "a")
	f.uses("b@x.test")
}

func TestEnableTellsAboutTheAccountDialog(t *testing.T) {
	f := newFixture(t)
	t.Setenv(accountDialogVariable, "")
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	settings := filepath.Join(os.Getenv("HOME"), ".claude", "settings.json")
	for content, told := range map[string]bool{
		"":           true,
		`{"env":{}}`: true,
		`{"env":{"CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG":"0"}}`:           true,
		`{"env":{"CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG":"1","OTHER":2}}`: false,
		`{"env":{"CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG":"true"}}`:        false,
		`not JSON`: true,
	} {
		if content != "" {
			if err := os.WriteFile(settings, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got := f.must("", "enable")
		if strings.Contains(got.stderr, accountDialogVariable) != told {
			t.Errorf("settings %q: told is not %v:\n%s", content, told, got.stderr)
		}
		if after, _ := os.ReadFile(settings); content != "" && string(after) != content {
			t.Errorf("settings %q were changed to %q", content, after)
		}
		if err := os.WriteFile(settings, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.must("", "enable", "--json"); got.stderr != "" {
		t.Errorf("enable --json wrote to standard error: %s", got.stderr)
	}
	t.Setenv(accountDialogVariable, "1")
	if got := f.must("", "enable"); strings.Contains(got.stderr, accountDialogVariable) {
		t.Errorf("told although the variable is set:\n%s", got.stderr)
	}
}

// inUse is the record of the account in use.
func (f fixture) inUse() (state struct {
	Active, Group string
	Pinned        bool
}) {
	f.t.Helper()
	content, err := os.ReadFile(filepath.Join(f.home, "active.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(content, &state); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func TestADaemonThatCannotStartLimitsItsErrors(t *testing.T) {
	f := newFixture(t)
	f.must("", "list")
	errorFile := filepath.Join(f.home, "daemon-errors.log")
	if err := os.WriteFile(errorFile, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	f.refused("not found; set its path", "", "daemon", "--claude", "no-such-claude")
	if info, err := os.Stat(errorFile); err != nil || info.Size() != 0 {
		t.Errorf("the error file was not emptied: %v, %v", info.Size(), err)
	}
}

// A daemon from before there were groups writes a record without one.
func TestTheGroupIsThatOfTheAccountInUse(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "--group", "company", "b")
	f.must("", "enable", "--group", "company")
	stateFile := filepath.Join(f.home, "active.json")
	content, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(content), `"group":"company"`, `"unknown":0`, 1)
	if old == string(content) {
		t.Fatalf("the record has no group: %s", content)
	}
	write := func() {
		t.Helper()
		if err := os.WriteFile(stateFile, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write()
	if got := f.must("", "list", "--json"); !strings.Contains(got.stdout, `"group": "company",
  "accounts"`) {
		t.Errorf("list: %s", got.stdout)
	}
	f.must("", "switch")
	f.uses("b@x.test")
	write()
	f.must("", "remove", "b")
	f.uses("own@x.test")
}

func TestServiceStatusWithoutADesktopSession(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only launchd has a domain for the desktop session")
	}
	f := newFixture(t)
	f.serviceManager()
	f.must("", "service", "install")
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.claude), "no-domain"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.must("", "service", "stop")
	if got := f.must("", "service", "status"); !strings.Contains(got.stdout, "The service is stopped") {
		t.Errorf("status: %s", got.stdout)
	}
}

func TestATokenAccountSignsInToAGroup(t *testing.T) {
	f := newFixture(t)
	f.must(goodToken, "add", "--token-file", "-", "work")
	f.must("w@work.test\n", "login", "--group", "company", "work")
	if got := f.must("", "show", "--json", "work"); !strings.Contains(got.stdout, `"group": "company"`) {
		t.Errorf("show: %s", got.stdout)
	}
}

func TestASuccessorIsNotPinned(t *testing.T) {
	for _, args := range [][]string{{"remove", "a"}, {"set-token", "--token-file", "-", "a"}} {
		f := newFixture(t)
		f.setDefault("own@x.test", 3_000_000_000_000)
		f.must("a@x.test\n", "login", "a")
		f.must("b@x.test\n", "login", "b")
		f.must("", "enable")
		f.must("", "switch", "a")
		// Signing in again keeps the choice.
		f.must("a@x.test\n", "login", "a")
		if !f.inUse().Pinned {
			t.Error("signing in again ended the choice of the account")
		}
		f.must(goodToken, args...)
		f.uses("b@x.test")
		if f.inUse().Pinned {
			t.Errorf("%s: the successor counts as chosen by name", args[0])
		}
	}
}

func TestAChosenAccountBecomesAReserve(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")
	f.must("", "enable")
	f.must("", "switch", "a")
	f.must("", "set", "a", "--max-5h", "80")
	if !f.inUse().Pinned {
		t.Error("changing a limit ended the choice of the account")
	}
	if got := f.must("", "set", "a", "--switching", "reserve"); !strings.Contains(got.stderr, "uses a now") {
		t.Errorf("set does not tell that a is in use: %s", got.stderr)
	}
	if f.inUse().Pinned {
		t.Error("an account put in reserve still counts as chosen by name")
	}
}

func TestSetTokenTellsThatSwitchingIsOff(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("", "enable")
	if got := f.must(goodToken, "set-token", "--token-file", "-", "a"); !strings.Contains(got.stderr, "switching is off") {
		t.Errorf("set-token does not tell that switching is off: %s", got.stderr)
	}
	f.uses("own@x.test")
}

func TestAnUnreadableSignInIsQueriedAgain(t *testing.T) {
	f := newFixture(t)
	f.must("a@x.test\n", "login", "a")
	locked := filepath.Join(filepath.Dir(f.claude), "keychain-locked")
	if err := os.WriteFile(locked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.run("", "refresh", "a"); got.status != 1 {
		t.Fatalf("refresh: %+v", got)
	}
	if got := f.must("", "show", "--json", "a"); !strings.Contains(got.stdout, `"status": "error"`) {
		t.Errorf("a stored sign-in counts as ended: %s", got.stdout)
	}
}

func TestAFailedRemovalCanBeRepeated(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("", "enable")
	inUse := f.defaultSignIn()
	f.setDefault("new@x.test", 3_500_000_000_000)
	f.refused("changed outside baton", "", "remove", "a")
	f.must("", "show", "a")
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".claude", ".credentials.json"), []byte(inUse), 0o600); err != nil {
		t.Fatal(err)
	}
	f.must("", "remove", "a")
	f.uses("own@x.test")
}

func TestUpdatingTheServiceKeepsItsOptions(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	other := filepath.Join(filepath.Dir(f.home), `other "home" $1 %n & <x> \ y`)
	t.Setenv("BATON_HOME", "")
	f.must("", "service", "install", "--home", other, "--timeout", "5m")
	path, err := service.Path()
	if err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	before := read()
	// The commands act on the data directory of the service.
	f.must("", "service", "stop")
	f.must("", "service", "start")
	f.must("", "service", "status")
	if got := f.must("", "service", "install"); read() != before || !strings.Contains(got.stderr, "5m0s") {
		t.Errorf("options were lost: %s\nbefore %s\nafter %s", got.stderr, before, read())
	}
	f.must("", "service", "install", "--timeout", "10m")
	if after := read(); after != strings.Replace(before, "5m0s", "10m0s", 1) {
		t.Errorf("before %s\nafter %s", before, after)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".baton")); !os.IsNotExist(err) {
		t.Errorf("the usual data directory was used: %v", err)
	}
	f.must("", "service", "uninstall")
}

// TestAnIntervalIsIgnored checks that a service which an earlier version
// installed with --interval starts, says that the option does nothing, and
// loses it with a note when it is installed again, and that the option and its
// variable are noted too.
func TestAnIntervalIsIgnored(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	logFile := filepath.Join(f.home, "old.log")
	if err := service.Install(context.Background(), service.Definition{
		Command: []string{os.Args[0], "daemon", "--home", f.home, "--claude", f.claude, "--interval", "30m0s", "--timeout", "3m0s", "--log-file", logFile},
		Errors:  filepath.Join(f.home, "daemon-errors.log"),
	}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		content, _ := os.ReadFile(logFile)
		if strings.Contains(string(content), "--interval and BATON_INTERVAL are deprecated") && strings.Contains(string(content), "daemon started") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("log of the daemon: %s", content)
		}
	}
	path, err := service.Path()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		variable string
		args     []string
		noted    bool
	}{
		{"", []string{"service", "install"}, true},
		{"", []string{"service", "install"}, false},
		{"", []string{"service", "install", "--interval", "1m"}, true},
		{"30m", []string{"service", "install"}, true},
	} {
		if step.variable != "" {
			t.Setenv("BATON_INTERVAL", step.variable)
		}
		got := f.must("", step.args...)
		if strings.Contains(got.stderr, "--interval and BATON_INTERVAL are deprecated") != step.noted {
			t.Errorf("%+v: %s", step, got.stderr)
		}
		if content, err := os.ReadFile(path); err != nil || strings.Contains(string(content), "--interval") || !strings.Contains(string(content), "3m0s") {
			t.Errorf("%+v: definition = %s, %v", step, content, err)
		}
	}
	if got := f.run("", "daemon", "--interval", "--json"); got.status == 0 {
		t.Errorf("an option in place of the interval: status %d, %s", got.status, got.stderr)
	}
	f.must("", "service", "uninstall")
}

func TestARefusedInstallationKeepsTheService(t *testing.T) {
	f := newFixture(t)
	f.serviceManager()
	f.must("", "service", "install")
	f.must("", "service", "stop")
	lock, err := filelock.Try(filepath.Join(f.home, "daemon.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	// The service manager keeps trying to run the daemon.
	if err := service.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.refused("already running outside the service", "", "service", "install")
	if _, err := os.Stat(filepath.Join(filepath.Dir(f.claude), "pid")); err != nil {
		t.Errorf("the service was stopped: %v", err)
	}
}

// read stores readings of the account as if queries had found them: its 5 hours
// and 7 days used, the given minutes ago. The 5 hours are in the window that
// the account has now, the 7 days in one that resets three days from now.
func (f fixture) read(name string, readings ...[3]float64) {
	f.t.Helper()
	h, err := assembly.Open(f.home)
	if err != nil {
		f.t.Fatal(err)
	}
	err = h.Run(context.Background(), commandLog, func(ctx context.Context, store *account.Store) error {
		a, err := store.Get(ctx, name)
		if err != nil {
			return err
		}
		now := time.Now()
		for _, r := range readings {
			result := quota.Result{
				FiveHour: &quota.Window{UsedPercentage: r[1], ResetsAt: *a.FiveHourResetsAt},
				SevenDay: &quota.Window{UsedPercentage: r[2], ResetsAt: now.Add(72 * time.Hour).Unix()},
			}
			if err := store.SaveResult(ctx, a, result, false, now.Add(-time.Duration(r[0])*time.Minute)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// TestListForecasts checks that list, and no other command, shows for each
// account and for the accounts of the group together the use of the last 1, 3
// and 5 hours and how long the quotas last at it, and says when the group runs
// out.
func TestListForecasts(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")
	f.must(goodToken, "add", "--token-file", "-", "token")
	// With nothing to forecast there is one table, which needs no title.
	if got := f.must("", "list"); strings.Contains(got.stdout, "USE/H") || !strings.HasPrefix(got.stdout, "   NAME") && !strings.HasPrefix(got.stdout, "  NAME") {
		t.Errorf("list forecasts without a reading:\n%s", got.stdout)
	}
	f.must("", "set", "a", "--max-7d", "95")
	f.must("", "set", "b", "--max-5h", "45", "--max-7d", "95")
	f.must("", "enable")
	// The 5 hours reset in 90 minutes. One account used 5 points of them an hour
	// before and 60 in the last hour, at 0.2 points of its 7 days each, and has
	// 10 and 5 points left below its limits. The other was not used and has 4
	// and 71.
	f.read("a", [3]float64{300, 0, 74}, [3]float64{240, 5, 75}, [3]float64{180, 10, 76}, [3]float64{120, 15, 77}, [3]float64{60, 20, 78}, [3]float64{0, 80, 90})
	f.read("b", [3]float64{300, 41, 24}, [3]float64{240, 41, 24}, [3]float64{180, 41, 24}, [3]float64{120, 41, 24}, [3]float64{60, 41, 24}, [3]float64{0, 41, 24})
	// The use an hour and in how many minutes the quota runs out, -1 for never.
	// After its 5 hours, the busy account waits 80 minutes for their reset and
	// then uses up its 7 days. The group goes on with what the other one gives
	// every 5 hours.
	type want struct{ perHour, five, perWeek, seven float64 }
	busy := []want{{60, 10, 12, 105}, {70.0 / 3, 10 / (70.0 / 3) * 60, 14.0 / 3, 128.57}, {16, 37.5, 3.2, 146.25}}
	idle := []want{{0, -1, 0, -1}, {0, -1, 0, -1}, {0, -1, 0, -1}}
	both := []want{{60, 14, 12, 2241}, {70.0 / 3, 36, 14.0 / 3, 2321.14}, {16, 52.5, 3.2, 2381.25}}

	got := f.must("", "list")
	quota, forecast, _ := strings.Cut(got.stdout, "\n\n")
	lines := strings.Split(strings.TrimSuffix(forecast, "\n"), "\n")
	// Each of the two tables says what it is.
	if !strings.HasPrefix(quota, "Quota used:\n") || lines[0] != "Forecast at the use of the last 1, 3 and 5 hours:" {
		t.Fatalf("the tables of list have no titles:\n%s", got.stdout)
	}
	// An account of which nothing is known has no line.
	if lines = lines[1:]; len(lines) != 5 || strings.Join(strings.Fields(lines[0]+lines[1]), " ") != "USE/H 5H LASTS 7D LASTS NAME 1H 3H 5H 1H 3H 5H 1H 3H 5H" {
		t.Fatalf("the forecast of list is not a heading of two lines, two accounts and their group:\n%s", got.stdout)
	}
	// written reports whether a cell says that many minutes, as exactly as it is
	// written, with the clock going on meanwhile.
	written := func(cell string, minutes float64) bool {
		if cell == "ok" || minutes < 0 {
			return cell == "ok" && minutes < 0
		}
		unit := map[byte]float64{'m': 1, 'h': 60, 'd': 1440}[cell[len(cell)-1]]
		value, err := strconv.ParseFloat(cell[:len(cell)-1], 64)
		digit := unit
		if strings.Contains(cell, ".") {
			digit = unit / 10
		}
		return err == nil && unit > 0 && math.Abs(value*unit-minutes) <= digit+2
	}
	for i, row := range []struct {
		name  string
		wants []want
	}{{"a", busy}, {"b", idle}, {"group default", both}} {
		// The account in use has its mark here as well.
		cells, found := strings.CutPrefix(strings.TrimLeft(lines[i+2], "* "), row.name+" ")
		fields := strings.Fields(cells)
		if !found || len(fields) != 9 {
			t.Errorf("line %d of the forecast is not that of %s with 9 values: %q", i+2, row.name, lines[i+2])
			continue
		}
		for j, w := range row.wants {
			if rate, err := strconv.ParseFloat(fields[j], 64); err != nil || math.Abs(rate-w.perHour) > 0.5 || !written(fields[3+j], w.five) || !written(fields[6+j], w.seven) {
				t.Errorf("%s over %d hours is written %s, %s and %s, want %+v", row.name, []int{1, 3, 5}[j], fields[j], fields[3+j], fields[6+j], w)
			}
		}
	}
	for _, want := range []string{
		// Of the three forecasts that run out, the one that does so first is told.
		`at the use of the last hour, the accounts of group "default" run out of their 5-hour quota in 1`,
		`at the use of the last hour, the accounts of group "default" run out of their 7-day quota in 37h`,
	} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("list does not say %q:\n%s", want, got.stderr)
		}
	}

	var all forecastListing
	if err := json.Unmarshal([]byte(f.must("", "list", "--json").stdout), &all); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	check := func(name string, got []forecastView, wants []want) {
		t.Helper()
		if len(got) != len(wants) {
			t.Fatalf("%s has %d forecasts", name, len(got))
		}
		near := func(a, b float64) bool { return math.Abs(a-b) < 1.5 }
		same := func(o *outlookView, perHour, lasts float64) bool {
			return o != nil && near(o.PerHour, perHour) && (o.RunsOutAt == nil) == (lasts < 0) && (lasts < 0 || near(o.RunsOutAt.Sub(now).Minutes(), lasts))
		}
		for i, w := range wants {
			if g := got[i]; g.Hours != []int{1, 3, 5}[i] || !same(g.FiveHour, w.perHour, w.five) || !same(g.SevenDay, w.perWeek, w.seven) {
				text, _ := json.Marshal(g)
				t.Errorf("%s over %d hours = %s, want %+v at %s", name, g.Hours, text, w, now.UTC().Format(time.RFC3339))
			}
		}
	}
	check("a", all.Accounts[0].Forecast, busy)
	check("b", all.Accounts[1].Forecast, idle)
	check("group", all.Forecast, both)
	if unknown := all.Accounts[2].Forecast; len(unknown) != 3 || unknown[0].FiveHour != nil || unknown[2].SevenDay != nil {
		t.Errorf("forecast of an account without readings = %+v", unknown)
	}

	// Only list forecasts: the other commands that print the accounts, or one of
	// them, do not.
	for _, args := range [][]string{{"show", "a"}, {"set", "a", "--max-7d", "95"}, {"switch", "a"}, {"refresh"}} {
		if got := f.must("", args...); strings.Contains(got.stdout, "USE/H") || strings.Contains(got.stdout, "Quota used") || strings.Contains(got.stderr, "run out") {
			t.Errorf("%v forecasts:\n%s%s", args, got.stdout, got.stderr)
		}
		if got := f.must("", append(args, "--json")...); strings.Contains(got.stdout, "forecast") {
			t.Errorf("%v --json has a forecast: %s", args, got.stdout)
		}
	}

	// Without switching there is no group to forecast.
	f.must("", "disable")
	if got := f.must("", "list"); strings.Contains(got.stdout, "\ngroup ") || strings.Contains(got.stderr, "run out") || !strings.Contains(got.stdout, "USE/H") {
		t.Errorf("list with switching off:\n%s%s", got.stdout, got.stderr)
	}
	if got := f.must("", "list", "--json"); !strings.Contains(got.stdout, `"forecast": null`+"\n}") {
		t.Errorf("list --json with switching off: %s", got.stdout)
	}
}

// TestListForecastsWhileQueriesFail checks that the account in use still counts
// for its group after its queries have failed for a while, and that another one
// does not.
func TestListForecastsWhileQueriesFail(t *testing.T) {
	f := newFixture(t)
	f.setDefault("own@x.test", 3_000_000_000_000)
	f.must("a@x.test\n", "login", "a")
	f.must("b@x.test\n", "login", "b")
	f.must("", "set", "b", "--max-5h", "45")
	f.must("", "enable")
	f.must("", "switch", "a")
	// Both were last read 20 minutes ago. The one in use had 10 points of its 5
	// hours left then and used 68.3 in the 160 minutes before, the other has 4.
	f.read("a", [3]float64{320, 0, 74}, [3]float64{260, 5, 75}, [3]float64{200, 10, 76}, [3]float64{140, 15, 77}, [3]float64{80, 20, 78}, [3]float64{20, 80, 90})
	f.read("b", [3]float64{320, 41, 24}, [3]float64{260, 41, 24}, [3]float64{200, 41, 24}, [3]float64{140, 41, 24}, [3]float64{80, 41, 24}, [3]float64{20, 41, 24})
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.claude), "keychain-locked"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.run("", "refresh"); got.status != 1 {
		t.Fatalf("refresh with a locked Keychain: status %d\n%s%s", got.status, got.stdout, got.stderr)
	}
	var all forecastListing
	if err := json.Unmarshal([]byte(f.must("", "list", "--json").stdout), &all); err != nil {
		t.Fatal(err)
	}
	// At 25.6 points an hour, 1.5 of the 10 points are left after 20 minutes.
	three := all.Forecast[1].FiveHour
	if three == nil || three.RunsOutAt == nil || math.Abs(three.PerHour-25.6) > 0.5 || math.Abs(time.Until(*three.RunsOutAt).Minutes()-3.4) > 1.5 {
		text, _ := json.Marshal(all.Forecast)
		t.Errorf("the group of an account in use whose queries fail = %s", text)
	}
}

// forecastText is the forecast of list as it is printed, without what stands
// above it.
func forecastText(t *testing.T, all []view, group string, together []forecastView, now time.Time) string {
	t.Helper()
	rows := forecastTable(all, group, together, now)
	if rows == nil {
		return ""
	}
	var out bytes.Buffer
	if err := writeTable(&out, rows); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// TestForecastTable checks which lines the forecast of list has: none when
// nothing is known, the accounts of which something is known, and the group
// whenever there is another line or it is known itself.
func TestForecastTable(t *testing.T) {
	known := []forecastView{{Hours: 1, FiveHour: &outlookView{PerHour: 3}, SevenDay: &outlookView{PerHour: 1}}, {Hours: 3}, {Hours: 5}}
	unknown := []forecastView{{Hours: 1}, {Hours: 3}, {Hours: 5}}
	for name, test := range map[string]struct {
		a, b, together []forecastView
		want           string
	}{
		"nothing known":                    {unknown, unknown, unknown, ""},
		"no group":                         {known, unknown, nil, "USE/H 5H LASTS 7D LASTS|NAME 1H 3H 5H 1H 3H 5H 1H 3H 5H|a 3.0 - - ok - - ok - -"},
		"an account and its unknown group": {unknown, known, unknown, "USE/H 5H LASTS 7D LASTS|NAME 1H 3H 5H 1H 3H 5H 1H 3H 5H|b 3.0 - - ok - - ok - -|group g - - - - - - - - -"},
		"only the group":                   {unknown, unknown, known, "USE/H 5H LASTS 7D LASTS|NAME 1H 3H 5H 1H 3H 5H 1H 3H 5H|group g 3.0 - - ok - - ok - -"},
	} {
		text := forecastText(t, []view{{Name: "a", Forecast: test.a}, {Name: "b", Forecast: test.b}}, "g", test.together, time.Now())
		var lines []string
		for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
			lines = append(lines, strings.Join(strings.Fields(line), " "))
		}
		if got := strings.Join(lines, "|"); got != test.want {
			t.Errorf("%s: the forecast is %q, want %q", name, got, test.want)
		}
	}
}

// TestForecastLayout checks how the forecast of list is laid out: each title
// stands over the middle of its three columns, the values stand at the right of
// theirs, and the lines begin where those of the accounts above them do.
func TestForecastLayout(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	// A forecast for each of the hours, from the use an hour and in how many
	// minutes the 5 hours and the 7 days run out: never with 0, and not known
	// below it.
	forecast := func(perHour [3]float64, five, seven [3]int) []forecastView {
		outlook := func(perHour float64, minutes int) *outlookView {
			o := &outlookView{PerHour: perHour}
			switch {
			case minutes < 0:
				return nil
			case minutes > 0:
				at := now.Add(time.Duration(minutes) * time.Minute)
				o.RunsOutAt = &at
			}
			return o
		}
		var all []forecastView
		for i, hours := range []int{1, 3, 5} {
			all = append(all, forecastView{Hours: hours, FiveHour: outlook(perHour[i], five[i]), SevenDay: outlook(perHour[i]/5, seven[i])})
		}
		return all
	}
	none := [3]int{-1, -1, -1}
	busy := forecast([3]float64{9.5, 12.2, 7.3}, [3]int{}, [3]int{1020, 780, 1320})
	idle := forecast([3]float64{0, 8.2, 16.2}, [3]int{0, 0, 45}, [3]int{0, 1380, 660})
	both := forecast([3]float64{9.5, 0, 23.5}, [3]int{0, -1, 150}, [3]int{2160, -1, 960})
	for name, test := range map[string]struct {
		all      []view
		together []forecastView
		want     string
	}{
		"accounts and their group": {
			[]view{{Name: "main", Active: true, Forecast: busy}, {Name: "second", Forecast: idle}}, both,
			"                         USE/H           5H LASTS        7D LASTS\n" +
				"   NAME              1H    3H    5H    1H  3H    5H     1H   3H   5H\n" +
				"*  main             9.5  12.2   7.3    ok  ok    ok    17h  13h  22h\n" +
				"   second           0.0   8.2  16.2    ok  ok   45m     ok  23h  11h\n" +
				"   group default    9.5     -  23.5    ok   -  2.5h    36h    -  16h\n",
		},
		"the account in use has no line": {
			[]view{{Name: "a", Active: true, Forecast: forecast([3]float64{}, none, none)}, {Name: "b", Forecast: forecast([3]float64{2, 0, 0}, [3]int{0, -1, -1}, none)}}, nil,
			"              USE/H        5H LASTS      7D LASTS\n" +
				"   NAME     1H  3H  5H    1H  3H  5H    1H  3H  5H\n" +
				"   b       2.0   -   -    ok   -   -     -   -   -\n",
		},
		"no account in use": {
			[]view{{Name: "a", Forecast: forecast([3]float64{2, 0, 0}, [3]int{0, -1, -1}, none)}}, nil,
			"             USE/H        5H LASTS      7D LASTS\n" +
				"  NAME     1H  3H  5H    1H  3H  5H    1H  3H  5H\n" +
				"  a       2.0   -   -    ok   -   -     -   -   -\n",
		},
	} {
		if got := forecastText(t, test.all, "default", test.together, now); got != test.want {
			t.Errorf("%s: the forecast is\n%swant\n%s", name, got, test.want)
		}
	}
}

// TestWarning checks what list says about a group that runs out: nothing while
// its quota lasts, the forecast that runs out first, and that none is left.
func TestWarning(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	in := func(minutes int) *outlookView {
		at := now.Add(time.Duration(minutes) * time.Minute)
		return &outlookView{RunsOutAt: &at}
	}
	five := func(f forecastView) *outlookView { return f.FiveHour }
	for want, outlooks := range map[string][3]*outlookView{
		"": {nil, {}, {}},
		`at the use of the last 3 hours, the accounts of group "g" run out of their 5-hour quota in 20m`: {in(90), in(20), in(45)},
		`at the use of the last hour, the accounts of group "g" run out of their 5-hour quota in 1.5h`:   {in(90), {}, nil},
		`the accounts of group "g" have no 5-hour quota left`:                                            {in(0), in(0), in(0)},
	} {
		together := []forecastView{{Hours: 1, FiveHour: outlooks[0]}, {Hours: 3, FiveHour: outlooks[1]}, {Hours: 5, FiveHour: outlooks[2]}}
		if got := warning("g", "5-hour", together, five, now); got != want {
			t.Errorf("warning = %q, want %q", got, want)
		}
	}
}

// TestForecastTexts checks how the use an hour and the time a quota lasts are
// written, also when they are not known or the quota lasts until its reset.
func TestForecastTexts(t *testing.T) {
	for want, d := range map[string]time.Duration{
		"0m": -time.Minute, "59m": 59*time.Minute + 59*time.Second, "1.0h": time.Hour, "9.9h": 9*time.Hour + 54*time.Minute,
		"10h": 9*time.Hour + 58*time.Minute, "99h": 99 * time.Hour, "4.5d": 108 * time.Hour,
	} {
		if got := spanText(d); got != want {
			t.Errorf("spanText(%v) = %q, want %q", d, got, want)
		}
	}
	now := time.Unix(1_000_000, 0)
	at := now.Add(90 * time.Minute)
	for _, test := range []struct {
		outlook     *outlookView
		rate, lasts string
	}{
		{nil, "-", "-"},
		{&outlookView{}, "0.0", "ok"},
		{&outlookView{PerHour: 12}, "12.0", "ok"},
		{&outlookView{PerHour: 12.34, RunsOutAt: &at}, "12.3", "1.5h"},
	} {
		if rate, lasts := rateText(test.outlook), lastsText(test.outlook, now); rate != test.rate || lasts != test.lasts {
			t.Errorf("%+v is written %q and %q, want %q and %q", test.outlook, rate, lasts, test.rate, test.lasts)
		}
	}
}
