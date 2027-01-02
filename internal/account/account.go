// Package account stores the registered accounts and their latest quota.
package account

import (
	"cmp"
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"gorm.io/gorm"

	"github.com/vislake/speed/pkg/core"
	"github.com/vislake/speed/pkg/db"

	"github.com/wangzw/baton/internal/quota"
)

// ModuleName is the name of the module that declares the account table.
const ModuleName = "baton.account"

// Status is the outcome of an account's latest query.
type Status string

const (
	StatusOK            Status = "ok"
	StatusLoginRequired Status = "login_required"
	StatusError         Status = "error"
)

// Auth is how an account signs in.
type Auth string

const (
	AuthToken Auth = "token"
	AuthOAuth Auth = "oauth"
)

// Switching is how an account takes part in automatic switching.
type Switching string

const (
	// SwitchingAuto takes part.
	SwitchingAuto Switching = "auto"
	// SwitchingReserve is used only while no automatic account has quota left.
	SwitchingReserve Switching = "reserve"
	// SwitchingOff is never chosen by baton.
	SwitchingOff Switching = "off"
)

// DefaultGroup is the group of an account that was given none.
const DefaultGroup = "default"

// Settings are what a person decides about the use of an account.
type Settings struct {
	Switching Switching
	// Group names the accounts that baton may switch between.
	Group string `gorm:"column:group_name"`
	// An account is left when it has used these percentages. 0 is the limit of
	// an account for which a person set none.
	FiveHourLimit float64
	SevenDayLimit float64
}

// The limits of an account for which a person set none. That of the 7 days
// holds when they begin and rises evenly to 100 at their reset. That of the 5
// hours does not rise: its room is what a sudden burst uses before the account
// is left.
const (
	usualFiveHourLimit = 90.0
	usualSevenDayLimit = 95.0
	sevenDays          = 7 * 24 * time.Hour
)

// DefaultSettings are the settings of a new account.
func DefaultSettings() Settings {
	return Settings{Switching: SwitchingAuto, Group: DefaultGroup}
}

// LimitOfFiveHours is the percentage of its 5 hours at which the account is
// left.
func (s Settings) LimitOfFiveHours() float64 {
	return cmp.Or(s.FiveHourLimit, usualFiveHourLimit)
}

// LimitOfSevenDays is the percentage of its 7 days at which the account is left
// while they reset in left.
func (s Settings) LimitOfSevenDays(left time.Duration) float64 {
	if s.SevenDayLimit != 0 {
		return s.SevenDayLimit
	}
	return 100 - (100-usualSevenDayLimit)*float64(min(max(left, 0), sevenDays))/float64(sevenDays)
}

// Limits are the percentages of its 5 hours and of its 7 days at which the
// account is left at now.
func (a Account) Limits(now time.Time) (fiveHour, sevenDay float64) {
	left := sevenDays
	if a.SevenDayResetsAt != nil && now.Unix() < *a.SevenDayResetsAt {
		left = time.Unix(*a.SevenDayResetsAt, 0).Sub(now)
	}
	return a.Settings.LimitOfFiveHours(), a.Settings.LimitOfSevenDays(left)
}

var (
	ErrNotFound  = errors.New("account not found")
	ErrNameTaken = errors.New("account name already exists")
)

// CredentialTakenError reports a credential that another account already uses.
type CredentialTakenError struct{ Name string }

func (e *CredentialTakenError) Error() string {
	return fmt.Sprintf("this token or sign-in is already used by account %q", e.Name)
}

// Account is one registered account. Times are Unix seconds.
type Account struct {
	ID               int64 `gorm:"primaryKey"`
	Name             string
	Dir              string
	Token            string `gorm:"serializer:encrypted"`
	TokenIndex       string
	TokenSetAt       int64
	LoginExpiresAt   *int64
	Auth             Auth
	Email            string
	Organization     string
	Plan             string
	Status           Status
	LastError        string
	Failures         int
	AttemptedAt      int64
	FetchedAt        int64
	FiveHourUsed     *float64
	FiveHourResetsAt *int64
	SevenDayUsed     *float64
	SevenDayResetsAt *int64
	Settings         Settings `gorm:"embedded"`
}

// TableName names the table for GORM.
func (Account) TableName() string { return "accounts" }

// ReadingsKept is how long a reading stays stored.
const ReadingsKept = 8 * 24 * time.Hour

// Reading is the quota that one successful query found. Times are Unix seconds.
type Reading struct {
	ID        int64 `gorm:"primaryKey"`
	AccountID int64
	TakenAt   int64
	// InUse says that the account was the one Claude Code sessions used.
	InUse            bool
	FiveHourUsed     *float64
	FiveHourResetsAt *int64
	SevenDayUsed     *float64
	SevenDayResetsAt *int64
}

// TableName names the table for GORM.
func (Reading) TableName() string { return "readings" }

//go:embed migrations
var migrationFiles embed.FS

// Module declares the account table's migrations.
func Module() core.Module {
	tree, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		panic("account: embedded migrations: " + err.Error())
	}
	return core.Module{
		Name:      ModuleName,
		Requires:  []core.Requirement{{Token: (*db.Database)(nil)}},
		Resources: []any{db.Migrations{FS: tree}},
	}
}

// Store reads and writes accounts.
type Store struct{ database db.Database }

// NewStore returns a store over database.
func NewStore(database db.Database) *Store { return &Store{database: database} }

func (s *Store) session(ctx context.Context) *gorm.DB { return s.database.DB().WithContext(ctx) }

// List returns every account in name order, without tokens.
func (s *Store) List(ctx context.Context) ([]Account, error) {
	var accounts []Account
	err := s.session(ctx).Omit("Token").Order("name").Find(&accounts).Error
	return accounts, err
}

// Get returns the named account with its token.
func (s *Store) Get(ctx context.Context, name string) (Account, error) {
	return first(s.session(ctx).Where("name = ?", name))
}

// Reload returns the account with the given id with its token.
func (s *Store) Reload(ctx context.Context, id int64) (Account, error) {
	return first(s.session(ctx).Where("id = ?", id))
}

func first(query *gorm.DB) (Account, error) {
	var found []Account
	if err := query.Limit(1).Find(&found).Error; err != nil {
		return Account{}, err
	}
	if len(found) == 0 {
		return Account{}, ErrNotFound
	}
	return found[0], nil
}

// Credential is how an account signs in: a token, or the sign-in Claude Code
// keeps in the account's directory.
type Credential struct {
	Token string
	Login *quota.Login
}

// index identifies the credential without revealing it. A sign-in is identified
// by who it belongs to, so that signing in again gives the same index.
func (s *Store) index(c Credential) string {
	if c.Login != nil {
		return s.database.BlindIndex("oauth\x00" + c.Login.OrganizationID + "\x00" + c.Login.Email)
	}
	return s.database.BlindIndex(c.Token)
}

func (s *Store) row(dir string, c Credential, result quota.Result, now time.Time) Account {
	row := Account{
		Dir: dir, Auth: AuthToken, Token: c.Token, TokenIndex: s.index(c), TokenSetAt: now.Unix(),
		Status: StatusOK, AttemptedAt: now.Unix(), FetchedAt: now.Unix(),
	}
	if c.Login != nil {
		row.Auth, row.LoginExpiresAt = AuthOAuth, c.Login.ExpiresAt
		row.Email, row.Organization, row.Plan = c.Login.Email, c.Login.Organization, c.Login.Plan
	}
	row.FiveHourUsed, row.FiveHourResetsAt = columns(result.FiveHour)
	row.SevenDayUsed, row.SevenDayResetsAt = columns(result.SevenDay)
	return row
}

// Same reports whether the credential is the one the account already has.
func (s *Store) Same(a Account, c Credential) bool { return a.TokenIndex == s.index(c) }

// CheckAvailable refuses a credential that an account other than except uses.
func (s *Store) CheckAvailable(ctx context.Context, c Credential, except string) error {
	holder, err := first(s.session(ctx).Omit("Token").
		Where("token_index = ? AND name <> ?", s.index(c), except))
	if err == nil {
		return &CredentialTakenError{Name: holder.Name}
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Create saves a new account together with its first quota.
func (s *Store) Create(ctx context.Context, name, dir string, c Credential, result quota.Result, settings Settings, now time.Time) error {
	row := s.row(dir, c, result, now)
	row.Name, row.Settings = name, settings
	return s.explain(ctx, s.session(ctx).Create(&row).Error, c, name)
}

// Replace gives an account another credential and directory, together with the
// quota read with them. It moves to group. The readings are dropped unless the
// credential belongs to the same sign-in as before.
func (s *Store) Replace(ctx context.Context, a Account, dir string, c Credential, result quota.Result, group string, now time.Time) error {
	row := s.row(dir, c, result, now)
	row.Settings.Group = group
	err := s.session(ctx).Transaction(func(tx *gorm.DB) error {
		update := tx.Model(&Account{ID: a.ID}).Select("*").Omit("ID", "Name", "Switching", "FiveHourLimit", "SevenDayLimit").Updates(row)
		if update.Error != nil {
			return update.Error
		}
		if update.RowsAffected == 0 {
			return ErrNotFound
		}
		if row.TokenIndex == a.TokenIndex {
			return nil
		}
		return tx.Where("account_id = ?", a.ID).Delete(&Reading{}).Error
	})
	return s.explain(ctx, err, c, a.Name)
}

// explain names what a refused write collided with.
func (s *Store) explain(ctx context.Context, err error, c Credential, name string) error {
	if !errors.Is(err, gorm.ErrDuplicatedKey) {
		return err
	}
	if taken := s.CheckAvailable(ctx, c, name); taken != nil {
		return taken
	}
	return ErrNameTaken
}

// SaveResult records a successful query made with the credential queried carries,
// and adds a reading. inUse says whether Claude Code sessions were using the
// account. It changes nothing when the account has since been removed or given
// another credential or directory.
func (s *Store) SaveResult(ctx context.Context, queried Account, result quota.Result, inUse bool, now time.Time) error {
	fiveUsed, fiveReset := columns(result.FiveHour)
	sevenUsed, sevenReset := columns(result.SevenDay)
	changes := map[string]any{
		"status": StatusOK, "last_error": "", "failures": 0,
		"attempted_at": now.Unix(), "fetched_at": now.Unix(),
		"five_hour_used": fiveUsed, "five_hour_resets_at": fiveReset,
		"seven_day_used": sevenUsed, "seven_day_resets_at": sevenReset,
	}
	return s.session(ctx).Transaction(func(tx *gorm.DB) error {
		update := current(tx, queried).Updates(changes)
		if update.Error != nil || update.RowsAffected == 0 {
			return update.Error
		}
		if err := tx.Where("taken_at < ?", now.Add(-ReadingsKept).Unix()).Delete(&Reading{}).Error; err != nil {
			return err
		}
		return tx.Create(&Reading{
			AccountID: queried.ID, TakenAt: now.Unix(), InUse: inUse,
			FiveHourUsed: fiveUsed, FiveHourResetsAt: fiveReset, SevenDayUsed: sevenUsed, SevenDayResetsAt: sevenReset,
		}).Error
	})
}

// Readings returns the readings taken since the given time, those of one account
// together and in the order they were taken.
func (s *Store) Readings(ctx context.Context, since time.Time) ([]Reading, error) {
	var readings []Reading
	err := s.session(ctx).Where("taken_at >= ?", since.Unix()).Order("account_id, taken_at, id").Find(&readings).Error
	return readings, err
}

// SaveFailure records a failed query and keeps the last quota.
func (s *Store) SaveFailure(ctx context.Context, queried Account, status Status, message string, now time.Time) error {
	return s.update(ctx, queried, map[string]any{
		"status": status, "last_error": message,
		"failures": gorm.Expr("failures + 1"), "attempted_at": now.Unix(),
	})
}

func (s *Store) update(ctx context.Context, queried Account, changes map[string]any) error {
	return current(s.session(ctx), queried).Updates(changes).Error
}

// current selects the account as long as it still has the credential and the
// directory that queried carries.
func current(tx *gorm.DB, queried Account) *gorm.DB {
	return tx.Model(&Account{}).Where("id = ? AND token_index = ? AND dir = ?", queried.ID, queried.TokenIndex, queried.Dir)
}

// Configure changes the settings of an account.
func (s *Store) Configure(ctx context.Context, id int64, settings Settings) error {
	update := s.session(ctx).Model(&Account{}).Where("id = ?", id).Updates(map[string]any{
		"switching": settings.Switching, "group_name": settings.Group,
		"five_hour_limit": settings.FiveHourLimit, "seven_day_limit": settings.SevenDayLimit,
	})
	if update.Error == nil && update.RowsAffected == 0 {
		return ErrNotFound
	}
	return update.Error
}

// Delete removes an account and its readings.
func (s *Store) Delete(ctx context.Context, id int64) error {
	return s.session(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("account_id = ?", id).Delete(&Reading{}).Error; err != nil {
			return err
		}
		return tx.Delete(&Account{}, id).Error
	})
}

func columns(window *quota.Window) (used *float64, resetsAt *int64) {
	if window == nil {
		return nil, nil
	}
	return &window.UsedPercentage, &window.ResetsAt
}
