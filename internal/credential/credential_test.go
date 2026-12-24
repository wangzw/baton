package credential

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// isolate gives the test a home directory and a Keychain of its own. It returns
// the directory that holds the Keychain's items.
func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	items, bin := filepath.Join(dir, "items"), filepath.Join(dir, "bin")
	for _, path := range []string{items, bin, filepath.Join(dir, "home")} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
items='%s'
if [ "$1" = -i ]; then
	read -r line
	name=$(echo "$line" | sed -n 's/.* -s "\([^"]*\)".*/\1/p')
	echo "$line" | sed -n 's/.* -X "\([0-9a-f]*\)".*/\1/p' | xxd -r -p > "$items/$name.new"
	mv "$items/$name.new" "$items/$name"; exit
fi
verb=$1
if [ "$verb" = add-generic-password ]; then
	printf %%s "$8" | xxd -r -p > "$items/$6"; exit
fi
while [ $# -gt 0 ]; do [ "$1" != -s ] || name=$2; shift; done
[ -f "$items/$name" ] || exit 44
case $verb in
find-generic-password) cat "$items/$name"; echo;;
delete-generic-password) rm "$items/$name";;
esac
`, items)
	if err := os.WriteFile(filepath.Join(bin, "security"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USER", "someone")
	return items
}

func dummy(name string) SignIn {
	return SignIn(fmt.Sprintf(`{"accessToken":"dummy-%s","refreshToken":"dummy","expiresAt":4102444800000,"refreshTokenExpiresAt":4102444800000,"scopes":["user:inference","user:profile"],"subscriptionType":"team"}`, name))
}

func TestStore(t *testing.T) {
	items := isolate(t)
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "config")
	read := func(dir, want string) {
		t.Helper()
		got, err := Store{}.Read(ctx, dir)
		if err != nil || !strings.Contains(string(got), want) || (want == "") != (got == nil) {
			t.Errorf("Read(%q) = %s, %v, want %q", dir, got, err, want)
		}
	}
	write := func(dir string, signIn SignIn) {
		t.Helper()
		if err := (Store{}).Write(ctx, dir, signIn); err != nil {
			t.Fatal(err)
		}
	}
	read("", "")
	write("", dummy("a"))
	write(dir, dummy("b"))
	read("", "dummy-a")
	read(dir, "dummy-b")
	path, _ := file("")
	if runtime.GOOS == "darwin" {
		path = filepath.Join(items, "Claude Code-credentials")
	}
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":`+string(dummy("a"))+`,"mcpOAuth":{"server":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write("", dummy("c"))
	read("", "dummy-c")
	write("", nil)
	read("", "")
	if content, err := os.ReadFile(path); err != nil || string(content) != `{"mcpOAuth":{"server":1}}` {
		t.Errorf("the MCP sign-in was not kept: %s, %v", content, err)
	}
	write(dir, nil)
	read(dir, "")

	// Sign-ins to several MCP servers make the credentials large.
	if err := os.WriteFile(path, []byte(`{"mcpOAuth":"`+strings.Repeat("x", 6000)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write("", dummy("d"))
	read("", "dummy-d")

	for _, content := range []string{`secret`, `{"claudeAiOauth":{"accessToken":"secret"}}`} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := (Store{}).Read(ctx, ""); err == nil || strings.Contains(err.Error(), "secret") {
			t.Errorf("Read of %s: %v", content, err)
		}
	}
}

func TestASignInInAFileStaysThere(t *testing.T) {
	items := isolate(t)
	if err := writeFile("", []byte(`{"claudeAiOauth":`+string(dummy("a"))+`}`)); err != nil {
		t.Fatal(err)
	}
	if err := (Store{}).Write(context.Background(), "", dummy("b")); err != nil {
		t.Fatal(err)
	}
	path, _ := file("")
	content, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(content), "dummy-b") {
		t.Errorf("file = %s, %v", content, err)
	}
	if entries, _ := os.ReadDir(items); len(entries) != 0 {
		t.Errorf("Keychain items = %v", entries)
	}
}

// A running Claude Code must follow a changed default sign-in. This runs the
// installed one against a local API with made-up sign-ins. On macOS it notices
// the change only after half a minute.
func TestARunningSessionFollows(t *testing.T) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	isolate(t)
	used := make(chan string, 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
			_, _ = io.WriteString(w, "{}")
			return
		}
		used <- r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
			`{"type":"message_stop"}`,
		} {
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", strings.Split(event, `"`)[3], event)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := (Store{}).Write(ctx, "", dummy("a")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, claude, "-p", "--model", "haiku", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--tools", "", "--strict-mcp-config")
	cmd.Dir = t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "USER=someone", "DISABLE_AUTOUPDATER=1",
		"ANTHROPIC_BASE_URL=" + server.URL, "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	lines := bufio.NewScanner(stdout)
	lines.Buffer(nil, 1<<20)
	turn := func() (last string) {
		_, _ = io.WriteString(stdin, `{"type":"user","message":{"role":"user","content":"hi"}}`+"\n")
		for lines.Scan() {
			var event struct{ Type string }
			if json.Unmarshal(lines.Bytes(), &event) == nil && event.Type == "result" {
				break
			}
		}
		for len(used) > 0 {
			last = <-used
		}
		return last
	}
	if got := turn(); got != "Bearer dummy-a" {
		t.Fatalf("the first request used %q", got)
	}
	if err := (Store{}).Write(ctx, "", dummy("b")); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for time.Since(start) < 45*time.Second {
		if turn() == "Bearer dummy-b" {
			t.Logf("changed after %s", time.Since(start).Round(time.Second))
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Error("the session kept the old sign-in")
}

func TestLock(t *testing.T) {
	isolate(t)
	home, _ := os.UserHomeDir()
	locks := []string{filepath.Join(home, ".claude", ".oauth_refresh.lock"), filepath.Join(home, ".claude.lock"), filepath.Join(home, ".claude", ".storage-write.lock")}
	held := func() (count int) {
		for _, path := range locks {
			if _, err := os.Stat(path); err == nil {
				count++
			}
		}
		return count
	}
	release, err := Store{}.Lock(context.Background())
	if err != nil || held() != 3 {
		t.Fatalf("Lock: %v, %d locks", err, held())
	}
	release()
	for _, path := range locks {
		if held() != 0 {
			t.Fatalf("%d locks remain", held())
		}
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		short, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		if _, err := (Store{}).Lock(short); err == nil || held() != 1 {
			t.Errorf("Lock while Claude Code holds %s: %v, %d locks", path, err, held())
		}
		cancel()
		old := time.Now().Add(-2 * lockStale)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		if release, err = (Store{}).Lock(context.Background()); err != nil {
			t.Fatalf("Lock with a lock left behind: %v", err)
		}
		release()
	}
}
