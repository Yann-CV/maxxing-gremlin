package gremlin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const preamble = "You are running unattended for gremlin-agent, in a time slot your user set aside for autonomous work. Nobody is watching this session: do not ask questions or wait for confirmation. Make reasonable decisions on your own, keep your changes focused on the task, and end with a short summary of what you did and of anything left undone.\n\nTask:\n"

func splitCommand(value string) ([]string, error) {
	var words []string
	var word strings.Builder
	var quote rune
	escaped, started := false, false
	for _, r := range value {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				word.WriteByte('\\')
			}
			word.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, started = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case unicode.IsSpace(r):
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if escaped || quote != 0 {
		return nil, errors.New("unterminated quote or escape in agent command")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

func agentCommand(name, value string) ([]string, error) {
	argv, err := splitCommand(value)
	if err != nil {
		return nil, err
	}
	if len(argv) == 0 {
		return []string{name}, nil
	}
	return argv, nil
}

func bigScanner(file *os.File) *bufio.Scanner {
	s := bufio.NewScanner(file)
	s.Buffer(make([]byte, 64<<10), 16<<20)
	return s
}
func probe(ctx context.Context, name string, c agentConfig) (usageSnapshot, error) {
	argv, err := agentCommand(name, c.Command)
	if err != nil {
		return usageSnapshot{}, err
	}
	timeout := 30 * time.Second
	if name == "claude" {
		timeout = 180 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if name == "claude" {
		args := append(argv[1:], "-p", "--output-format", "stream-json", "--verbose", "--no-session-persistence", "--tools", "", "--model", "haiku")
		cmd := exec.CommandContext(ctx, argv[0], args...)
		processGroup(cmd)
		cmd.Cancel = func() error { signalProcess(cmd, true); return nil }
		cmd.WaitDelay = time.Second
		cmd.Dir = os.TempDir()
		cmd.Stdin = strings.NewReader("Reply with the single word: ok")
		output, err := cmd.Output()
		var latest usageSnapshot
		for _, line := range strings.Split(string(output), "\n") {
			var event object
			if json.Unmarshal([]byte(line), &event) == nil && str(event["type"]) == "rate_limit_event" {
				latest.update(claudeUsage(event))
			}
		}
		if latest.weekly != nil || latest.fiveHour != nil || latest.rejected {
			return latest, nil
		}
		return usageSnapshot{}, err
	}
	cmd := exec.CommandContext(ctx, argv[0], append(argv[1:], "app-server")...)
	processGroup(cmd)
	cmd.Cancel = func() error { signalProcess(cmd, true); return nil }
	input, err := cmd.StdinPipe()
	if err != nil {
		return usageSnapshot{}, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		_ = input.Close()
		return usageSnapshot{}, err
	}
	if err = cmd.Start(); err != nil {
		_ = input.Close()
		_ = out.Close()
		return usageSnapshot{}, err
	}
	defer func() { _ = input.Close(); signalProcess(cmd, true); _ = cmd.Wait() }()
	// Closing the pipe on cancellation also handles a child that inherits stdout.
	stop := context.AfterFunc(ctx, func() { _ = out.Close(); _ = input.Close() })
	defer stop()
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	write := json.NewEncoder(input)
	if err := write.Encode(object{"id": 1, "method": "initialize", "params": object{"clientInfo": object{"name": "gremlin-agent", "version": version}}}); err != nil {
		return usageSnapshot{}, err
	}
	initialized := false
	for scanner.Scan() {
		var message object
		if json.Unmarshal(scanner.Bytes(), &message) != nil {
			continue
		}
		switch number(message["id"]) {
		case 1:
			if initialized {
				continue
			}
			if message["error"] != nil {
				return usageSnapshot{}, errors.New("Codex app-server rejected initialization")
			}
			if err := write.Encode(object{"method": "initialized"}); err != nil {
				return usageSnapshot{}, err
			}
			if err := write.Encode(object{"id": 2, "method": "account/rateLimits/read", "params": nil}); err != nil {
				return usageSnapshot{}, err
			}
			initialized = true
		case 2:
			return codexUsage(obj(obj(message["result"])["rateLimits"])), nil
		}
	}
	if ctx.Err() != nil {
		return usageSnapshot{}, ctx.Err()
	}
	return usageSnapshot{}, scanner.Err()
}

type taskSpec struct {
	task
	Calendar bool
}

func (s taskSpec) label() string {
	if s.Calendar {
		return "calendar"
	}
	return "task-" + s.ID
}
func (s taskSpec) describe() string {
	what := "task " + s.ID
	if s.Calendar {
		what = "the calendar task"
	}
	return fmt.Sprintf("%s ('%s') with %s in %s", what, firstLine(s.Prompt, 70), s.Agent, s.Workdir)
}

type runResult struct {
	Status, Summary, Session, Log string
	Spent                         float64
	Started, Ended                time.Time
	ExitCode                      *int
	Window                        usageWindow
	Usage                         usageSnapshot
}

func runAgent(ctx context.Context, c config, spec taskSpec, budget float64, window usageWindow, event *slot, baseline usageSnapshot) (runResult, error) {
	result := runResult{Started: time.Now(), Window: window}
	config := c.Agents[spec.Agent]
	argv, err := agentCommand(spec.Agent, config.Command)
	if err != nil {
		return result, err
	}
	claude := spec.Agent == "claude"
	if claude {
		argv = append(argv, "-p", "--output-format", "stream-json", "--verbose")
	} else {
		argv = append(argv, "exec", "--json")
	}
	if model := fallback(spec.Model, config.Model); model != "" {
		argv = append(argv, "--model", model)
	}
	argv = append(argv, config.Args...)
	if !claude {
		argv = append(argv, "-")
	}
	logs := filepath.Join(stateDir(), "runs")
	if err := os.MkdirAll(logs, 0700); err != nil {
		return result, err
	}
	log, err := os.CreateTemp(logs, result.Started.Format("20060102-150405")+"-"+spec.label()+"-*.jsonl")
	if err != nil {
		return result, err
	}
	defer log.Close()
	result.Log = log.Name()
	destination := json.NewEncoder(log)
	note := func(kind string, fields object) {
		fields["type"] = "gremlin." + kind
		fields["at"] = time.Now().Format(time.RFC3339Nano)
		_ = destination.Encode(fields)
	}
	origin := "task"
	if spec.Calendar {
		origin = "calendar"
	}
	note("start", object{"agent": spec.Agent, "origin": origin, "task_id": spec.ID, "workdir": spec.Workdir, "budget": budget, "budget_window": window, "argv": argv})
	tracker := usageTracker{}
	var usage usageSnapshot
	observe := func(reading usageSnapshot) {
		usage.update(reading)
		tracker.observe(reading.reading(window))
	}
	finish := func(status string) (runResult, error) {
		result.Status, result.Usage, result.Spent, result.Ended = status, usage, roundPercent(tracker.spent), time.Now()
		result.Summary = strings.TrimSpace(result.Summary)
		if status == "done" && result.Summary == "" {
			result.Summary = "finished"
		}
		if status == "budget_spent" && result.Summary == "" {
			result.Summary = "stopped: the slot's budget is spent"
		}
		var usage *float64
		if reading := result.Usage.reading(window); reading != nil {
			usage = reading.Percent
		}
		note("end", object{"status": status, "spent": result.Spent, "exit_code": result.ExitCode, "usage": usage, "budget_window": window})
		return result, nil
	}
	if !claude {
		baseline, _ = probe(ctx, spec.Agent, config)
	}
	observe(baseline)
	if ctx.Err() != nil {
		return finish("interrupted")
	}
	if usage.rejected {
		result.Summary = spec.Agent + "'s account is out of usage until its limit resets"
		return finish("limit_reached")
	}
	if tracker.last == nil {
		result.Summary = fmt.Sprintf("could not read %s's %s usage, so the budget can't be kept", spec.Agent, window.label())
		return finish("unmetered")
	}
	deadline := result.Started.Add(time.Duration(c.MaxTaskMinutes) * time.Minute)
	expiry := "timed_out"
	if event != nil && c.StopAtSlotEnd && !event.End.After(deadline) {
		deadline, expiry = event.End, "slot_ended"
	}
	if !time.Now().Before(deadline) {
		return finish(expiry)
	}
	if event != nil && !time.Now().Before(event.End) {
		return finish("slot_ended")
	}
	if ctx.Err() != nil {
		return finish("interrupted")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	processGroup(cmd)
	cmd.Dir = spec.Workdir
	cmd.Stdin = strings.NewReader(preamble + strings.TrimSpace(spec.Prompt) + "\n")
	cmd.Env = append(os.Environ(), "GREMLIN=1", "GREMLIN_TASK="+fallback(spec.ID, "calendar"))
	if event != nil {
		cmd.Env = append(cmd.Env, "GREMLIN_SLOT="+event.Title, "GREMLIN_SLOT_END="+event.End.Format(time.RFC3339))
	}
	read, write, err := os.Pipe()
	if err != nil {
		return result, err
	}
	defer read.Close()
	cmd.Stdout, cmd.Stderr = write, write
	err = cmd.Start()
	_ = write.Close()
	if err != nil {
		result.Summary = fmt.Sprintf("could not start %s: %v", argv[0], err)
		return finish("start_failed")
	}
	defer signalProcess(cmd, true)
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	lines := make(chan string, 16)
	readingDone := make(chan struct{})
	defer close(readingDone)
	go func() {
		defer close(lines)
		scanner := bigScanner(read)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-readingDone:
				return
			}
		}
	}()
	var streamError bool
	take := func(line string) {
		_, _ = fmt.Fprintln(log, line)
		var event object
		if json.Unmarshal([]byte(line), &event) != nil {
			return
		}
		switch str(event["type"]) {
		case "rate_limit_event":
			if claude {
				observe(claudeUsage(event))
			}
		case "system":
			if str(event["subtype"]) == "init" {
				result.Session = str(event["session_id"])
			}
		case "result":
			if claude {
				streamError = flag(event["is_error"])
				result.Summary = fallback(str(event["result"]), result.Summary)
				if streamError && str(event["result"]) == "" {
					result.Summary = fallback(str(event["subtype"]), "error")
				}
			}
		case "thread.started":
			result.Session = str(event["thread_id"])
		case "item.completed":
			item := obj(event["item"])
			if str(item["type"]) == "agent_message" {
				result.Summary = fallback(str(item["text"]), result.Summary)
			}
		case "turn.completed":
			streamError = false
		case "turn.failed", "error":
			streamError = true
			result.Summary = fallback(str(obj(event["error"])["message"]), str(event["message"]), str(event["type"]))
		}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var ticks <-chan time.Time
	if !claude {
		ticker := time.NewTicker(time.Duration(c.UsagePollSeconds) * time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	meterCtx, cancelMeter := context.WithCancel(ctx)
	defer cancelMeter()
	type probeResult struct {
		usage usageSnapshot
		err   error
	}
	var poll <-chan probeResult
	var exitDone bool
	var drain <-chan time.Time
	var stopGrace <-chan time.Time
	stopReason := ""
	var exitErr error
	ctxDone := ctx.Done()
	stopRun := func(reason string) {
		if stopReason != "" {
			return
		}
		stopReason = reason
		cancelMeter()
		signalProcess(cmd, false)
		stopGrace = time.After(10 * time.Second)
		note("stopping", object{"reason": reason, "spent": roundPercent(tracker.spent)})
	}
	for !exitDone || lines != nil {
		select {
		case line, ok := <-lines:
			if ok {
				take(line)
			} else {
				lines = nil
			}
		case err := <-exited:
			exitDone, exitErr = true, err
			signalProcess(cmd, false)
			drain = time.After(5 * time.Second)
		case <-drain:
			signalProcess(cmd, true)
			_ = read.Close()
			drain = nil
		case <-stopGrace:
			signalProcess(cmd, true)
			stopGrace = nil
		case <-ticks:
			if poll == nil && !exitDone && stopReason == "" {
				ch := make(chan probeResult, 1)
				poll = ch
				go func() {
					reading, err := probe(meterCtx, spec.Agent, config)
					ch <- probeResult{usage: reading, err: err}
				}()
			}
		case reading := <-poll:
			poll = nil
			if reading.err == nil && reading.usage.rejected {
				observe(reading.usage)
			} else if reading.err != nil || reading.usage.reading(window) == nil {
				result.Summary = fmt.Sprintf("lost %s's %s usage reading", spec.Agent, window.label())
				stopRun("unmetered")
			} else {
				observe(reading.usage)
			}
		case <-timer.C:
			if !exitDone {
				stopRun(expiry)
			}
		case <-ctxDone:
			ctxDone = nil
			stopRun("interrupted")
		}
		switch {
		case usage.rejected:
			stopRun("limit_reached")
		case roundPercent(tracker.spent) >= budget:
			stopRun("budget_spent")
		}
	}
	code := 0
	if exitErr != nil {
		var failure *exec.ExitError
		code = -1
		if errors.As(exitErr, &failure) {
			code = failure.ExitCode()
		}
	}
	result.ExitCode = &code
	cancelMeter()
	if !claude && stopReason != "limit_reached" && stopReason != "unmetered" && ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			if reading, err := probe(ctx, spec.Agent, config); err == nil {
				observe(reading)
			}
		}
	}
	if stopReason != "" {
		return finish(stopReason)
	}
	if code == 0 && !streamError {
		return finish("done")
	}
	if usage.rejected {
		return finish("limit_reached")
	}
	return finish("failed")
}
