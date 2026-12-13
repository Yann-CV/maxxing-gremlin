package gremlin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type slotProgress struct {
	Title        string      `json:"title"`
	End          time.Time   `json:"end"`
	Spent        float64     `json:"spent"`
	BudgetWindow usageWindow `json:"budget_window,omitempty"`
	CalendarDone bool        `json:"calendar_task_done"`
	Ran          []string    `json:"ran"`
	Stopped      string      `json:"stopped"`
	PausedUntil  time.Time   `json:"paused_until"`
}
type state struct {
	Slots               map[string]*slotProgress `json:"slots"`
	Usage               map[string]*rate         `json:"usage"`
	PendingCalendarLogs []calendarRunLog         `json:"pending_calendar_logs,omitempty"`
}

type slotRunner struct {
	mu         sync.Mutex // Serializes state changes and writes to disk.
	calendarMu sync.Mutex // Serializes calendar I/O, including OAuth token refresh.
	state      *state
}

func statePath() string      { return filepath.Join(stateDir(), "state.json") }
func historyPath() string    { return filepath.Join(stateDir(), "history.jsonl") }
func runnerLockPath() string { return filepath.Join(stateDir(), "runner.lock") }
func lock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	held, err := tryFileLock(file)
	if !held || err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
func loadState() (state, error) {
	var s state
	err := readJSON(statePath(), &s)
	if s.Slots == nil {
		s.Slots = map[string]*slotProgress{}
	}
	if s.Usage == nil {
		s.Usage = map[string]*rate{}
	}
	return s, err
}
func (s state) remember(name string, usage usageSnapshot) {
	if usage.rejected {
		delete(s.Usage, name)
		delete(s.Usage, name+":5h")
		return
	}
	if usage.weekly != nil && usage.weekly.Percent != nil && (s.Usage[name] == nil || usage.weekly.At >= s.Usage[name].At) {
		reading := *usage.weekly
		reading.Window = weeklyWindow
		s.Usage[name] = &reading
	}
	if usage.fiveHour != nil && usage.fiveHour.Percent != nil && (s.Usage[name+":5h"] == nil || usage.fiveHour.At >= s.Usage[name+":5h"].At) {
		reading := *usage.fiveHour
		reading.Window = fiveHourWindow
		s.Usage[name+":5h"] = &reading
	}
}
func (s state) cachedUsage(name string, maxAge time.Duration) usageSnapshot {
	now := nowUnix()
	fresh := func(key string) *rate {
		r := s.Usage[key]
		if r != nil && r.Percent != nil && now-r.At <= maxAge.Seconds() && (r.Resets == 0 || r.Resets > now) {
			return r
		}
		return nil
	}
	cached := usageSnapshot{weekly: fresh(name), fiveHour: fresh(name + ":5h")}
	// Older Codex readings may have used the longest available window, even when it wasn't weekly.
	if name == "codex" && cached.weekly != nil && cached.weekly.Window != weeklyWindow {
		cached.weekly = nil
	}
	return cached
}

// usage is called with mu held and releases it while the agent reports usage.
func (r *slotRunner) usage(ctx context.Context, c config, name string, window usageWindow, maxAge time.Duration) usageSnapshot {
	if cached := r.state.cachedUsage(name, maxAge); cached.reading(window) != nil {
		return cached
	}
	r.mu.Unlock()
	reading, _ := probe(ctx, name, c.Agents[name])
	r.mu.Lock()
	r.state.remember(name, reading)
	return reading
}

// baseline is called with mu held. Codex reads its baseline in runAgent.
func (r *slotRunner) baseline(ctx context.Context, c config, name string, window usageWindow) usageSnapshot {
	if name == "claude" {
		return r.usage(ctx, c, name, window, 5*time.Minute)
	}
	return usageSnapshot{}
}
func firstLine(text string, width int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	chars := []rune(line)
	if len(chars) > width {
		return string(chars[:width-3]) + "..."
	}
	return line
}
func truncate(text string, width int) string {
	chars := []rune(text)
	return string(chars[:min(len(chars), width)])
}
func appendHistory(s taskSpec, event *slot, r runResult) error {
	path := historyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	var title, key, taskID any
	origin := "task"
	if event != nil {
		title, key = event.Title, event.key()
	}
	if s.Calendar {
		origin = "calendar"
	} else {
		taskID = s.ID
	}
	entry := object{
		"started": r.Started.Format(time.RFC3339), "ended": r.Ended.Format(time.RFC3339),
		"slot": title, "slot_key": key, "origin": origin, "task_id": taskID, "task": truncate(s.Prompt, 300), "agent": s.Agent,
		"workdir": s.Workdir, "status": r.Status, "spent": r.Spent, "budget_window": r.Window, "exit_code": r.ExitCode, "summary": truncate(r.Summary, 1000), "session_id": r.Session, "log": r.Log,
	}
	return errors.Join(json.NewEncoder(file).Encode(entry), file.Close())
}

func flushCalendarLogs(ctx context.Context, c calendarConfig, s *state, from int) error {
	if !c.WriteRunLog {
		return nil
	}
	queued := s.PendingCalendarLogs
	pending := queued[:from]
	for _, entry := range queued[from:] {
		if ctx.Err() != nil || entry.Provider != c.Provider {
			pending = append(pending, entry)
			continue
		}
		if err := writeCalendarLog(ctx, c, entry); err != nil {
			stamp(ctx, "Could not save the run log to the calendar (%v); it is saved locally.", err)
			pending = append(pending, entry)
		}
	}
	s.PendingCalendarLogs = pending
	if len(pending) == len(queued) {
		return nil
	}
	return saveJSON(statePath(), s)
}

func budgetFor(c config, p slotPlan) float64 {
	if p.Budget != nil {
		return *p.Budget
	}
	return c.DefaultBudget
}
func budgetWindowFor(c config, p slotPlan, record *slotProgress) usageWindow {
	if record != nil {
		if record.BudgetWindow != "" {
			return record.BudgetWindow
		}
		// Older records accounted for usage in the weekly window.
		if record.Spent != 0 || record.CalendarDone || len(record.Ran) != 0 {
			return weeklyWindow
		}
	}
	if p.BudgetWindow != "" {
		return p.BudgetWindow
	}
	return c.BudgetWindow
}
func chooseTask(c config, p slotPlan, record *slotProgress, list taskList) (taskSpec, bool) {
	agent := fallback(p.Agent, c.Agent)
	if p.Task != "" && !record.CalendarDone {
		return taskSpec{task: task{Prompt: p.Task, Agent: agent, Model: p.Model, Workdir: expandDir(fallback(p.Workdir, c.Workdir))}, Calendar: true}, true
	}
	var pool []task
	for _, t := range list.Tasks {
		if !slices.Contains(record.Ran, t.ID) {
			pool = append(pool, t)
		}
	}
	if len(pool) == 0 && c.RepeatTasks {
		pool = list.Tasks
	}
	if len(pool) == 0 {
		return taskSpec{}, false
	}
	selected := pool[rand.IntN(len(pool))]
	selected.Agent = fallback(selected.Agent, agent)
	if agent == selected.Agent {
		selected.Model = fallback(selected.Model, p.Model)
	}
	selected.Workdir = expandDir(fallback(selected.Workdir, p.Workdir, c.Workdir))
	return taskSpec{task: selected}, true
}
func (p *slotProgress) mark(s taskSpec) {
	if s.Calendar {
		p.CalendarDone = true
	} else {
		p.Ran = append(p.Ran, s.ID)
	}
}
func activeSlots(ctx context.Context, c config, quiet bool) ([]slot, error) {
	at := time.Now()
	events, err := calendarEvents(ctx, c.Calendar, at, at.Add(time.Minute))
	if err != nil {
		return nil, err
	}
	var active []slot
	for _, s := range events {
		if !s.active(at) || !s.matches(c.Keyword) {
			continue
		}
		if s.trusted(c) {
			active = append(active, s)
		} else if !quiet {
			stamp(ctx, "Ignoring '%s': %s organised it. Add that address to trusted_organizers to accept its tasks.", s.Title, fallback(s.Organizer, "someone else"))
		}
	}
	return active, nil
}
func (r *slotRunner) activeSlots(ctx context.Context, c config, quiet bool) ([]slot, error) {
	r.calendarMu.Lock()
	defer r.calendarMu.Unlock()
	return activeSlots(ctx, c, quiet)
}

type slotOccurrence struct {
	uid        string
	recurrence int64
}

func (s slot) occurrence() slotOccurrence {
	return slotOccurrence{s.UID, s.Recurrence.Unix()}
}

func (r *slotRunner) runSlot(ctx context.Context, c config, event slot, dry bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.state
	plan := parsePlan(event, c.Keyword)
	record := s.Slots[event.key()]
	if record == nil {
		record = &slotProgress{Ran: []string{}}
		s.Slots[event.key()] = record
	}
	record.Title, record.End = event.Title, event.End
	for _, warning := range plan.Warnings {
		stamp(ctx, "'%s': %s", event.Title, warning)
	}
	if record.Stopped != "" {
		stamp(ctx, "Slot '%s' was stopped earlier (%s).", event.Title, record.Stopped)
		return nil
	}
	if time.Now().Before(record.PausedUntil) {
		stamp(ctx, "Slot '%s': waiting for the usage limit to reset (%s).", event.Title, record.PausedUntil.Local().Format("Mon 15:04"))
		return nil
	}
	failures := 0
	skipped := map[string]bool{}
	window := budgetWindowFor(c, plan, record)
	warnedReadOnly := false
	for ctx.Err() == nil {
		budget := budgetFor(c, plan)
		left := roundPercent(budget - record.Spent)
		if !time.Now().Before(event.End) {
			stamp(ctx, "Slot '%s' is over: no new task starts.", event.Title)
			break
		}
		if left <= 0 || left < min(c.MinBudget, budget) {
			stamp(ctx, "Slot '%s': its budget is spent (%g%% of %g%%).", event.Title, record.Spent, budget)
			break
		}
		list, err := loadTasks()
		if err != nil {
			return err
		}
		list.Tasks = slices.DeleteFunc(list.Tasks, func(t task) bool { return skipped[t.ID] })
		spec, ok := chooseTask(c, plan, record, list)
		if !ok {
			stamp(ctx, "Slot '%s': no task left to run.", event.Title)
			break
		}
		if !isDir(spec.Workdir) {
			stamp(ctx, "Skipping %s: that folder does not exist.", spec.describe())
			if dry {
				break
			}
			record.BudgetWindow = window
			record.mark(spec)
			skipped[spec.ID] = true
			continue
		}
		if dry {
			stamp(ctx, "Would run %s, with %g%% of the %s limit to spend.", spec.describe(), left, window.label())
			break
		}
		if c.WeeklyCeiling < 100 {
			reading := r.usage(ctx, c, spec.Agent, weeklyWindow, 30*time.Minute).weekly
			if reading == nil || reading.Percent == nil {
				stamp(ctx, "Could not verify the weekly ceiling for %s.", spec.Agent)
				break
			}
			if *reading.Percent >= c.WeeklyCeiling {
				stamp(ctx, "%s has used %g%% of its weekly limit, at or above weekly_ceiling_percent (%g%%).", spec.Agent, *reading.Percent, c.WeeklyCeiling)
				break
			}
		}
		stamp(ctx, "Slot '%s': running %s; budget left %g%% of the %s limit.", event.Title, spec.describe(), left, window.label())
		baseline := r.baseline(ctx, c, spec.Agent, window)
		if !time.Now().Before(event.End) || ctx.Err() != nil {
			break
		}
		r.mu.Unlock()
		result, err := runAgent(ctx, c, spec, left, window, &event, baseline)
		r.mu.Lock()
		if err != nil {
			return err
		}
		record.BudgetWindow = window
		record.Spent = roundPercent(record.Spent + result.Spent)
		if result.Status != "limit_reached" || result.ExitCode != nil {
			record.mark(spec)
		}
		s.remember(spec.Agent, result.Usage)
		switch result.Status {
		case "unmetered", "start_failed":
			record.Stopped = result.Status
		case "limit_reached":
			record.PausedUntil = time.Now().Add(30 * time.Minute)
			if result.Usage.retry != 0 {
				record.PausedUntil = time.Unix(int64(result.Usage.retry), 0)
			}
			stamp(ctx, "%s reached its usage limit: the slot waits until %s.", spec.Agent, record.PausedUntil.Local().Format("Mon 15:04"))
		}
		if result.Status == "failed" || result.Status == "timed_out" {
			failures++
		} else {
			failures = 0
		}
		if failures >= 2 {
			record.Stopped = "two tasks failed in a row"
			stamp(ctx, "Slot '%s': two tasks failed in a row, stopping. See the logs.", event.Title)
		}
		logEntry, publish := newCalendarRunLog(c.Calendar, event, spec, result)
		if publish {
			s.PendingCalendarLogs = append(s.PendingCalendarLogs, logEntry)
		} else if c.Calendar.WriteRunLog && !warnedReadOnly {
			stamp(ctx, "This event cannot be updated through the configured calendar. Run logs will be saved locally.")
			warnedReadOnly = true
		}
		if err := saveJSON(statePath(), s); err != nil {
			return err
		}
		if err := appendHistory(spec, &event, result); err != nil {
			return err
		}
		if publish {
			r.calendarMu.Lock()
			err := flushCalendarLogs(ctx, c.Calendar, s, len(s.PendingCalendarLogs)-1)
			r.calendarMu.Unlock()
			if err != nil {
				return err
			}
		}
		stamp(ctx, "  -> %s, spent %g%% (slot total %g%% of %g%%). Log: %s", result.Status, result.Spent, record.Spent, budget, result.Log)
		if record.Stopped != "" || result.Status == "limit_reached" || result.Status == "slot_ended" || ctx.Err() != nil {
			break
		}
		r.mu.Unlock()
		events, err := r.activeSlots(ctx, c, true)
		r.mu.Lock()
		if err != nil {
			stamp(ctx, "Could not re-read the calendar (%v); keeping the slot as it was.", err)
			continue
		}
		index := slices.IndexFunc(events, func(s slot) bool { return s.occurrence() == event.occurrence() })
		if index < 0 {
			stamp(ctx, "Slot '%s' is over or no longer in the calendar.", event.Title)
			break
		}
		oldKey := event.key()
		event = events[index]
		if oldKey != event.key() {
			delete(s.Slots, oldKey)
			s.Slots[event.key()] = record
		}
		record.Title, record.End = event.Title, event.End
		plan = parsePlan(event, c.Keyword)
	}
	if !dry {
		return saveJSON(statePath(), s)
	}
	return nil
}

func (r *slotRunner) runParallel(ctx context.Context, c config, events []slot, interval time.Duration) error {
	type completion struct {
		occurrence slotOccurrence
		err        error
	}
	completed := make(chan completion)
	running := make(map[slotOccurrence]bool)
	dispatched := make(map[slotOccurrence]bool)
	poll := time.NewTicker(interval)
	defer poll.Stop()
	canceled := ctx.Done()
	var runErr error
	for {
		for len(events) > 0 && int64(len(running)) < c.MaxParallelSlots && ctx.Err() == nil {
			event := events[0]
			events = events[1:]
			id := event.occurrence()
			if dispatched[id] {
				continue
			}
			dispatched[id], running[id] = true, true
			go func() {
				err := r.runSlot(ctx, c, event, false)
				if err != nil {
					err = fmt.Errorf("slot %q: %w", event.Title, err)
				}
				completed <- completion{id, err}
			}()
		}
		if len(running) == 0 {
			return runErr
		}
		select {
		case result := <-completed:
			delete(running, result.occurrence)
			runErr = errors.Join(runErr, result.err)
		case <-poll.C:
			current, err := r.activeSlots(ctx, c, false)
			if err != nil {
				if ctx.Err() == nil {
					stamp(ctx, "Could not re-read the calendar (%v).", err)
				}
				continue
			}
			events = current
			dispatched = maps.Clone(running)
		case <-canceled:
			// Keep the runner lock until every worker has recorded its result.
			poll.Stop()
			canceled = nil
		}
	}
}

func tick(ctx context.Context, c config, dry bool) error {
	file, err := lock(runnerLockPath())
	if err != nil {
		return err
	}
	if file == nil {
		stamp(ctx, "Another gremlin run is already working on a slot.")
		return nil
	}
	defer file.Close()
	s, err := loadState()
	if err != nil {
		return err
	}
	if !dry {
		if err := flushCalendarLogs(ctx, c.Calendar, &s, 0); err != nil {
			return err
		}
	}
	events, err := activeSlots(ctx, c, false)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		stamp(ctx, "No gremlin slot right now.")
		return nil
	}
	runner := slotRunner{state: &s}
	var runErr error
	if !dry && c.MaxParallelSlots > 1 {
		runErr = runner.runParallel(ctx, c, events, time.Duration(c.PollMinutes)*time.Minute)
	} else {
		for _, event := range events {
			if ctx.Err() != nil {
				break
			}
			if err := runner.runSlot(ctx, c, event, dry); err != nil {
				return err
			}
		}
	}
	if dry {
		return nil
	}
	cutoff := time.Now().AddDate(0, 0, -14)
	for key, progress := range s.Slots {
		if progress == nil || (!progress.End.IsZero() && progress.End.Before(cutoff)) {
			delete(s.Slots, key)
		}
	}
	return errors.Join(runErr, saveJSON(statePath(), s))
}
func isDir(path string) bool { info, err := os.Stat(path); return err == nil && info.IsDir() }
func runNow(ctx context.Context, c config, t task, budget float64, window usageWindow) error {
	file, err := lock(runnerLockPath())
	if err != nil {
		return err
	}
	if file == nil {
		return errors.New("another gremlin run is already working on a slot")
	}
	defer file.Close()
	t.Agent = fallback(t.Agent, c.Agent)
	t.Workdir = expandDir(fallback(t.Workdir, c.Workdir))
	if !isDir(t.Workdir) {
		return fmt.Errorf("the folder %s does not exist", t.Workdir)
	}
	s, err := loadState()
	if err != nil {
		return err
	}
	spec := taskSpec{task: t}
	stamp(ctx, "Running %s; budget %g%% of the %s limit.", spec.describe(), budget, window.label())
	runner := slotRunner{state: &s}
	runner.mu.Lock()
	baseline := runner.baseline(ctx, c, t.Agent, window)
	runner.mu.Unlock()
	result, err := runAgent(ctx, c, spec, budget, window, nil, baseline)
	if err != nil {
		return err
	}
	s.remember(t.Agent, result.Usage)
	if err := saveJSON(statePath(), s); err != nil {
		return err
	}
	if err := appendHistory(spec, nil, result); err != nil {
		return err
	}
	stamp(ctx, "%s, spent %g%% of the %s limit. Log: %s", result.Status, result.Spent, window.label(), result.Log)
	if result.Summary != "" {
		view := terminalOutput(ctx)
		if view.interactive() {
			view.section("Summary")
			view.print("  %s\n", strings.ReplaceAll(result.Summary, "\n", "\n  "))
		} else {
			view.print("\n%s\n", result.Summary)
		}
	}
	return nil
}
