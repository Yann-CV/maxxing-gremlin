package gremlin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Run executes the Gremlin CLI with the process arguments.
func Run(ctx context.Context) error {
	return rootCommand().ExecuteContext(ctx)
}

type commandFunc func(*cobra.Command, []string) error

func command(use, description string, args cobra.PositionalArgs, run commandFunc) *cobra.Command {
	return &cobra.Command{Use: use, Short: description, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
		view := newTerminalView(cmd.OutOrStdout())
		cmd.SetContext(context.WithValue(cmd.Context(), terminalKey{}, view))
		return run(cmd, args)
	}}
}
func noArgs(use, description string, run func(*cobra.Command) error) *cobra.Command {
	return command(use, description, cobra.NoArgs, func(cmd *cobra.Command, _ []string) error { return run(cmd) })
}
func rootCommand() *cobra.Command {
	root := &cobra.Command{Use: "gremlin", Short: "Run Claude Code or Codex during calendar slots, within a weekly or 5-hour usage budget.", SilenceErrors: true, SilenceUsage: true, Version: version}
	root.SetVersionTemplate("gremlin, version {{.Version}}\n")
	installTerminalHelp(root)
	var manualSetup bool
	initCmd := noArgs("init", "Set up Gremlin with an agent or the terminal wizard", func(cmd *cobra.Command) error { return setup(cmd, manualSetup) })
	initCmd.Flags().BoolVar(&manualSetup, "manual", false, "Use the terminal wizard")
	root.AddCommand(
		initCmd, connectCommand(),
		noArgs("status", "Show the configuration and current runner status", statusCommand),
		noArgs("daemon", "Poll the calendar in the foreground", daemonCommand),
		configCommand(), taskCommand(), scheduleCommand(), resetCommand(), uninstallCommand(),
	)
	manual := false
	login := noArgs("login", "Sign in and verify calendar access", func(cmd *cobra.Command) error {
		c, err := loadConfig(true)
		if err != nil {
			return err
		}
		view := terminalOutput(cmd.Context())
		view.banner("Calendar access", "Sign in if needed and verify the next seven days of events.")
		switch c.Calendar.Provider {
		case "google":
			if err := googleLogin(cmd.Context(), c.Calendar, manual); err != nil {
				return err
			}
			view.notice(successMark, "Signed in to Google Calendar.")
		case "microsoft":
			if err := microsoftLogin(cmd.Context(), c.Calendar); err != nil {
				return err
			}
			view.notice(successMark, "Signed in to Microsoft.")
		}
		now := time.Now()
		events, err := calendarEvents(cmd.Context(), c.Calendar, now, now.AddDate(0, 0, 7))
		if err != nil {
			return err
		}
		matches := 0
		for _, event := range events {
			if event.matches(c.Keyword) {
				matches++
			}
		}
		view.notice(successMark, "Calendar read: %d events in the next 7 days, %d of them mention '%s'.", len(events), matches, c.Keyword)
		return nil
	})
	login.Flags().BoolVar(&manual, "manual", false, "Paste the Google sign-in callback address")
	days := 7
	slots := noArgs("slots", "Show upcoming calendar slots", func(cmd *cobra.Command) error { return showSlots(cmd.Context(), days) })
	slots.Flags().IntVar(&days, "days", 7, "Days to look ahead")
	var agent, windowFlag string
	usage := noArgs("usage", "Show current usage for a limit window", func(cmd *cobra.Command) error {
		c, err := loadConfig(false)
		if err != nil {
			return err
		}
		name := fallback(agent, c.Agent)
		if !validAgent(name) {
			return errors.New("agent must be one of claude, codex")
		}
		window := c.BudgetWindow
		if cmd.Flags().Changed("window") {
			window, err = parseUsageWindow(windowFlag)
			if err != nil {
				return err
			}
		}
		view := terminalOutput(cmd.Context())
		view.banner("Usage meter", fmt.Sprintf("%s · %s limit", name, window.label()))
		if name == "claude" {
			view.notice(noteMark, "Asking Claude Code (it reports usage after a request: sending a tiny one)...")
		}
		usage, err := probe(cmd.Context(), name, c.Agents[name])
		if err != nil {
			return fmt.Errorf("could not read %s's %s usage: %w", name, window.label(), err)
		}
		reading := usage.reading(window)
		if reading == nil || reading.Percent == nil {
			return fmt.Errorf("could not read %s's %s usage", name, window.label())
		}
		message := fmt.Sprintf("%s: %g%% of the %s limit used", name, *reading.Percent, window.label())
		if reading.Resets != 0 {
			message += ", resets " + time.Unix(int64(reading.Resets), 0).Local().Format("Mon 02 Jan 15:04")
		}
		view.notice(noteMark, "%s", message)
		if view.interactive() {
			view.meter(*reading.Percent)
		}
		if usage.rejected {
			view.notice(warningMark, "%s is out of usage right now.", name)
		}
		return nil
	})
	usage.Flags().StringVar(&agent, "agent", "", "Agent to ask (defaults to the configured agent)")
	usage.Flags().StringVar(&windowFlag, "window", "", "Usage window (weekly or 5h, defaults to the configured budget window)")
	dry := false
	tickCmd := noArgs("tick", "Check for an active slot and work through it", func(cmd *cobra.Command) error {
		c, err := loadConfig(true)
		if err != nil {
			return err
		}
		view := terminalOutput(cmd.Context())
		if dry {
			view.banner("Slot preview", "Check the active calendar slot and see what would run.")
		} else {
			view.banner("Slot check", "Check the calendar for work to run now.")
		}
		return tick(cmd.Context(), c, dry)
	})
	tickCmd.Flags().BoolVar(&dry, "dry-run", false, "Show what would run")
	count := 15
	history := noArgs("history", "Show recent task runs", func(cmd *cobra.Command) error { return showHistory(cmd.Context(), count) })
	history.Flags().IntVarP(&count, "count", "n", 15, "Number of runs to show (0 shows all)")
	root.AddCommand(login, slots, usage, tickCmd, history)
	return root
}

func configCommand() *cobra.Command {
	group := &cobra.Command{Use: "config", Short: "Read or change settings"}
	group.AddCommand(
		resetCommand(),
		noArgs("path", "Print the config file path", func(cmd *cobra.Command) error {
			fmt.Fprintln(cmd.OutOrStdout(), configPath())
			return nil
		}),
		noArgs("show", "Show settings with secrets hidden", func(cmd *cobra.Command) error {
			data, err := configData(false)
			if err != nil {
				return err
			}
			if _, err := decodeConfig(data); err != nil {
				return err
			}
			calendar := data["calendar"].(map[string]any)
			for _, key := range []string{"password", "client_secret"} {
				if calendar[key] != "" {
					calendar[key] = "********"
				}
			}
			body, err := toml.Marshal(data)
			if err != nil {
				return err
			}
			view := terminalOutput(cmd.Context())
			if !view.interactive() {
				fmt.Fprint(view.out, string(body))
				return nil
			}
			view.banner("Gremlin settings", "Effective configuration with the calendar password and client secret hidden.")
			for _, line := range strings.Split(strings.TrimSuffix(string(body), "\n"), "\n") {
				line = terminalText(line)
				key, value, setting := strings.Cut(line, " = ")
				switch {
				case strings.HasPrefix(line, "["):
					fmt.Fprintln(view.out, "  "+view.paint("1;"+violet, line))
				case setting:
					fmt.Fprintln(view.out, "  "+view.paint(mint, key)+view.paint(dim, " = ")+value)
				default:
					fmt.Fprintln(view.out, line)
				}
			}
			return nil
		}),
		command("set KEY VALUE", "Set a value using its dotted key", cobra.ExactArgs(2), func(cmd *cobra.Command, args []string) error {
			lockFile, err := lock(configLockPath())
			if err != nil {
				return err
			}
			if lockFile == nil {
				return errors.New("another gremlin command is updating the config")
			}
			defer lockFile.Close()
			data, err := configData(false)
			if err != nil {
				return err
			}
			node := data
			parts := strings.Split(args[0], ".")
			key := parts[len(parts)-1]
			for _, p := range parts[:len(parts)-1] {
				next, ok := node[p].(map[string]any)
				if !ok {
					return fmt.Errorf("unknown setting '%s'", args[0])
				}
				node = next
			}
			old, ok := node[key]
			if !ok {
				return fmt.Errorf("unknown setting '%s'", args[0])
			}
			if _, ok := old.(map[string]any); ok {
				return fmt.Errorf("unknown setting '%s'", args[0])
			}
			var value any = args[1]
			if _, ok := old.(string); !ok {
				parsed := map[string]any{}
				if err := toml.Unmarshal([]byte("value = "+args[1]), &parsed); err != nil || len(parsed) != 1 {
					return fmt.Errorf("invalid value for %s", args[0])
				}
				value = parsed["value"]
			}
			if err := mergeSettings(node, map[string]any{key: value}, strings.TrimSuffix(args[0], key)); err != nil {
				return err
			}
			if _, err := decodeConfig(data); err != nil {
				return err
			}
			if err := saveTOML(configPath(), data); err != nil {
				return err
			}
			view := terminalOutput(cmd.Context())
			view.banner("Settings updated", "")
			view.notice(successMark, "Set %s.", args[0])
			return nil
		}),
	)
	return group
}

func taskCommand() *cobra.Command {
	group := &cobra.Command{Use: "task", Short: "Manage standard tasks"}
	var workdir, agent, model string
	add := command("add [PROMPT ...]", "Add a task or open your editor", cobra.ArbitraryArgs, func(cmd *cobra.Command, args []string) error {
		view := terminalOutput(cmd.Context())
		text := strings.TrimSpace(strings.Join(args, " "))
		if text == "" {
			var err error
			text, err = editTask(cmd.Context())
			if err != nil {
				return err
			}
		}
		if text == "" {
			return errors.New("the task is empty")
		}
		if agent != "" && !validAgent(agent) {
			return errors.New("agent must be one of claude, codex")
		}
		view.banner("Add a task", "")
		dir := workdir
		if dir != "" {
			var err error
			dir, err = filepath.Abs(expandHome(dir))
			if err != nil {
				return err
			}
			if !isDir(dir) {
				view.notice(warningMark, "Note: %s does not exist yet.", dir)
			}
		}
		file, err := lock(taskLockPath())
		if err != nil {
			return err
		}
		if file == nil {
			return errors.New("another gremlin command is updating tasks")
		}
		defer file.Close()
		list, err := loadTasks()
		if err != nil {
			return err
		}
		id, err := list.newID()
		if err != nil {
			return err
		}
		list.Tasks = append(list.Tasks, task{ID: id, Prompt: text, Workdir: dir, Agent: agent, Model: model})
		if err := saveTOML(taskPath(), list); err != nil {
			return err
		}
		view.notice(successMark, "Added task %s.", id)
		return nil
	})
	add.Flags().StringVar(&workdir, "dir", "", "Working directory")
	add.Flags().StringVar(&agent, "agent", "", "Claude or Codex")
	add.Flags().StringVar(&model, "model", "", "Model to use")
	group.AddCommand(add, noArgs("list", "List standard tasks", func(cmd *cobra.Command) error {
		list, err := loadTasks()
		if err != nil {
			return err
		}
		view := terminalOutput(cmd.Context())
		view.banner("Task queue", fmt.Sprintf("%d standard tasks", len(list.Tasks)))
		if len(list.Tasks) == 0 {
			view.notice(noteMark, "No task yet. Add one with: gremlin task add \"...\"")
		}
		for _, task := range list.Tasks {
			var extras []string
			for _, value := range []string{task.Agent, task.Model, task.Workdir} {
				if value != "" {
					extras = append(extras, value)
				}
			}
			preview := firstLine(task.Prompt, 70)
			if view.interactive() {
				view.entry(task.ID, preview)
				if len(extras) > 0 {
					view.field("Details", strings.Join(extras, " · "))
				}
				continue
			}
			if len(extras) > 0 {
				preview += "  [" + strings.Join(extras, ", ") + "]"
			}
			view.print("%s  %s\n", task.ID, preview)
		}
		return nil
	}),
		command("show ID", "Show a task in full", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			list, err := loadTasks()
			if err != nil {
				return err
			}
			i := list.find(args[0])
			if i < 0 {
				return fmt.Errorf("no task '%s'", args[0])
			}
			t := list.Tasks[i]
			view := terminalOutput(cmd.Context())
			view.banner("Task details", "")
			fields := []struct{ Label, Value string }{{"ID", t.ID}, {"Agent", t.Agent}, {"Model", t.Model}, {"Folder", t.Workdir}}
			for _, field := range fields {
				if field.Value != "" {
					if view.interactive() {
						view.field(field.Label, field.Value)
					} else {
						view.print("%-7s %s\n", strings.ToLower(field.Label)+":", field.Value)
					}
				}
			}
			if view.interactive() {
				view.section("Prompt")
				view.print("  %s\n", strings.ReplaceAll(t.Prompt, "\n", "\n  "))
			} else {
				view.print("\n%s\n", t.Prompt)
			}
			return nil
		}),
		command("rm ID", "Remove a task", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
			file, err := lock(taskLockPath())
			if err != nil {
				return err
			}
			if file == nil {
				return errors.New("another gremlin command is updating tasks")
			}
			defer file.Close()
			list, err := loadTasks()
			if err != nil {
				return err
			}
			i := list.find(args[0])
			if i < 0 {
				return fmt.Errorf("no task '%s'", args[0])
			}
			id := list.Tasks[i].ID
			list.Tasks = append(list.Tasks[:i], list.Tasks[i+1:]...)
			if err := saveTOML(taskPath(), list); err != nil {
				return err
			}
			view := terminalOutput(cmd.Context())
			view.banner("Task removed", "")
			view.notice(successMark, "Removed task %s.", id)
			return nil
		}),
	)
	budget := 0.0
	var windowFlag string
	run := command("run ID", "Run a standard task now", cobra.ExactArgs(1), func(cmd *cobra.Command, args []string) error {
		c, err := loadConfig(true)
		if err != nil {
			return err
		}
		list, err := loadTasks()
		if err != nil {
			return err
		}
		i := list.find(args[0])
		if i < 0 {
			return fmt.Errorf("no task '%s'", args[0])
		}
		amount := c.DefaultBudget
		if cmd.Flags().Changed("budget") {
			amount = budget
			if !(amount >= .1 && amount <= 100) {
				return errors.New("budget must be between 0.1 and 100")
			}
		}
		window := c.BudgetWindow
		if cmd.Flags().Changed("budget-window") {
			window, err = parseUsageWindow(windowFlag)
			if err != nil {
				return err
			}
		}
		terminalOutput(cmd.Context()).banner("Manual task run", "")
		return runNow(cmd.Context(), c, list.Tasks[i], amount, window)
	})
	run.Flags().Float64Var(&budget, "budget", 0, "Budget as a percentage of the selected usage limit")
	run.Flags().StringVar(&windowFlag, "budget-window", "", "Budget window (weekly or 5h, defaults to the configured window)")
	group.AddCommand(run)
	return group
}
func editTask(ctx context.Context) (string, error) {
	defaultEditor := "vi"
	if os.PathSeparator == '\\' {
		defaultEditor = "notepad"
	}
	editor, err := splitCommand(fallback(os.Getenv("VISUAL"), os.Getenv("EDITOR"), defaultEditor))
	if err != nil {
		return "", err
	}
	if len(editor) == 0 {
		return "", errors.New("EDITOR is empty")
	}
	file, err := os.CreateTemp("", "gremlin-task-*.txt")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString("\n# Describe the task. Lines starting with # are dropped.\n")
	if err = errors.Join(err, file.Close()); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, editor[0], append(editor[1:], file.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", err
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		return "", err
	}
	var body []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "#") {
			body = append(body, line)
		}
	}
	return strings.TrimSpace(strings.Join(body, "\n")), nil
}

func scheduleCommand() *cobra.Command {
	group := &cobra.Command{Use: "schedule", Short: "Manage the cron or launchd schedule"}
	group.AddCommand(
		noArgs("install", "Install the schedule", func(cmd *cobra.Command) error {
			c, err := loadConfig(true)
			if err != nil {
				return err
			}
			what, err := scheduleChange(true, c.PollMinutes)
			if err != nil {
				return err
			}
			log, _ := filepath.Abs(filepath.Join(stateDir(), "tick.log"))
			view := terminalOutput(cmd.Context())
			if view.interactive() {
				view.banner("Background schedule", "Calendar checks continue when you close this terminal.")
				scheduler := "cron"
				if runtime.GOOS == "darwin" {
					scheduler = "launchd"
				}
				view.notice(successMark, "Installed with %s.", scheduler)
				view.field("Interval", fmt.Sprintf("%d min", c.PollMinutes))
				view.field("Command", "gremlin tick")
				view.field("Log", log)
			} else {
				view.print("Installed %s\nOutput goes to %s\n", what, log)
			}
			return nil
		}),
		noArgs("uninstall", "Remove the schedule", func(cmd *cobra.Command) error {
			what, err := scheduleChange(false, 0)
			if err != nil {
				return err
			}
			view := terminalOutput(cmd.Context())
			view.banner("Background schedule", "")
			if what == "" {
				view.notice(noteMark, "No gremlin schedule was installed.")
			} else {
				view.notice(successMark, "Removed.")
			}
			return nil
		}),
		noArgs("status", "Show whether the schedule is installed", func(cmd *cobra.Command) error {
			view := terminalOutput(cmd.Context())
			view.banner("Background schedule", "Calendar polling managed by your operating system.")
			if status := scheduleStatus(); status != "" {
				if view.interactive() {
					if runtime.GOOS == "darwin" {
						view.notice(successMark, "Installed with launchd.")
						view.field("Job file", status)
					} else {
						view.notice(successMark, "Installed with cron.")
						if fields := strings.Fields(status); len(fields) >= 5 {
							view.field("Schedule", strings.Join(fields[:5], " "))
						}
					}
				} else {
					view.print("Installed: %s\n", status)
				}
			} else {
				view.notice(noteMark, "Not installed.")
				if view.interactive() {
					if runtime.GOOS == "windows" {
						view.field("At log-on", "Run gremlin daemon from Task Scheduler.")
					} else {
						view.field("Install", "gremlin schedule install")
					}
				}
			}
			return nil
		}),
	)
	return group
}
func statusCommand(cmd *cobra.Command) error {
	view := terminalOutput(cmd.Context())
	if _, err := os.Stat(configPath()); errors.Is(err, os.ErrNotExist) {
		view.banner("Runner status", "")
		view.notice(noteMark, "Not set up yet: run gremlin init.")
		return nil
	} else if err != nil {
		return err
	}
	c, err := loadConfig(true)
	if err != nil {
		return err
	}
	list, err := loadTasks()
	if err != nil {
		return err
	}
	file, err := lock(runnerLockPath())
	if err != nil {
		return err
	}
	running := "yes, a slot is being worked on"
	if file != nil {
		running = "no"
		_ = file.Close()
	}
	scheduled := "not installed"
	if scheduleStatus() != "" {
		scheduled = "installed"
	}
	fields := []struct{ label, value string }{
		{"Config", configPath()},
		{"Calendar", fallback(c.Calendar.Provider, "not set")},
		{"Agent", c.Agent},
		{"Budget", fmt.Sprintf("%g%% of the %s limit per slot by default", c.DefaultBudget, c.BudgetWindow.label())},
		{"Tasks", fmt.Sprintf("%d standard tasks", len(list.Tasks))},
		{"Schedule", scheduled},
		{"Running", running},
	}
	view.banner("Runner status", "")
	for _, field := range fields {
		if view.interactive() {
			view.field(field.label, field.value)
		} else {
			view.print("%-10s %s\n", field.label+":", field.value)
		}
	}
	return nil
}
func showSlots(ctx context.Context, days int) error {
	if days < 1 {
		return errors.New("days must be at least 1")
	}
	c, err := loadConfig(true)
	if err != nil {
		return err
	}
	now := time.Now()
	events, err := calendarEvents(ctx, c.Calendar, now, now.AddDate(0, 0, days))
	if err != nil {
		return err
	}
	saved, err := loadState()
	if err != nil {
		return err
	}
	view := terminalOutput(ctx)
	view.banner("Calendar slots", fmt.Sprintf("Looking ahead %d days.", days))
	matched := false
	for _, trusted := range []bool{true, false} {
		for _, s := range events {
			if !s.matches(c.Keyword) || s.trusted(c) != trusted {
				continue
			}
			matched = true
			start, end := s.Start.Local(), s.End.Local()
			when := start.Format("Mon 02 Jan 15:04") + "-" + end.Format("15:04")
			if start.YearDay() != end.YearDay() || start.Year() != end.Year() {
				when = start.Format("Mon 02 Jan 15:04") + " - " + end.Format("Mon 02 Jan 15:04")
			}
			if !trusted {
				organizer := fallback(s.Organizer, "someone else")
				if view.interactive() {
					view.entry(when, s.Title)
					view.notice(warningMark, "Ignored: organised by %s (see trusted_organizers)", organizer)
				} else {
					view.print("%s  %s  IGNORED: organised by %s (see trusted_organizers)\n", when, s.Title, organizer)
				}
				continue
			}
			onNow := ""
			if s.active(now) {
				onNow = "  (on now)"
			}
			plan := parsePlan(s, c.Keyword)
			budget := fmt.Sprintf("%g%%", budgetFor(c, plan))
			if plan.Budget == nil {
				budget += " (default)"
			}
			model := ""
			if plan.Model != "" {
				model = ", model " + plan.Model
			}
			window := budgetWindowFor(c, plan, saved.Slots[s.key()])
			task := fallback(firstLine(plan.Task, 70), "none in the event, standard tasks only")
			agent := fallback(plan.Agent, c.Agent)
			if view.interactive() {
				view.entry(when, s.Title+onNow)
				view.field("Budget", fmt.Sprintf("%s of the %s limit", budget, window.label()))
				view.field("Agent", agent+model)
				view.field("Task", task)
			} else {
				view.print("%s  %s%s\n    budget %s of the %s limit, agent %s%s\n    task: %s\n", when, s.Title, onNow, budget, window.label(), agent, model, task)
			}
			if plan.Workdir != "" {
				if view.interactive() {
					view.field("Folder", plan.Workdir)
				} else {
					view.print("    folder: %s\n", plan.Workdir)
				}
			}
			for _, warning := range plan.Warnings {
				if view.interactive() {
					view.notice(warningMark, "%s", warning)
				} else {
					view.print("    warning: %s\n", warning)
				}
			}
			if view.interactive() {
				view.print("\n")
			}
		}
	}
	if !matched {
		view.notice(noteMark, "No event mentions '%s' in the next %d days.", c.Keyword, days)
	}
	return nil
}
func showHistory(ctx context.Context, count int) error {
	if count < 0 {
		return errors.New("history count cannot be negative")
	}
	view := terminalOutput(ctx)
	file, err := os.Open(historyPath())
	if errors.Is(err, os.ErrNotExist) {
		view.banner("Run history", "")
		view.notice(noteMark, "No task has run yet.")
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bigScanner(file)
	var entries []object
	for scanner.Scan() {
		var entry object
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry == nil {
			continue
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	view.banner("Run history", "")
	if len(entries) == 0 {
		view.notice(noteMark, "No task has run yet.")
	}
	if count > 0 && len(entries) > count {
		entries = entries[len(entries)-count:]
	}
	for i, entry := range entries {
		started := strings.Replace(truncate(str(entry["started"]), 16), "T", " ", 1)
		what := "task " + str(entry["task_id"])
		if str(entry["origin"]) == "calendar" {
			what = "calendar task"
		}
		where := " (run by hand)"
		if event := str(entry["slot"]); event != "" {
			where = " in '" + event + "'"
		}
		window := usageWindow(str(entry["budget_window"]))
		status, agent, spent := fallback(str(entry["status"]), "?"), str(entry["agent"]), number(entry["spent"])
		summary, log := firstLine(str(entry["summary"]), 100), str(entry["log"])
		if view.interactive() {
			if i > 0 {
				view.print("\n")
			}
			view.entry(started, what+where)
			view.field("Outcome", fmt.Sprintf("%s · %s · %g%% of %s", status, agent, spent, window.label()))
			if summary != "" {
				view.field("Summary", summary)
			}
			view.field("Log", log)
		} else {
			view.print("%s  %-14s %5g%% (%s)  %s  %s%s\n", started, status, spent, window.label(), agent, what, where)
			if str(entry["summary"]) != "" {
				view.print("    %s\n", summary)
			}
			view.print("    log: %s\n", log)
		}
	}
	return nil
}
func daemonCommand(cmd *cobra.Command) error {
	c, err := loadConfig(true)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	view := terminalOutput(ctx)
	view.banner("Calendar watch", fmt.Sprintf("Polling every %d min in this terminal. Ctrl+C stops the watch.", c.PollMinutes))
	if !view.interactive() {
		stamp(ctx, "Checking the calendar every %d minutes. Ctrl-C to stop.", c.PollMinutes)
	}
	for ctx.Err() == nil {
		if current, err := loadConfig(true); err != nil {
			stamp(ctx, "Error: %v", err)
		} else {
			c = current
			if err := tick(ctx, c, false); err != nil && ctx.Err() == nil {
				stamp(ctx, "Error: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Duration(c.PollMinutes) * time.Minute):
		}
	}
	return nil
}

type setupPrompt struct {
	reader *bufio.Reader
	view   terminalView
}

func (p setupPrompt) ask(label, current string, secret bool, valid func(string) bool) (string, error) {
	for {
		display := current
		if secret {
			display = ""
		}
		p.view.prompt(label, display)
		var input string
		var err error
		if secret && term.IsTerminal(int(os.Stdin.Fd())) {
			var data []byte
			data, err = term.ReadPassword(int(os.Stdin.Fd()))
			input = string(data)
			p.view.print("\n")
		} else {
			input, err = p.reader.ReadString('\n')
		}
		if err != nil && (!errors.Is(err, io.EOF) || input == "") {
			return "", err
		}
		value := fallback(strings.TrimSpace(input), current)
		if valid == nil || valid(value) {
			return value, nil
		}
		p.view.notice(warningMark, "Please enter a valid value.")
	}
}
func setup(cmd *cobra.Command, manual bool) error {
	file, err := lock(configLockPath())
	if err != nil {
		return err
	}
	if file == nil {
		return errors.New("another gremlin command is updating the config")
	}
	defer func() {
		if file != nil {
			_ = file.Close()
		}
	}()
	data, err := configData(false)
	if err != nil {
		return err
	}
	view := terminalOutput(cmd.Context())
	p := setupPrompt{bufio.NewReader(os.Stdin), view}
	_, statErr := os.Stat(configPath())
	existing := statErr == nil
	if !existing && !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	chosen := data["agent"].(string)
	if !existing {
		for _, agent := range []string{"claude", "codex"} {
			if _, err := exec.LookPath(agent); err == nil {
				chosen = agent
				break
			}
		}
	}
	view.banner("Gremlin setup", "")
	view.notice(noteMark, "Setting up gremlin-agent. Press Enter to keep the value in brackets.")
	chosen, err = p.ask("Agent (claude, codex)", chosen, false, validAgent)
	if err != nil {
		return err
	}
	agents := data["agents"].(map[string]any)
	agent := agents[chosen].(map[string]any)
	argv, err := agentCommand(chosen, agent["command"].(string))
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		view.notice(warningMark, "Install %s to connect an account. Gremlin could not find %q.", chosen, argv[0])
	} else if !manual && interactiveTerminal() {
		answer, err := p.ask("Connect and let "+chosen+" guide setup (yes, no)", "yes", false, func(s string) bool {
			return s == "yes" || s == "y" || s == "no" || s == "n"
		})
		if err != nil {
			return err
		}
		if answer == "yes" || answer == "y" {
			c, err := decodeConfig(data)
			if err != nil {
				return err
			}
			// The guided session can use Gremlin commands that acquire this lock.
			err = file.Close()
			file = nil
			if err != nil {
				return err
			}
			return connectAgent(cmd, c, chosen, false, false)
		}
	}
	data["agent"] = chosen
	if chosen == "claude" {
		args := agent["args"].([]any)
		position := -1
		current := "auto"
		for i, arg := range args {
			if arg == "--permission-mode" && i+1 < len(args) {
				position = i + 1
				current = str(args[position])
				break
			}
		}
		mode, err := p.ask("Claude permission mode (auto, acceptEdits, dontAsk, bypassPermissions)", current, false, func(s string) bool {
			switch s {
			case "auto", "acceptEdits", "dontAsk", "bypassPermissions":
				return true
			}
			return false
		})
		if err != nil {
			return err
		}
		if position >= 0 {
			args[position] = mode
		} else {
			args = append(args, "--permission-mode", mode)
		}
		agent["args"] = args
	}
	cal := data["calendar"].(map[string]any)
	provider, err := p.ask("Calendar (google, microsoft, caldav, ics)", fallback(str(cal["provider"]), "google"), false, validProvider)
	if err != nil {
		return err
	}
	cal["provider"] = provider
	askField := func(key, label, def string, secret, required bool) error {
		var valid func(string) bool
		if required {
			valid = func(s string) bool { return s != "" }
		}
		answer, err := p.ask(label, fallback(str(cal[key]), def), secret, valid)
		if err == nil {
			cal[key] = answer
		}
		return err
	}
	switch provider {
	case "google", "microsoft":
		label := "OAuth client ID"
		if provider == "microsoft" {
			label = "Application (client) ID"
		}
		if err := askField("client_id", label, "", false, true); err != nil {
			return err
		}
		if provider == "google" {
			if err := askField("client_secret", "OAuth client secret", "", true, true); err != nil {
				return err
			}
			if err := askField("calendar", "Calendar ID", "primary", false, false); err != nil {
				return err
			}
		} else {
			if err := askField("tenant", "Tenant", "common", false, true); err != nil {
				return err
			}
			if err := askField("calendar", "Calendar ID (empty for default)", "", false, false); err != nil {
				return err
			}
		}
	case "ics", "caldav":
		if err := askField("url", "Calendar address", "", false, true); err != nil {
			return err
		}
		if err := askField("username", "User name (empty for none)", "", false, false); err != nil {
			return err
		}
		if name := str(cal["username"]); name != "" {
			if err := askField("password_command", "Command that prints the calendar password (optional)", "", false, false); err != nil {
				return err
			}
			if str(cal["password_env"]) == "" && str(cal["password_command"]) == "" {
				if err := askField("password", "Calendar password", "", true, true); err != nil {
					return err
				}
			}
		}
		if provider == "caldav" {
			if err := askField("calendar", "Calendar name (empty for all)", "", false, false); err != nil {
				return err
			}
		}
		email := ""
		if name := str(cal["username"]); strings.Contains(name, "@") {
			email = name
		}
		if err := askField("email", "Your email, to recognize events you organized", email, false, false); err != nil {
			return err
		}
	}
	window, err := parseUsageWindow(data["budget_window"].(string))
	if err != nil {
		return err
	}
	budget, err := p.ask("Default slot budget as % of the "+window.label()+" limit", fmt.Sprintf("%g", data["default_budget_percent"]), false, func(s string) bool {
		n, err := strconv.ParseFloat(s, 64)
		return err == nil && n >= .1 && n <= 100
	})
	if err != nil {
		return err
	}
	data["default_budget_percent"], _ = strconv.ParseFloat(budget, 64)
	dir := str(data["workdir"])
	if !existing {
		dir, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	data["workdir"], err = p.ask("Default folder for tasks", dir, false, func(s string) bool { return s != "" })
	if err != nil {
		return err
	}
	if _, err := decodeConfig(data); err != nil {
		return err
	}
	if err := saveTOML(configPath(), data); err != nil {
		return err
	}
	if view.interactive() {
		view.notice(successMark, "Saved %s", configPath())
		view.section("Next steps")
	}
	connect := fmt.Sprintf("gremlin connect %s --login-only", chosen)
	if !view.interactive() {
		view.print("\nSaved %s\n\n", configPath())
	}
	for _, next := range []string{connect, "gremlin login", "gremlin task add \"...\"", "gremlin slots", "gremlin schedule install"} {
		if view.interactive() {
			view.notice(noteMark, "%s", next)
		} else {
			view.print("  %s\n", next)
		}
	}
	return nil
}
