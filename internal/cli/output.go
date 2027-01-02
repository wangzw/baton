package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/width"

	"github.com/wangzw/baton/internal/account"
	"github.com/wangzw/baton/internal/assembly"
	"github.com/wangzw/baton/internal/poll"
)

const expiryWarning = 14 * 24 * time.Hour

// listing is every account as --json prints it.
type listing struct {
	DaemonRunning bool `json:"daemon_running"`
	// Switching says whether baton chooses the account Claude Code uses.
	Switching bool `json:"switching"`
	// Group is the group that baton switches within, while switching is on.
	Group    *string `json:"group"`
	Accounts []view  `json:"accounts"`
}

// forecastListing is the listing as list --json prints it: with the forecast
// of the accounts of the group that baton may use together, which is null
// while switching is off.
type forecastListing struct {
	listing
	Forecast []forecastView `json:"forecast"`
}

// view is one account as show --json prints it.
type view struct {
	Name string `json:"name"`
	// Active marks the account that Claude Code uses while switching is on.
	Active   bool           `json:"active"`
	Status   account.Status `json:"status"`
	Error    *string        `json:"error"`
	FiveHour *windowView    `json:"five_hour"`
	SevenDay *windowView    `json:"seven_day"`
	// Forecast has one entry for each of the last 1, 3 and 5 hours. Only list
	// gives it.
	Forecast []forecastView `json:"forecast,omitempty"`
	// FetchedAt is when the quota was read, AttemptedAt when a query last ran.
	FetchedAt   time.Time `json:"fetched_at"`
	AttemptedAt time.Time `json:"attempted_at"`

	Auth account.Auth `json:"auth"`
	// These are null for an account with a token, which takes no part. The
	// limits are those that hold now.
	Switching     *account.Switching `json:"switching"`
	Group         *string            `json:"group"`
	FiveHourLimit *float64           `json:"five_hour_limit"`
	SevenDayLimit *float64           `json:"seven_day_limit"`
	// sevenDayRises says that no limit of the 7 days was set, so that it rises
	// until they reset.
	sevenDayRises bool
	// These are known only for an account signed in with OAuth.
	Email          *string    `json:"email"`
	Organization   *string    `json:"organization"`
	Plan           *string    `json:"plan"`
	SignedInAt     *time.Time `json:"signed_in_at"`
	LoginExpiresAt *time.Time `json:"login_expires_at"`
	// These are set only for an account with a token. Claude Code does not
	// report when a token expires, so the expiry is one year after it was set.
	TokenSetAt           *time.Time `json:"token_set_at"`
	TokenExpiresAt       *time.Time `json:"token_expires_at"`
	TokenExpiryEstimated bool       `json:"token_expiry_estimated"`
}

// windowView is one quota window. UsedPercentage is null once the window has
// been reset since the quota was read.
type windowView struct {
	UsedPercentage *float64  `json:"used_percentage"`
	ResetsAt       time.Time `json:"resets_at"`
	Reset          bool      `json:"reset"`
}

// forecastView is what the mean use of the last Hours says about the quota.
// A window is null when the readings do not tell it.
type forecastView struct {
	Hours    int          `json:"hours"`
	FiveHour *outlookView `json:"five_hour"`
	SevenDay *outlookView `json:"seven_day"`
}

// outlookView is how one quota goes on at a mean use. PerHour is that use in
// percentage points an hour, and RunsOutAt is when the quota is used up and its
// reset must be waited for, or null.
type outlookView struct {
	PerHour   float64    `json:"per_hour"`
	RunsOutAt *time.Time `json:"runs_out_at"`
}

func forecastViews(forecasts []poll.Forecast) []forecastView {
	if forecasts == nil {
		return nil
	}
	all := make([]forecastView, 0, len(forecasts))
	for _, f := range forecasts {
		all = append(all, forecastView{Hours: f.Hours, FiveHour: outlookOf(f.FiveHour), SevenDay: outlookOf(f.SevenDay)})
	}
	return all
}

func outlookOf(o *poll.Outlook) *outlookView {
	if o == nil {
		return nil
	}
	v := &outlookView{PerHour: math.Round(o.PerHour*100) / 100}
	if !o.RunsOut.IsZero() {
		at := o.RunsOut.UTC().Truncate(time.Second)
		v.RunsOutAt = &at
	}
	return v
}

func (p *program) views(h assembly.Home, accounts []account.Account) []view {
	all := make([]view, 0, len(accounts))
	for _, a := range accounts {
		all = append(all, p.view(h, a))
	}
	return all
}

// forecast gives each view what the use of the last hours says about its
// account, and returns the same for the accounts of group together, which is
// nil without a group.
func (p *program) forecast(ctx context.Context, h assembly.Home, store *account.Store, accounts []account.Account, views []view, group string) ([]forecastView, error) {
	now := p.now()
	readings, err := store.Readings(ctx, now.Add(-poll.ForecastSpan))
	if err != nil {
		return nil, err
	}
	each, together := poll.Forecasts(accounts, readings, group, newPoller(h, nil, nil).ActiveDir(), now)
	for i, a := range accounts {
		views[i].Forecast = forecastViews(each[a.ID])
	}
	return forecastViews(together), nil
}

func (p *program) view(h assembly.Home, a account.Account) view {
	v := viewOf(a, p.now())
	v.Active = newPoller(h, nil, nil).ActiveDir() == a.Dir
	return v
}

func viewOf(a account.Account, now time.Time) view {
	v := view{
		Name:        a.Name,
		Status:      a.Status,
		FiveHour:    windowOf(a.FiveHourUsed, a.FiveHourResetsAt, now),
		SevenDay:    windowOf(a.SevenDayUsed, a.SevenDayResetsAt, now),
		FetchedAt:   time.Unix(a.FetchedAt, 0).UTC(),
		AttemptedAt: time.Unix(a.AttemptedAt, 0).UTC(),
		Auth:        a.Auth,
	}
	if a.LastError != "" {
		v.Error = &a.LastError
	}
	set := time.Unix(a.TokenSetAt, 0).UTC()
	if a.Auth == account.AuthToken {
		expires := set.AddDate(1, 0, 0)
		v.TokenSetAt, v.TokenExpiresAt, v.TokenExpiryEstimated = &set, &expires, true
		return v
	}
	v.SignedInAt, v.Email = &set, &a.Email
	v.Switching, v.Group = &a.Settings.Switching, &a.Settings.Group
	five, seven := a.Limits(now)
	seven = math.Round(seven*10) / 10
	v.FiveHourLimit, v.SevenDayLimit, v.sevenDayRises = &five, &seven, a.Settings.SevenDayLimit == 0
	if a.Organization != "" {
		v.Organization = &a.Organization
	}
	if a.Plan != "" {
		v.Plan = &a.Plan
	}
	if a.LoginExpiresAt != nil {
		expires := time.Unix(*a.LoginExpiresAt, 0).UTC()
		v.LoginExpiresAt = &expires
	}
	return v
}

func windowOf(used *float64, resetsAt *int64, now time.Time) *windowView {
	if used == nil || resetsAt == nil {
		return nil
	}
	w := &windowView{ResetsAt: time.Unix(*resetsAt, 0).UTC()}
	if w.Reset = !now.Before(w.ResetsAt); !w.Reset {
		w.UsedPercentage = used
	}
	return w
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

// printAll prints every account, and with forecast also how long the quota
// lasts at the use of the last hours. The two tables then say what they are.
func (p *program) printAll(ctx context.Context, h assembly.Home, store *account.Store, forecast bool) error {
	accounts, err := store.List(ctx)
	if err != nil {
		return err
	}
	group := newPoller(h, nil, nil).Group(accounts)
	views := p.views(h, accounts)
	var together []forecastView
	if forecast {
		if together, err = p.forecast(ctx, h, store, accounts, views, group); err != nil {
			return err
		}
	}
	if p.json {
		all := listing{DaemonRunning: h.DaemonRunning(), Accounts: views}
		if group != "" {
			all.Switching, all.Group = true, &group
		}
		if forecast {
			return writeJSON(p.stdout, forecastListing{all, together})
		}
		return writeJSON(p.stdout, all)
	}
	if len(accounts) == 0 {
		_, err = fmt.Fprintln(p.stdout, "No accounts yet. Add one with: baton login NAME")
		return err
	}
	rows := forecastTable(views, group, together, p.now())
	if rows != nil {
		if _, err := fmt.Fprintln(p.stdout, "Quota used:"); err != nil {
			return err
		}
	}
	if err := p.printTable(h, views); err != nil || rows == nil {
		return err
	}
	return p.printForecast(rows, group, together)
}

func (p *program) printNamed(ctx context.Context, h assembly.Home, store *account.Store, name string) error {
	a, err := store.Get(ctx, name)
	if err != nil {
		return err
	}
	if p.json {
		return writeJSON(p.stdout, p.view(h, a))
	}
	return p.printTable(h, []view{p.view(h, a)})
}

func (p *program) printTable(h assembly.Home, all []view) error {
	now := p.now()
	rows := [][]string{{"", "NAME", "GROUP", "SWITCHING", "5H", "RESETS", "7D", "RESETS", "STATUS", "UPDATED"}}
	for _, v := range all {
		mark := ""
		if v.Active {
			mark = "*"
		}
		group, switching := "-", "-"
		if v.Group != nil {
			group, switching = *v.Group, string(*v.Switching)
		}
		rows = append(rows, []string{
			mark, v.Name, group, switching, usedText(v.FiveHour), resetText(v.FiveHour, now),
			usedText(v.SevenDay), resetText(v.SevenDay, now), statusText(v), agoText(v.FetchedAt, now),
		})
	}
	if err := writeTable(p.stdout, rows, slices.Index(rows[0], "5H"), slices.Index(rows[0], "7D")); err != nil {
		return err
	}
	for _, v := range all {
		switch {
		case v.TokenExpiresAt != nil && v.TokenExpiresAt.Sub(now) < expiryWarning:
			p.note("note: the token of %s expires on %s; replace it with baton set-token", v.Name, tokenExpiryText(v))
		case v.LoginExpiresAt != nil && v.LoginExpiresAt.Sub(now) < expiryWarning:
			p.note("note: the sign-in of %s expires on %s; sign in again with baton login", v.Name, dateText(*v.LoginExpiresAt))
		}
	}
	if !h.DaemonRunning() {
		p.note("note: the daemon is not running, so the quota is not updated automatically")
	}
	return nil
}

// forecastTable returns the rows of the forecast of list: for each account and
// for the accounts of the group together, the use of the 5 hours an hour over
// the last hours and how long the quotas last at it. Accounts of which nothing
// is known are left out, and there are no rows when nothing is known.
func forecastTable(all []view, group string, together []forecastView, now time.Time) [][]string {
	type line struct {
		mark, name string
		forecast   []forecastView
	}
	known := func(forecast []forecastView) bool {
		return slices.ContainsFunc(forecast, func(f forecastView) bool { return f.FiveHour != nil || f.SevenDay != nil })
	}
	var lines []line
	// The lines begin where printTable begins those of the accounts, which
	// depends on whether one of them is marked.
	indent := ""
	for _, v := range all {
		mark := ""
		if v.Active {
			mark, indent = "*", " "
		}
		if known(v.Forecast) {
			lines = append(lines, line{mark, v.Name, v.Forecast})
		}
	}
	if len(lines) == 0 && !known(together) {
		return nil
	}
	if together != nil {
		lines = append(lines, line{"", "group " + group, together})
	}
	rows := [][]string{{"", ""}, {indent, "NAME"}}
	for _, l := range lines {
		rows = append(rows, []string{l.mark, l.name})
	}
	for _, column := range []struct {
		title string
		text  func(forecastView) string
	}{
		{"USE/H", func(f forecastView) string { return rateText(f.FiveHour) }},
		{"5H LASTS", func(f forecastView) string { return lastsText(f.FiveHour, now) }},
		{"7D LASTS", func(f forecastView) string { return lastsText(f.SevenDay, now) }},
	} {
		cells := make([][]string, len(lines)+1)
		for _, f := range lines[0].forecast {
			cells[0] = append(cells[0], strconv.Itoa(f.Hours)+"H")
		}
		for n, l := range lines {
			for _, f := range l.forecast {
				cells[n+1] = append(cells[n+1], column.text(f))
			}
		}
		under := align(cells, func(int) bool { return true })
		middle := max(displayWidth(under[0])-displayWidth(column.title), 0) / 2
		rows[0] = append(rows[0], "  "+strings.Repeat(" ", middle)+column.title)
		for n, text := range under {
			rows[n+1] = append(rows[n+1], "  "+text)
		}
	}
	return rows
}

// printForecast prints the rows of the forecast of list, and says when the
// accounts of the group run out.
func (p *program) printForecast(rows [][]string, group string, together []forecastView) error {
	if _, err := fmt.Fprintln(p.stdout, "\nForecast at the use of the last 1, 3 and 5 hours:"); err != nil {
		return err
	}
	if err := writeTable(p.stdout, rows); err != nil {
		return err
	}
	now := p.now()
	for _, quota := range []struct {
		name string
		of   func(forecastView) *outlookView
	}{
		{"5-hour", func(f forecastView) *outlookView { return f.FiveHour }},
		{"7-day", func(f forecastView) *outlookView { return f.SevenDay }},
	} {
		if text := warning(group, quota.name, together, quota.of, now); text != "" {
			p.note("note: %s", text)
		}
	}
	return nil
}

// warning says that the accounts of the group run out of a quota, by the
// forecast that runs out first. It is empty when none does.
func warning(group, quota string, together []forecastView, of func(forecastView) *outlookView, now time.Time) string {
	var soonest *time.Time
	over := ""
	for _, f := range together {
		if o := of(f); o != nil && o.RunsOutAt != nil && (soonest == nil || o.RunsOutAt.Before(*soonest)) {
			soonest, over = o.RunsOutAt, strconv.Itoa(f.Hours)+" hours"
		}
	}
	switch {
	case soonest == nil:
		return ""
	case !soonest.After(now):
		return fmt.Sprintf("the accounts of group %q have no %s quota left", group, quota)
	}
	return fmt.Sprintf("at the use of the last %s, the accounts of group %q run out of their %s quota in %s",
		strings.Replace(over, "1 hours", "hour", 1), group, quota, spanText(soonest.Sub(now)))
}

func rateText(o *outlookView) string {
	if o == nil {
		return "-"
	}
	return strconv.FormatFloat(o.PerHour, 'f', 1, 64)
}

// lastsText is how long a quota lasts: "ok" until its reset.
func lastsText(o *outlookView, now time.Time) string {
	switch {
	case o == nil:
		return "-"
	case o.RunsOutAt == nil:
		return "ok"
	}
	return spanText(o.RunsOutAt.Sub(now))
}

func spanText(d time.Duration) string {
	hours := d.Hours()
	switch {
	case d < time.Hour:
		return strconv.Itoa(max(int(d.Minutes()), 0)) + "m"
	case hours < 9.95:
		return strconv.FormatFloat(hours, 'f', 1, 64) + "h"
	case hours < 99.5:
		return strconv.FormatFloat(hours, 'f', 0, 64) + "h"
	}
	return strconv.FormatFloat(hours/24, 'f', 1, 64) + "d"
}

func (p *program) printDetail(v view) error {
	now := p.now()
	stamp := func(t time.Time) string { return t.Local().Format("2006-01-02 15:04") }
	rows := [][]string{
		{"Name", v.Name},
		{"Status", statusText(v)},
		{"5 hours", windowText(v.FiveHour, now)},
		{"7 days", windowText(v.SevenDay, now)},
		{"Updated", stamp(v.FetchedAt) + " (" + agoText(v.FetchedAt, now) + ")"},
		{"Last query", stamp(v.AttemptedAt)},
	}
	if v.Auth == account.AuthToken {
		rows = append(rows, []string{"Token set", stamp(*v.TokenSetAt)}, []string{"Token expires", tokenExpiryText(v)})
	} else {
		text := func(value *string) string {
			if value == nil {
				return "-"
			}
			return *value
		}
		expires := "unknown"
		if v.LoginExpiresAt != nil {
			expires = stamp(*v.LoginExpiresAt)
		}
		sevenDays := percentText(*v.SevenDayLimit) + " of the 7 days"
		if v.sevenDayRises {
			sevenDays += " now, 100% at their reset"
		}
		rows = append(rows, []string{"Email", text(v.Email)}, []string{"Organization", text(v.Organization)},
			[]string{"Plan", text(v.Plan)}, []string{"Signed in", stamp(*v.SignedInAt)}, []string{"Sign-in expires by", expires},
			[]string{"Switching", string(*v.Switching)}, []string{"Group", *v.Group},
			[]string{"Left at", percentText(*v.FiveHourLimit) + " of the 5 hours, " + sevenDays})
	}
	if v.Error != nil {
		rows = append(rows, []string{"Last error", *v.Error})
	}
	return writeTable(p.stdout, rows)
}

func dateText(t time.Time) string { return t.Local().Format("2006-01-02") }

func tokenExpiryText(v view) string {
	return dateText(*v.TokenExpiresAt) + " (estimated: one year after it was set)"
}

func windowText(w *windowView, now time.Time) string {
	if w == nil || w.Reset {
		return usedText(w)
	}
	return usedText(w) + " used, resets " + resetText(w, now)
}

func usedText(w *windowView) string {
	switch {
	case w == nil:
		return "-"
	case w.Reset:
		return "reset"
	}
	return percentText(*w.UsedPercentage)
}

func percentText(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64) + "%"
}

func resetText(w *windowView, now time.Time) string {
	if w == nil || w.Reset {
		return "-"
	}
	at, today := w.ResetsAt.Local(), now.Local()
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	switch day(at) {
	case day(today):
		return "today " + at.Format("15:04")
	case day(today.AddDate(0, 0, 1)):
		return "tomorrow " + at.Format("15:04")
	}
	return at.Format("01-02 15:04")
}

func statusText(v view) string {
	switch v.Status {
	case account.StatusOK:
		return "ok"
	case account.StatusLoginRequired:
		if v.Auth == account.AuthOAuth {
			return "sign in again"
		}
		return "token rejected"
	case account.StatusError:
		return "query failed"
	}
	return string(v.Status)
}

func agoText(t, now time.Time) string {
	switch elapsed := now.Sub(t); {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed.Minutes()))
	case elapsed < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(elapsed.Hours()/24))
	}
}

// writeTable prints rows in columns two spaces apart. The cells of the columns
// in right stand at the right of their column, the others at its left.
func writeTable(w io.Writer, rows [][]string, right ...int) error {
	var text strings.Builder
	for _, line := range align(rows, func(column int) bool { return slices.Contains(right, column) }) {
		text.WriteString(strings.TrimRight(line, " "))
		text.WriteByte('\n')
	}
	_, err := io.WriteString(w, text.String())
	return err
}

// align lays rows out in columns two spaces apart and returns a line for each
// row, all of the same width. A cell stands at the right of its column when
// right holds for the column, and at its left otherwise.
func align(rows [][]string, right func(column int) bool) []string {
	widths := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			widths[i] = max(widths[i], displayWidth(cell))
		}
	}
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		var line strings.Builder
		for i, cell := range row {
			if i > 0 {
				line.WriteString("  ")
			}
			space := strings.Repeat(" ", widths[i]-displayWidth(cell))
			if right(i) {
				line.WriteString(space + cell)
			} else {
				line.WriteString(cell + space)
			}
		}
		lines = append(lines, line.String())
	}
	return lines
}

// displayWidth counts terminal columns, two for a wide character.
func displayWidth(text string) int {
	columns := 0
	for _, r := range text {
		switch width.LookupRune(r).Kind() {
		case width.EastAsianWide, width.EastAsianFullwidth:
			columns += 2
		default:
			columns++
		}
	}
	return columns
}
