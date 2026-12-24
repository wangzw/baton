// Package credential reads and writes sign-ins where Claude Code keeps them: a
// macOS Keychain item or the file .credentials.json. The layout is not
// documented; the tests check it against the installed Claude Code.
package credential

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	section = "claudeAiOauth"
	// notFound is the exit status of security for a missing item.
	notFound = 44
	// maxCommand is how long a command read by "security -i" may be.
	maxCommand      = 4000
	securityTimeout = 20 * time.Second
)

// SignIn is one account's sign-in, as Claude Code stores it.
type SignIn json.RawMessage

func (s SignIn) times() (access, login int64) {
	var fields struct {
		Access int64 `json:"expiresAt"`
		Login  int64 `json:"refreshTokenExpiresAt"`
	}
	_ = json.Unmarshal(s, &fields)
	return fields.Access, fields.Login
}

// AccessExpiresAt is when Claude Code must have renewed the access token.
func (s SignIn) AccessExpiresAt() time.Time {
	access, _ := s.times()
	return time.UnixMilli(access)
}

// LoginExpiresAt, in Unix milliseconds, stays the same when Claude Code renews
// the tokens, so it tells one sign-in from another. It is 0 without a sign-in.
func (s SignIn) LoginExpiresAt() int64 {
	_, login := s.times()
	return login
}

// Dead reports whether Claude Code emptied the tokens, which it does when it
// could not renew them.
func (s SignIn) Dead() bool {
	var fields struct {
		Refresh *string `json:"refreshToken"`
	}
	_ = json.Unmarshal(s, &fields)
	return fields.Refresh != nil && *fields.Refresh == ""
}

// Store is the storage of this user's Claude Code. A directory names the
// sign-in that Claude Code uses with that CLAUDE_CONFIG_DIR; an empty one names
// the default sign-in.
type Store struct{}

// Read returns the sign-in of dir, or nil when there is none.
func (Store) Read(ctx context.Context, dir string) (SignIn, error) {
	document, _, err := load(ctx, dir)
	if err != nil {
		return nil, err
	}
	content, ok := document[section]
	if !ok || string(content) == "null" {
		return nil, nil
	}
	signIn := SignIn(content)
	if signIn.LoginExpiresAt() == 0 {
		return nil, errors.New("the stored sign-in has an unknown format; this version of Claude Code may not be supported")
	}
	return signIn, nil
}

// Write replaces the sign-in of dir and keeps what else is stored with it, such
// as the sign-ins to MCP servers. A nil signIn removes it.
func (s Store) Write(ctx context.Context, dir string, signIn SignIn) error {
	document, inKeychain, err := load(ctx, dir)
	if err != nil {
		return err
	}
	inFile := !inKeychain && document != nil
	if signIn == nil {
		delete(document, section)
	} else {
		if document == nil {
			document = map[string]json.RawMessage{}
		}
		document[section] = json.RawMessage(signIn)
	}
	if len(document) == 0 {
		return remove(ctx, dir)
	}
	content, err := json.Marshal(document)
	if err != nil {
		return err
	}
	// Claude Code reads the file only while there is no Keychain item, so the
	// sign-in stays where it was found.
	if runtime.GOOS != "darwin" || inFile {
		return writeFile(dir, content)
	}
	if err := writeKeychain(ctx, dir, content); err != nil {
		if inKeychain {
			return err
		}
		return writeFile(dir, content)
	}
	return nil
}

func load(ctx context.Context, dir string) (document map[string]json.RawMessage, inKeychain bool, err error) {
	var content []byte
	if runtime.GOOS == "darwin" {
		if content, err = readKeychain(ctx, dir); err != nil {
			return nil, false, err
		}
		inKeychain = content != nil
	}
	if content == nil {
		path, err := file(dir)
		if err != nil {
			return nil, false, err
		}
		content, err = os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	if json.Unmarshal(content, &document) != nil || document == nil {
		// The error of the decoder could quote the content.
		return nil, false, errors.New("the stored credentials are not a JSON object")
	}
	return document, inKeychain, nil
}

func remove(ctx context.Context, dir string) error {
	path, err := file(dir)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if runtime.GOOS != "darwin" {
		return nil
	}
	account, err := userName()
	if err != nil {
		return err
	}
	_, status, err := security(ctx, "", "delete-generic-password", "-a", account, "-s", service(dir))
	if status == notFound {
		return nil
	}
	return err
}

func file(dir string) (string, error) {
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, ".credentials.json"), nil
}

func writeFile(dir string, content []byte) error {
	path, err := file(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".credentials.json.*")
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(content)
	if err := errors.Join(writeErr, temporary.Sync(), temporary.Close()); err != nil {
		return errors.Join(err, os.Remove(temporary.Name()))
	}
	return os.Rename(temporary.Name(), path)
}

func service(dir string) string {
	if dir == "" {
		return "Claude Code-credentials"
	}
	sum := sha256.Sum256([]byte(dir))
	return "Claude Code-credentials-" + hex.EncodeToString(sum[:4])
}

func userName() (string, error) {
	name := os.Getenv("USER")
	if name == "" {
		current, err := user.Current()
		if err != nil {
			return "", err
		}
		name = current.Username
	}
	if strings.ContainsAny(name, "\"\\\n") {
		return "", errors.New("the user name cannot be used for the Keychain")
	}
	return name, nil
}

func readKeychain(ctx context.Context, dir string) ([]byte, error) {
	account, err := userName()
	if err != nil {
		return nil, err
	}
	output, status, err := security(ctx, "", "find-generic-password", "-a", account, "-w", "-s", service(dir))
	if status == notFound {
		return nil, nil
	}
	return bytes.TrimSpace(output), err
}

func writeKeychain(ctx context.Context, dir string, content []byte) error {
	account, err := userName()
	if err != nil {
		return err
	}
	command := fmt.Sprintf("add-generic-password -U -a \"%s\" -s \"%s\" -X \"%s\"\n", account, service(dir), hex.EncodeToString(content))
	arguments := []string{"-i"}
	if len(command) > maxCommand {
		// Other processes can see arguments for a moment, so they are used only
		// when standard input cannot take the command, as Claude Code does.
		command, arguments = "", []string{"add-generic-password", "-U", "-a", account, "-s", service(dir), "-X", hex.EncodeToString(content)}
	}
	if _, _, err := security(ctx, command, arguments...); err != nil {
		return err
	}
	// The program can report success although its command failed.
	stored, err := readKeychain(ctx, dir)
	if err != nil {
		return err
	}
	if !bytes.Equal(stored, content) {
		return errors.New("the Keychain did not store the sign-in")
	}
	return nil
}

// security runs the program that Claude Code uses for the Keychain as well, so
// macOS sees the same program change the items. Its errors never carry data.
func security(ctx context.Context, input string, arguments ...string) ([]byte, int, error) {
	ctx, cancel := context.WithTimeout(ctx, securityTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "security", arguments...)
	cmd.Stdin = strings.NewReader(input)
	output, err := cmd.Output()
	if err == nil {
		return output, 0, nil
	}
	err = fmt.Errorf("the Keychain could not be used (security %s: %w)", arguments[0], err)
	return nil, cmd.ProcessState.ExitCode(), err
}
