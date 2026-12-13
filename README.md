# Gremlin-maxxing

![gremlin-maxxing cover with a gremlin at a retro terminal beside a calendar and usage meter](docs/assets/gremlin-cover.png)

**Give your coding agent office hours.**

Gremlin runs [Claude Code](https://claude.com/claude-code) or [Codex](https://github.com/openai/codex) during the time you set aside on your calendar. Put a task and a share of your weekly or five-hour usage in an event. When the slot opens, Gremlin starts the work and saves a run log for you to review.

[Quick start](#quick-start) · [How it works](#how-it-works) · [Calendars](#calendars) · [Configuration](#configuration) · [Reset and uninstall](#reset-and-uninstall)

## Quick start

### 1. Start with `gremlin init`

Install Claude Code or Codex and make sure it’s on your `PATH`. With Go 1.23 or later installed, run these commands from the Gremlin checkout.

```sh
go install ./cmd/gremlin
gremlin init
```

Choose `claude` or `codex` and press Enter when Gremlin offers guided setup. Sign in if prompted, using an account that reports usage. The agent will walk you through choosing a calendar, a project folder, and a usage budget. Once your settings are saved, run `gremlin login` to authorize or verify calendar access. [Calendar provider setup](#calendars)

### 2. Give tonight’s Gremlin a job

Create an event titled **gremlin** for a time when your machine will be on and you can spare some agent usage. Use the following description and replace the example path with an existing project folder.

```text
Fix the flaky parser test. Run the parser tests and report back.

agent: codex
budget: 5%
budget_window: weekly
dir: ~/code/my-project
```

### 3. Preview the plan and go live

```sh
gremlin slots              # preview upcoming slots, tasks and budgets
gremlin tick --dry-run     # preview what would start in an active slot
```

Here’s what the slot preview looks like.

```text
Sat 12 Dec 20:00-22:00  gremlin
    budget 5% of the weekly limit, agent codex
    task: Fix the flaky parser test. Run the parser tests and report back.
    folder: ~/code/my-project
```

When you’re ready, use `gremlin daemon` to watch Gremlin poll in the foreground, or `gremlin schedule install` to set up background polling via cron or launchd. After the run, check `gremlin history` for the agent’s summary and log path.

## How it works

![Gremlin checks a highlighted calendar slot, runs tasks at a terminal, and saves a run log](docs/assets/how-it-works.png)

1. **Check the calendar.** Gremlin looks for an active slot every 15 minutes by default and checks who organized it.
2. **Run tasks.** The event task goes first. If the slot still has time and budget, Gremlin picks from your saved tasks.
3. **Save a run log.** After each task, Gremlin appends its status, usage, and summary to the slot’s calendar description. Use `gremlin history` to find the full local output.

A task already running can finish after the slot ends. Set `stop_at_slot_end = true` to stop it at the end of the slot.

### Run overlapping slots

Gremlin works through one calendar slot at a time by default. Set `max_parallel_slots` to let one instance work on overlapping slots.

```sh
gremlin config set max_parallel_slots 2
```

Create two overlapping events and set `agent:` and `dir:` on each. Gremlin can start the second event at the next calendar check while the first is still running. Each event has its own budget and run history. If both tasks edit the same repo, use separate Git worktrees. Runs that use the same AI account can both count the account’s usage during the overlap.

### What goes in an event

The title or description must contain `gremlin`, case-insensitively. The rest of the description is the prompt, with optional directives on their own lines.

| Directive | What it changes |
| --- | --- |
| `budget: 5%` | Usage budget for the entire slot. The default is `default_budget_percent`. |
| `budget_window: 5h` | Measure the budget against the five-hour limit. Use `weekly` for the weekly limit. Omit the directive to use the configured window. |
| `agent: codex` | Agent for the slot. Choose `claude` or `codex`. |
| `dir: ~/code/my-project` | Working directory. Aliases include `workdir:`, `cwd:` and `folder:`. |
| `model: opus` | Model for the slot’s agent. This example is for Claude Code. |

A title like `gremlin: update the changelog` supplies a task when the description has none. If the event just says `gremlin`, Gremlin picks from your saved tasks. Recurring events get a fresh slot and budget for each occurrence.

Gremlin runs work from events you organize or from addresses you explicitly trust. Invitations from other organizers appear as ignored in `gremlin slots`. For CalDAV and ICS, set `calendar.email` so Gremlin can recognize your events. Those providers also accept personal events with no organizer listed.

```sh
gremlin config set trusted_organizers '["me@work.example.com"]'
```

### Give the Gremlin a backlog

Save the small jobs you’d happily hand off again. Gremlin picks from this list at random once the calendar task finishes and the slot still has time and budget.

```sh
gremlin task add --dir ~/code/my-project "Check the examples against the CLI help and fix any drift."
gremlin task add                         # opens your editor for a longer prompt
gremlin task list                        # find the saved task ID
gremlin task run YOUR_TASK_ID --budget 1 # try a real run outside the calendar
```

A saved task can override the agent or model with `--agent` and `--model`. Its working directory takes precedence over the slot directory and the configured default. Gremlin runs each saved task once per slot by default. Enable `repeat_tasks` to let it repeat tasks after it has tried them all. Use `gremlin task show <id>` to read a prompt and `gremlin task rm <id>` to remove it.

### What a 5% budget means

A 5% budget gives the slot **five percentage points of usage in the selected window**, shared across its tasks. Weekly is the default. Choose `budget_window: 5h` for one event, or change the default with `gremlin config set budget_window 5h`. An occurrence keeps its original window once it starts so recorded usage stays in the same unit.

![Gremlin starts at 42% weekly usage, keeps working at 45% with three points spent, and stops at 47% with five points spent](docs/assets/budget-example.png)

In this weekly example, if your account starts at 42%, a reading of 45% means the slot has used three points. When Gremlin sees 47%, it stops the task if it’s still running and records `budget_spent`. The same math applies to five-hour usage. If the selected limit is unavailable, Gremlin cannot start a metered run.

- **Claude Code** reports usage in its event stream. Gremlin may make a small Haiku request for a starting reading. `gremlin usage` also makes a small request for Claude.
- **Codex** reports usage through `codex app-server`. Gremlin polls every 60 seconds by default. Reading the counters uses no model tokens.
- **Usage is account-wide.** Work you do on the same account during the slot can count against its budget. Rounded readings and polling delays can let actual usage overshoot before Gremlin sees it.

Set `weekly_ceiling_percent` to reserve some usage for yourself. For example, with a ceiling of 80%, Gremlin only starts a task in a calendar slot when it can verify that weekly usage is below 80%.

## Calendars

| Provider | Use it with | Connection |
| --- | --- | --- |
| `google` | Google Calendar | Desktop OAuth client |
| `microsoft` | Outlook.com and Microsoft 365 | Device code |
| `caldav` | iCloud, Fastmail, Nextcloud and other CalDAV servers | Username and password |
| `ics` | Published feeds or local `.ics` files | Feed URL or file path |

### Run logs in event descriptions

Gremlin appends a run log to each writable Google Calendar, Microsoft, or CalDAV slot. It keeps the original description and updates only the occurrence that ran. Each entry includes the run time, status, budget spent, agent summary, and local log filename. The full agent output stays on the machine.

If you previously connected Google Calendar or Microsoft with read-only access, run `gremlin login` again to grant event write access. Failed updates stay queued for the next calendar check. ICS feeds and files remain read-only inputs, with run logs saved locally.

Anyone who can read an event can see its run log. Calendar providers may send updates for shared events. To keep logs local for all slots, run `gremlin config set calendar.write_run_log false`. [Google Calendar event updates](https://developers.google.com/workspace/calendar/api/v3/reference/events/patch) · [Microsoft Graph event updates](https://learn.microsoft.com/en-us/graph/api/event-update?view=graph-rest-1.0)

<details>
<summary>Google Calendar setup</summary>

1. In Google Cloud, enable the Calendar API and create a **Desktop app** OAuth client. For an external app in testing, add your Google account as a test user. [Google Calendar API setup guide](https://developers.google.com/workspace/calendar/api/quickstart/go)
2. Run `gremlin init --manual`, choose `google` and enter the client ID and secret. Run `gremlin login` to authorize calendar access.
3. For a different calendar, set `calendar.calendar` to its Calendar ID. On a machine without a browser, use `gremlin login --manual` and paste the full redirect URL when prompted.

Google’s external OAuth apps in Testing receive calendar refresh tokens that expire after seven days. [Google OAuth token expiration](https://developers.google.com/identity/protocols/oauth2#expiration)

</details>

<details>
<summary>Outlook and Microsoft 365 setup</summary>

1. Register an app in Microsoft Entra. Select an audience that includes your account type and enable **Allow public client flows** under Authentication. [Microsoft device-code registration walkthrough](https://learn.microsoft.com/en-us/graph/tutorials/dotnet)
2. Add the delegated Microsoft Graph permission **Calendars.ReadWrite** to save run logs in the calendar. If `calendar.write_run_log` is disabled, grant **Calendars.Read**. [Microsoft Graph event permissions](https://learn.microsoft.com/en-us/graph/api/event-update?view=graph-rest-1.0)
3. Run `gremlin init --manual`, choose `microsoft` and enter the application’s client ID. Run `gremlin login` and follow the device-code instructions.

The default tenant is `common`. Use `consumers` for personal Microsoft accounts, `organizations` for work or school accounts, or enter a tenant ID.

</details>

<details>
<summary>CalDAV setup</summary>

Run `gremlin init --manual` and enter your server URL, username and password. Use an app password if your provider offers one. Example server addresses include `https://caldav.icloud.com/` and `https://caldav.fastmail.com/dav/`.

Set `calendar.email` to the address you use to organize events. Use `calendar.calendar` to select one calendar by name or URL. Gremlin can read the password from `calendar.password_command`, `calendar.password_env` or `calendar.password`.

</details>

<details>
<summary>ICS feed setup</summary>

Give Gremlin a private feed URL or a local `.ics` file. Google Calendar calls its private feed the *Secret address in iCal format*. For an Outlook published feed, choose a detail level that includes event descriptions.

Keep private URLs private. Some feeds refresh with a delay, so a new event may take time to show up. Set `calendar.email` to your organizer address.

ICS supports IANA time zones such as `Europe/Paris` and overrides for individual recurring events. Feeds with custom embedded time zones or overrides that apply to a range of occurrences are unsupported.

</details>

## Running and reviewing

| I want to… | Command |
| --- | --- |
| Check today’s and upcoming slots | `gremlin slots --days 7` |
| See what would start right now | `gremlin tick --dry-run` |
| Check calendar slots in the foreground | `gremlin daemon` |
| Install or manage the background schedule | `gremlin schedule install`, `status` or `uninstall` |
| See whether a slot is being worked on | `gremlin status` |
| Read the last five runs | `gremlin history -n 5` |
| Check five-hour usage | `gremlin usage --agent codex --window 5h` |
| Run a saved task with a five-hour budget | `gremlin task run YOUR_TASK_ID --budget 1 --budget-window 5h` |

The background scheduler uses cron or macOS launchd. Use the foreground daemon on Windows or for polling intervals of 60 minutes or longer on cron-based systems. If you are upgrading from an older binary, reinstall your schedule so it points to the current executable. Existing config, tasks and calendar tokens retain their formats and paths.

Gremlin supplies an unattended prompt and uses Claude Code’s `auto` permission mode or Codex’s `workspace-write` sandbox by default. Agent permissions still control what the process can do. Keep a reviewable Git diff and use `gremlin history` to find each run’s status, summary and full output.

<details>
<summary>Run status reference</summary>

| Status | Meaning |
| --- | --- |
| `done` | The agent finished successfully. |
| `failed` | The agent reported an error. A slot stops after two consecutive failures or timeouts. |
| `budget_spent` | The running task reached its usage budget. |
| `slot_ended` | The task could not start before the slot ended, or Gremlin stopped it because `stop_at_slot_end` was enabled. |
| `timed_out` | The task reached `max_task_minutes`. |
| `limit_reached` | The account hit a usage limit. The slot waits before trying again. |
| `unmetered` | Gremlin could not measure usage and stopped the slot. |
| `start_failed` | The agent process could not start. |
| `interrupted` | The running task was interrupted. |

</details>

## Configuration

### Setup commands

Use `gremlin init --manual` to enter settings in the terminal wizard. To open guided setup with a specific agent, run `gremlin connect codex` or `gremlin connect claude`. Add `--login-only` to sign in and return to your shell.

For Codex on a remote machine, run `gremlin connect codex --device-auth` after enabling device code login in your ChatGPT security settings. [Codex device code sign-in](https://learn.chatgpt.com/docs/auth#login-on-headless-devices)

### View or change settings

```sh
gremlin config path
gremlin config show
gremlin config set budget_window 5h
gremlin config set weekly_ceiling_percent 80
gremlin config set stop_at_slot_end true
```

<details>
<summary>Settings, defaults and local files</summary>

| Setting | Default | What it controls |
| --- | --- | --- |
| `agent` | `claude` | Default agent |
| `keyword` | `gremlin` | Text that marks an event as a slot |
| `default_budget_percent` | `5.0` | Default usage budget per slot |
| `budget_window` | `weekly` | Default usage window for budgets, `weekly` or `5h` |
| `min_task_budget_percent` | `1.0` | Minimum remaining usage to start another task, bounded by the slot’s starting budget |
| `weekly_ceiling_percent` | `100.0` | Account-usage threshold for starting work in a slot |
| `workdir` | `~` | Fallback working directory |
| `poll_interval_minutes` | `15` | Calendar polling interval |
| `max_parallel_slots` | `1` | Maximum number of calendar slots Gremlin works on at once |
| `usage_poll_seconds` | `60` | Codex usage polling interval |
| `max_task_minutes` | `180` | Maximum task duration |
| `stop_at_slot_end` | `false` | Stop a running task when the slot ends |
| `repeat_tasks` | `false` | Reuse saved tasks after trying them all |
| `trusted_organizers` | `[]` | Extra organizer addresses allowed to supply work |
| `calendar.*` | Provider-specific | Calendar settings |
| `calendar.write_run_log` | `true` | Append completed runs to writable calendar event descriptions |
| `agents.claude.*`, `agents.codex.*` | Agent-specific | Executable `command`, `model` and `args` |

Gremlin keeps `config.toml`, `tasks.toml` and calendar `tokens/` in `~/.config/gremlin/` by default. Slot progress, `history.jsonl`, `runs/` and scheduler output in `tick.log` go in `~/.local/state/gremlin/`. Set `GREMLIN_HOME` to put the configuration and `state/` under one directory.

Agent commands receive `GREMLIN=1` and `GREMLIN_TASK`. Calendar runs also receive `GREMLIN_SLOT` and `GREMLIN_SLOT_END`.

</details>

## Reset and uninstall

Run `gremlin reset` or `gremlin config reset` to move your current settings to a backup beside `config.toml`. Run `gremlin init` to set up Gremlin again.

Run `gremlin uninstall` to remove the background schedule and uninstall Gremlin while keeping your local data. Add `--purge` to delete settings and their backups, saved tasks, cached calendar credentials, and run state and logs. Use `--yes` to confirm from a script. Stop a foreground `gremlin daemon` before uninstalling.

For an npm installation, follow the `npm uninstall` command Gremlin prints. On Windows, delete the standalone executable after Gremlin exits and remove any task you added to Windows Task Scheduler.

## Development

The CLI entry point is in [cmd/gremlin](cmd/gremlin/). The implementation and tests live in [internal/gremlin](internal/gremlin/).

If `gremlin` is unavailable after `go install`, add your Go binary directory to `PATH` or build directly with `go build -o gremlin ./cmd/gremlin` and run `./gremlin init`. On Windows, build with `-o gremlin.exe` and run `.\gremlin.exe init`.

```sh
go test ./...
go vet ./...
```

[Apache 2.0](LICENSE)
