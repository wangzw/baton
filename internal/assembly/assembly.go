// Package assembly owns the data directory and assembles the modules a command
// runs with.
package assembly

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/vislake/speed/pkg/config"
	jsonformat "github.com/vislake/speed/pkg/config/format/json"
	"github.com/vislake/speed/pkg/core"
	"github.com/vislake/speed/pkg/db"
	"github.com/vislake/speed/pkg/db/sqlite"
	"github.com/vislake/speed/pkg/log"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/filelock"
)

// Home is the directory that holds everything baton keeps.
type Home string

// Open returns the data directory at path, creating it when it is missing. An
// empty path is ~/.baton.
func Open(path string) (Home, error) {
	if path == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(user, ".baton")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("data directory %s is accessible to other users; run chmod 700 on it first", absolute)
	}
	return Home(absolute), nil
}

func (h Home) file(name string) string { return filepath.Join(string(h), name) }
func (h Home) database() string        { return h.file("baton.db") }
func (h Home) key() string             { return h.file("key") }

// Accounts holds one directory per account.
func (h Home) Accounts() string  { return h.file("accounts") }
func (h Home) setupLock() string { return h.file("setup.lock") }

// DaemonLock is the lock file a running daemon holds.
func (h Home) DaemonLock() string { return h.file("daemon.lock") }

// prepare returns the encryption key, creating it and the database file on
// first use. The caller holds the setup lock.
func (h Home) prepare() (string, error) {
	content, err := os.ReadFile(h.key())
	if err == nil {
		key := strings.TrimSpace(string(content))
		if key == "" {
			return "", fmt.Errorf("key file %s is empty", h.key())
		}
		return key, h.createDatabase()
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if info, err := os.Stat(h.database()); err == nil && info.Size() > 0 {
		return "", fmt.Errorf("key file %s is missing, so the saved tokens cannot be decrypted; restore the file", h.key())
	}
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	key := hex.EncodeToString(random)
	if err := writeFileAtomically(h.key(), []byte(key+"\n")); err != nil {
		return "", err
	}
	return key, h.createDatabase()
}

// createDatabase makes the file before SQLite does, so that it and the files
// SQLite adds beside it are private to the owner.
func (h Home) createDatabase() error {
	file, err := os.OpenFile(h.database(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	return file.Close()
}

func writeFileAtomically(path string, content []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, writeErr := temporary.Write(content)
	if err := errors.Join(writeErr, temporary.Sync(), temporary.Close()); err != nil {
		return errors.Join(err, os.Remove(temporary.Name()))
	}
	return os.Rename(temporary.Name(), path)
}

// DaemonRunning reports whether a daemon holds its lock.
func (h Home) DaemonRunning() bool {
	lock, err := filelock.Try(h.DaemonLock())
	if err == nil {
		lock.Release()
		return false
	}
	return errors.Is(err, filelock.ErrHeld)
}

// Log says what a run logs: the lowest level, the format text or json, and the
// file it goes to instead of standard error.
type Log struct{ Level, Format, File string }

// A log file and its archives take up to 20 MB.
const (
	logFileMB   = 5
	logArchives = 3
	errorsLimit = 1 << 20
)

// ErrorLog receives what the daemon prints outside its log on macOS, such as
// the reason why it could not start.
func (h Home) ErrorLog() string { return h.file("daemon-errors.log") }

// TrimErrorLog empties the error log when it has grown large. A daemon that
// fails at every start would fill the disk otherwise.
func (h Home) TrimErrorLog() error {
	info, err := os.Stat(h.ErrorLog())
	if errors.Is(err, fs.ErrNotExist) || err == nil && info.Size() <= errorsLimit {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Truncate(h.ErrorLog(), 0)
}

type defaults []byte

func (d defaults) Format() string { return "json" }
func (d defaults) Data() []byte   { return d }

func (h Home) defaults(key string, output Log) (defaults, error) {
	dsn := url.URL{Scheme: "file", Path: h.database(), RawQuery: "_journal_mode=WAL&_busy_timeout=5000"}
	destination := map[string]any{"to": "stderr", "format": output.Format}
	if output.File != "" {
		destination = map[string]any{
			"to": "file", "format": output.Format, "path": output.File,
			"max-size-mb": logFileMB, "max-files": logArchives,
		}
	}
	return json.Marshal(map[string]any{
		"db": map[string]any{"sqlite": map[string]any{"dsn": dsn.String(), "encryption-key": key}},
		"log": map[string]any{
			"level":   output.Level,
			"outputs": []map[string]any{destination},
		},
	})
}

// Run opens the database, starts the extra modules, runs action and shuts down.
func (h Home) Run(ctx context.Context, output Log, action func(context.Context, *account.Store) error, extra ...core.Module) error {
	setup, _, err := filelock.Wait(ctx, h.setupLock())
	if err != nil {
		return err
	}
	defer setup.Release()
	key, err := h.prepare()
	if err != nil {
		return err
	}
	document, err := h.defaults(key, output)
	if err != nil {
		return err
	}

	reg := core.New()
	reg.Register(config.Module())
	reg.Register(jsonformat.Module())
	reg.Register(core.Module{Name: "baton.host", Resources: []any{document}})
	reg.Register(log.Module())
	sqliteModule, ok := core.ProcessRegistry.Lookup(sqlite.ModuleName)
	if !ok {
		return errors.New("the SQLite module is not registered")
	}
	reg.Register(sqliteModule)
	reg.Register(account.Module())
	participants := []string{log.ModuleName, sqlite.ModuleName, account.ModuleName}
	for _, module := range extra {
		reg.Register(module)
		participants = append(participants, module.Name)
	}

	// The library reports where each sensitive item came from and prints errors.
	// baton sets those items itself and prints the returned error.
	app := config.NewApp(reg).WithArgs().WithStreams(io.Discard, io.Discard)
	root := app.Root()
	root.Include(participants...)
	var actionErr error
	root.Do(core.StageServe, func(ctx context.Context, reg *core.Registry) error {
		// Migrations are done, so another process may open the database.
		setup.Release()
		database, err := core.Resolve[db.Database](reg)
		if err != nil {
			return err
		}
		if ctx, err = log.ContextFor(ctx, reg, "baton"); err != nil {
			return err
		}
		actionErr = action(ctx, account.NewStore(database))
		return nil
	})
	driveErr := app.Execute(ctx)
	return errors.Join(actionErr, driveErr)
}
