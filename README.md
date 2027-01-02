# baton

Register several Claude Code accounts, let a daemon query their quota on a schedule, and read it on the command line. Runs on macOS and Linux.

## Usage

Install Claude Code first, then the latest release of `baton`:

```bash
curl -fsSL https://github.com/wangzw/baton/releases/latest/download/install.sh | sh
```

The script checks the download against the checksums of the release and puts `baton` into `~/.local/bin`. Set `BATON_INSTALL_DIR` for another directory or `BATON_VERSION` for a certain release, such as `v0.1.0`. Every release has its own `install.sh`, which installs that release by default. To build from source instead, run `make install`; `BINDIR` changes the directory.

There are two ways to register an account, and you can mix them.

The recommended one is to sign in with the browser. `baton` calls the official `claude auth login`, and you authorize it on the web page:

```bash
baton login main
```

This way `baton` can show the email address, organization, plan and latest expiry of the sign-in, which may end a few days earlier. Using the account does not extend the sign-in. When it has expired, run the same command again.

With several accounts, the browser may still be signed in to the previous one, so check the account on the page before you authorize, or use a private window. After signing in, `baton` prints the email address and organization. With `--email ADDRESS` it refuses any other account. On a server without a browser, open the link shown in the terminal on another computer and follow the prompts.

The other way is a token. Run `claude setup-token` on any machine with the account you want to register, then give the token to `baton`:

```bash
baton add spare                            # prompts for the token and hides the input
baton add spare --token-file token.txt     # or reads it from a file
```

Then start the daemon and look at the quota:

```bash
baton daemon    # runs in the foreground, queries more often the faster the quota is used
baton list
```

## Automatic account switching

```bash
baton enable     # back up Claude Code's current default sign-in and use the best account
baton daemon     # keep this running; it decides when to switch
baton disable    # stop switching and restore the original sign-in
```

Run `claude` as usual. `baton` replaces Claude Code's default sign-in, so running sessions need no restart once you have [let them continue](#letting-sessions-continue); on macOS they move to the new account after about 30 seconds. Session history, settings, plugins and MCP server sign-ins stay the same.

After each round of queries the daemon looks at the account in use and switches when any of these is true:

- The account has reached a limit: 90% of its 5-hour quota, or of its 7-day quota 95% when the 7 days begin, rising evenly to 100% at their reset. You can [set other limits](#settings-of-an-account) for each account.
- A query shows 99% of a quota. The queries report whole percentages, so nothing may be left of it, whatever the limit.
- At the rate your sessions use it, the account would reach one of these limits within 5 minutes.
- Its sign-in has expired.
- Another account is better to use by a clear margin, as described below, and the last switch was at least 15 minutes ago.

The last one does not apply to an account you chose with `baton switch NAME`.

`baton` takes the rate of your sessions from its own queries. While another account could take over, it queries the account in use not only [as often as its use asks for](#how-the-quota-is-read), but also more often the less room the account has left, up to once a minute, so that many sessions starting at once are noticed before the quota is gone. Once its room asks for a query every 5 minutes or more often, and also when it is used up, its sign-in has expired or it is not set to `auto`, `baton` queries the accounts that could follow at least every 5 minutes. In each round it queries the account in use first and decides at once, so that a slow query of another account does not delay a switch.

To compare two accounts, `baton` works out two numbers for each:

- How much it is the account's turn to have its 7-day quota used, in percentage points: the quota it has left below its limit, less 30 points for every day until it resets, less the points that were used of it in the last 7 days. Quota that lapses first is used first, so a reset that is a day nearer counts like 30 points more quota. What was used of an account counts for 7 days, whoever used it and whether or not the account has reset since, so the use goes round the accounts, and one that is used much elsewhere is used less by your sessions. `baton` counts the use that its queries saw, and at least what the account shows as used. For what an account had used before the first query of the last 7 days, `baton` assumes even use since the account's 7 days began, and counts the part that falls into the last 7 days. Of an account that is not in use, at most 15 points count for every hour until its reset, which lowers its turn in the last hours before that.
- The 5-hour quota the account would lack in the next 2 hours, or until it resets if that is sooner, if it served your sessions alone at their mean rate of the last hour. This is nothing for an account that can go on that long.

It switches for balance when it is another account's turn by 20 points more, or when the other would lack 40 points less of its 5-hour quota, or both together amount to as much, such as 10 points of the first and 20 of the second. The two are added, so a disadvantage in one counts against an advantage in the other. Smaller differences are accepted, because every switch may cost prompt cache. A point that is used counts twice in the first number, as quota that is gone and as use of the last 7 days, so of two accounts that reset together and were used alike before that, the sessions leave the one that has used 10 points more. `baton` does not switch for the 7 days to an account of which less than 10 points count: one that has less than 10 points left, or less than 40 minutes until it resets. As long as such an account is the best one to follow, it does not switch for the 7 days at all.

The account that follows must be able to serve for 15 minutes, at the rate of your sessions or at 1 point of the 5-hour quota a minute if they use less. When the account in use runs out and no other can, the one that lasts longest follows, provided it lasts at least 1.5 times as long as the one in use. An account with less than 5 points of its 5-hour quota or 2 points of its 7-day quota below its limits follows only an account that has reached a limit or lost its sign-in, and `baton enable` and `baton switch` choose it only when there is no other. An account whose latest query failed can still follow for 20 minutes after its last successful query. If no account qualifies, `baton` does not switch.

`baton` compares percentages and does not know that plans differ in size. Only accounts registered with `baton login` take part; accounts added with a `setup-token` token do not.

Limitations:

- All Claude Code sessions that use the default sign-in switch together. Sessions with `CLAUDE_CONFIG_DIR` or `CLAUDE_CODE_OAUTH_TOKEN` set are not affected.
- Since version 2.1.339, Claude Code stops a session whose account changed ("This session belongs to another account") until you answer. See [Letting sessions continue](#letting-sessions-continue).
- A switch most likely invalidates the prompt cache, so the next message in a long conversation uses more quota.
- Do not run `/login` or `/logout` in Claude Code while switching is enabled. When `baton` finds that the default sign-in was changed, it stops switching and reports an error. Run `baton enable` to start again or `baton disable` to turn switching off: a new sign-in is kept, and after a sign-out the original one is restored. The account that was in use then needs a new `baton login`.
- `/status` may still show the email address of the original account. The account marked `*` in `baton list` is the one in use.
- The format in which Claude Code stores credentials is undocumented and may change with an upgrade. `baton` stops switching when it does not recognize the format. `go test ./internal/credential` checks it against the installed `claude`.
- Anthropic's terms do not say clearly whether rotating accounts automatically is allowed. Use only accounts that are your own.

### Settings of an account

`baton set` decides how an account takes part in switching:

```bash
baton set work --group company          # switch only between accounts of the same group
baton set spare --switching reserve     # use it only when the others are used up
baton set shared --max-7d 60            # leave it at 60% of its 7 days
baton set old --switching off           # only query its quota
```

- `--switching` is `auto` by default. A `reserve` account is used when no `auto` account of the group can follow, and left as soon as one can serve for 15 minutes again. An account in use that you set to `off` is left as soon as another one has room. An account that is `off` is never chosen by `baton`.
- `--group` is `default` for a new account; `baton login NAME --group GROUP` puts it into another one from the start. Automatic switching never leaves a group, even when all its accounts are used up.
- `--max-5h` and `--max-7d` are the percentages at which `baton` leaves the account. Without them it leaves the account at 90% of its 5 hours, and at 95% of its 7 days when they begin, rising evenly to 100% at their reset, so that less of the 7 days is left over when they lapse. A percentage that you set holds at all times, and `default` takes it back. An account that was registered before `baton` 0.8.0 has 90 and 95 set; `baton set NAME --max-7d default` lets its limit rise.

Use groups when accounts should not see each other's conversations, such as those of a company and your own. With several groups, `baton enable --group GROUP` says which one to begin with.

`baton switch NAME` may choose any signed-in account, also one that is `reserve` or `off`, or in another group. Open sessions then send their earlier messages with that account, and automatic switching goes on in its group. The account in use cannot change its group; switch to another one first.

Only one group is in use at a time, because all sessions share the default sign-in of Claude Code. A session that is open while you switch to another group moves along. To keep sessions apart completely, run them with a `CLAUDE_CONFIG_DIR` of their own.

### Letting sessions continue

To turn that question off, add this to `~/.claude/settings.json`. Settings of a project do not work for it.

```json
{
  "env": {
    "CLAUDE_CODE_DISABLE_ACCOUNT_DIALOG": "1"
  }
}
```

It applies to sessions started afterwards, so restart the open ones. `baton enable` reminds you when it is missing, but does not change your settings, because the question protects your conversations: once it is off, the earlier messages of a session, including files that Claude read, are sent with the new account, and the administrators of its organization may be able to read them. Leave it on if your accounts should not see each other's work.

You can also answer "Continue, and don't ask again" in the dialog, which covers one pair of accounts in one direction. An organization can forbid continuing its conversations elsewhere; those sessions still stop. In the VS Code extension, some users report that the variable alone is not enough.

After a change to another organization, Claude Code may also say that it cannot use its earlier thinking. The session continues, but uses more tokens for the next responses.

Remote Control stops when the account changes, and it does not show the earlier messages of a session that moved to another account.

## How long the quota lasts

Below the quota, `baton list` shows how fast it is used and how long it lasts:

```text
Forecast at the use of the last 1, 3 and 5 hours:
                         USE/H          5H LASTS       7D LASTS
   NAME              1H    3H    5H    1H  3H  5H     1H   3H   5H
*  main             9.5  12.2   7.3    ok  ok  ok    17h  13h  22h
   second           0.0   8.2  16.2    ok  ok  ok     ok  23h  11h
   group default    9.5  20.3  23.5    ok  ok  ok    36h  18h  16h
```

`USE/H` is the mean use of the 5-hour quota in percentage points an hour, over the last 1, 3 and 5 hours. `5H LASTS` and `7D LASTS` say what happens if that use goes on: the time until the 5-hour or the 7-day quota is used up and its reset must be waited for, or `ok` when it lasts until it has reset. A `-` means that the queries do not tell the use of those hours, because they cover less than three quarters of them. That is so right after an account was added, and after the daemon or the computer was off: two queries that lie further apart than a quarter of the hours do not count at their beginning. An account with nothing but `-` is left out.

The use of an account is what its own queries show, so use on other machines counts too. An account that is signed in is used up at [its limits](#settings-of-an-account), one with a token when nothing is left. The queries report whole percentages, and the 7-day one changes too slowly to show the use of an hour. So `baton` takes the use of the 7 days from that of the 5 hours, and from what a point of the 5 hours has cost the account in the last 7 days. Until an account has used 40 points, the cost is that of all accounts together, and 0.165 until they have used 40.

`baton` plays the use forward. The 7-day quota is used only while the 5-hour quota has room, so the waits for the 5 hours are part of how long the 7 days last, and after a reset the next window begins with the first use.

While switching is on, the last line is for the group: the accounts that `baton` may switch to and the one in use. An account whose queries have failed for 20 minutes is not one of them. Their use is added up, together with what your sessions used of any other account, and they are used one after the other, first the one whose quota resets first. `5H LASTS` is the time until none of them has room and the first to have some again waits for its 5 hours, `7D LASTS` the same for the 7 days, or `ok` when that does not happen before each of them has reset once. When the group runs out, `baton list` says so below the table, for the forecast that runs out first. This is the line to watch for work that must not stop: an account that runs out is replaced by another, a group that runs out is not. While the use of one of its accounts is not known, the line shows `-`, unless the group runs out even without that use. The line treats a percentage point of one account like one of another, so it fits accounts of the same plan.

## Commands

| Command | What it does |
|---|---|
| `baton daemon` | Queries all accounts on a schedule |
| `baton login NAME` | Signs in with the browser; registers the account if it is new, otherwise renews its sign-in |
| `baton add NAME` | Verifies a token and registers the account |
| `baton set NAME` | Decides how an account takes part in switching |
| `baton enable` | Turns automatic switching on |
| `baton disable` | Turns it off and restores the original sign-in |
| `baton switch [NAME]` | Switches now, to the best account when no name is given |
| `baton service install` | Installs the daemon as a service and starts it, or updates an installed one |
| `baton service start` | Starts the installed service with the options it was installed with |
| `baton service stop` | Stops the service; it starts again at the next login unless it is disabled |
| `baton service enable` | Makes the service start at every login, as it does after installation |
| `baton service disable` | Keeps the service from starting at login |
| `baton service status` | Shows whether the service is installed, running and started at login |
| `baton service uninstall` | Stops the service and removes it |
| `baton list` | Shows the quota of all accounts and [how long it lasts](#how-long-the-quota-lasts) |
| `baton show NAME` | Shows one account in detail, with its last error |
| `baton refresh [NAME]` | Queries now, without the daemon |
| `baton set-token NAME` | Verifies and replaces a token; also changes a browser sign-in to a token |
| `baton remove NAME` | Removes an account, and signs it out if it used the browser |

Every command accepts `--json`:

| Command | Standard output |
|---|---|
| `list`, `enable`, `disable`, `switch`, `refresh` without a name | `{"daemon_running": ..., "switching": ..., "group": ..., "accounts": [...]}` |
| `login`, `add`, `set-token`, `set`, `show`, `refresh NAME` | One account; `login` writes its prompts to standard error |
| `service ...` | `{"installed": ..., "enabled": ..., "running": ..., "file": "..."}` |
| `remove` | `{"removed": "NAME"}` |
| `version` | `{"version": "..."}` |
| `daemon` | Nothing; the log goes to standard error, one JSON object per line |

Only `list` adds a `forecast` to every account, and one to the listing for the group, which is `null` while switching is off. It holds one entry for each of the last 1, 3 and 5 hours: `{"hours": 1, "five_hour": {"per_hour": ..., "runs_out_at": ...}, "seven_day": {...}}`. `runs_out_at` is `null` when the quota lasts until it has reset, and a window is `null` when the queries do not tell it.

A failed command exits with status 1, and with `--json` it writes `{"error": "..."}` to standard error. When `refresh` cannot query some accounts, standard output still has the full result, and the `status` and `error` of each account give the reason. A command line that cannot be parsed exits with status 2, and its error is always plain text.

Some options can also be set through environment variables: `BATON_HOME`, `BATON_CLAUDE` and `BATON_TIMEOUT`.

## How the quota is read

Each query runs `claude -p` once with the account's token or sign-in and reads the 5-hour and 7-day windows from the `rate_limit_event` in the output. Every query is a real model request that uses a little quota, so `baton` queries an account only as often as its use asks for: about once for every 5 percentage points of its 5-hour quota, but at least every 10 minutes and at most once a minute. It goes by the fastest use that the queries of the last 20 minutes show, on whatever machine it was, so it speeds up with the first query that shows more use and slows down 20 minutes after the use has ended. While it does not know the use, as after an account was added or the computer slept, it queries every 5 minutes or more often, and an account that is used up every 5 minutes. The account in use and those that could follow it may be queried more often, as described under [Automatic account switching](#automatic-account-switching). `baton` keeps the results of the last 8 days to work out how fast the accounts are used and how much each was used in the last 7 days.

When a query fails, `baton` keeps the last known quota and retries after 5 minutes, or sooner if its next query would have come sooner, then doubles the wait each time up to 30 minutes, but does not wait longer than the failures have lasted. After a success the normal schedule applies again. A query during which the computer slept counts as failed, because it does not tell whether the quota was read before or after. An account whose token or sign-in is no longer valid is not queried on schedule until you replace the token, sign in again or `refresh` it successfully. Once a window has passed its reset time, the old percentage is no longer shown, and `used_percentage` is `null` in JSON.

Weekly quotas per model are not available. For accounts with a token, the email address, plan and expiry are not available either: you choose the name, `baton` cannot check which account it belongs to, and the expiry shown is an estimate of one year after the token was entered.

## Data and security

Data is kept in `~/.baton`, which only you can access. Tokens are encrypted in `baton.db`, and the encryption key is in the file `key` in the same directory. A leaked database alone does not reveal the tokens, but anyone who can read the whole directory can decrypt them. Back up both files together: without `key` you have to register the accounts again.

Credentials from `baton login` are kept where Claude Code keeps its own. On macOS that is the Keychain, with one item per account whose name starts with `Claude Code-credentials-`. On Linux it is `~/.baton/accounts/<directory>/config/.credentials.json`, in plain text and readable only by you. While switching is enabled, the credentials of the account in use move to Claude Code's default location, and your original sign-in is stored separately. `baton` does not read or write any other Keychain item.

Credentials are looked up by directory path, so do not move or rename `~/.baton` after registering accounts. Do not let other programs use the account directories, because they could invalidate each other's sign-ins.

Anthropic's terms do not allow developers to collect or store Claude.ai credentials. Assess the risk to your accounts before using `baton`.

## Running as a service

```bash
baton service install      # install and start now, then start at every login
baton service status       # show its state
baton service stop         # stop now
baton service start        # start again with the same options
baton service disable      # do not start at login
baton service enable       # start at login again
baton service uninstall    # stop and remove
```

`stop` and `start` act now, `enable` and `disable` on the next login: a stopped service that is enabled comes back when you log in, and a disabled one that is running keeps running. They are separate from `baton enable` and `baton disable`, which turn account switching on and off.

While the service is stopped, quotas are not queried and accounts are not switched. Claude Code keeps using the account that was chosen last; `baton disable` restores the original sign-in.

On macOS this is a launchd user agent that logs to `~/.baton/daemon.log`, with errors at startup in `~/.baton/daemon-errors.log`. The log is rotated at 5 MB and three old files are kept, so the logs never take more than about 21 MB. On Linux it is a systemd user service: read its log with `journalctl --user -u baton`, whose size the journal limits, and run `loginctl enable-linger` if it should keep running after you log out.

The service remembers the paths of `baton` and `claude`, options such as `--timeout`, and the proxy settings from the time of installation. Run `baton service install` again after moving a program or changing the proxy or an option; options you do not give stay as they were, and a disabled service stays disabled. Do the same after rebuilding or upgrading `baton`, because the running service keeps the old version until then. The option `--interval` of earlier versions and its variable `BATON_INTERVAL` are deprecated and do nothing; install the service again to remove it from there, because a later version will not start with it. Stop a `baton daemon` that runs in the foreground before installing the service.

The service runs the `baton` that installed it, from where that file is. Install the program to its final place first.

## Development

`make check` runs the checks that CI runs on Linux and macOS, each on x86-64 and arm64. Pushing a tag such as `v0.1.0` runs them again, builds the program for the four platforms and publishes a GitHub release.

## License

[MIT](LICENSE)
