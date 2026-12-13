package gremlin

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestExistingFiles(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	configToml := "default_budget_percent = 3\ntrusted_organizers = [\"user@example.net\"]\n[calendar]\nprovider = \"ics\"\n[agents.codex]\nmodel = \"test-model\"\n"
	if err := os.WriteFile(configPath(), []byte(configToml), 0600); err != nil {
		t.Fatal(err)
	}
	conf, err := loadConfig(true)
	if err != nil {
		t.Fatal(err)
	}
	if conf.DefaultBudget != 3 || conf.BudgetWindow != weeklyWindow || conf.MaxParallelSlots != 1 || conf.Agents["codex"].Command != "codex" || len(conf.Agents["codex"].Args) == 0 || conf.Agents["codex"].Model != "test-model" || len(conf.Trusted) != 1 {
		t.Fatalf("unexpected config: %+v", conf)
	}
	tasksToml := "[[tasks]]\nid = \"abc123\"\nprompt = \"\"\"\nFirst line\nSecond line\"\"\"\n"
	if err := os.WriteFile(taskPath(), []byte(tasksToml), 0600); err != nil {
		t.Fatal(err)
	}
	tasks, err := loadTasks()
	if err != nil {
		t.Fatal(err)
	}
	if tasks.find("abc") != 0 || tasks.Tasks[0].Prompt != "First line\nSecond line" {
		t.Fatalf("unexpected tasks: %+v", tasks)
	}
	slotKey := "event@2026-12-12T14:00:00+00:00"
	saved := fmt.Sprintf("{\"slots\":{%q:{\"end\":\"2026-12-12T15:00:00+00:00\",\"spent\":2,\"stopped\":null,\"paused_until\":null,\"ran\":[]}},\"usage\":{\"claude\":{\"at\":4,\"resets_at\":null,\"percent\":15}}}", slotKey)
	if err := writePrivate(statePath(), []byte(saved)); err != nil {
		t.Fatal(err)
	}
	state, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	event := slot{UID: "event", Start: time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)}
	if event.key() != slotKey || state.Slots[event.key()].Spent != 2 || *state.Usage["claude"].Percent != 15 {
		t.Fatalf("unexpected state: %+v", state)
	}
}

const recurringFeed = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Gremlin test//EN\r\n" +
	"BEGIN:VEVENT\r\nUID:daily\r\nDTSTART:20261212T140000Z\r\nDTEND:20261212T150000Z\r\n" +
	"RRULE:FREQ=DAILY;COUNT=4\r\nEXDATE:20261213T140000Z\r\nSUMMARY:gremlin\r\n" +
	"DESCRIPTION:Refresh the screenshots\\nbudget: 2%\\nagent: codex\r\nORGANIZER:mailto:owner@example.net\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:daily\r\nRECURRENCE-ID:20261214T140000Z\r\nDTSTART:20261214T160000Z\r\n" +
	"DTEND:20261214T170000Z\r\nSUMMARY:gremlin: Moved task\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:daily\r\nRECURRENCE-ID:20261215T140000Z\r\nSTATUS:CANCELLED\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestCalendarOccurrencesAndTrust(t *testing.T) {
	start := time.Date(2026, 12, 12, 14, 30, 0, 0, time.UTC)
	events, err := parseICS(recurringFeed, start, start.AddDate(0, 0, 4))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Start.Hour() != 16 {
		t.Fatalf("unexpected occurrences: %+v", events)
	}
	plan := parsePlan(events[0], "gremlin")
	if plan.Task != "Refresh the screenshots" || plan.Budget == nil || *plan.Budget != 2 || plan.Agent != "codex" {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if events[0].trusted(config{}) || !events[0].trusted(config{Trusted: []string{"OWNER@example.net"}}) {
		t.Fatal("organizer trust check failed")
	}
	if got := parsePlan(events[1], "gremlin").Task; got != "Moved task" {
		t.Fatalf("unexpected title task: %s", got)
	}
}

func TestCalDAVDiscoveryAndQuery(t *testing.T) {
	xmlResponse := func(content string) string {
		return "<d:multistatus xmlns:d=\"DAV:\" xmlns:c=\"urn:ietf:params:xml:ns:caldav\">" + content + "</d:multistatus>"
	}
	response := func(href, props string) string {
		return "<d:response><d:href>" + href + "</d:href><d:propstat><d:prop>" + props + "</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>"
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "owner" || password != "test" {
			http.Error(w, "Unauthorized", 401)
			return
		}
		if contentType := r.Header.Get("Content-Type"); contentType != "application/xml" {
			t.Errorf("DAV request Content-Type = %q, want application/xml", contentType)
		}
		var body string
		switch r.Method + " " + r.URL.Path {
		case "PROPFIND /":
			body = response("/", "<d:current-user-principal><d:href>/owner/</d:href></d:current-user-principal>")
		case "PROPFIND /owner/":
			body = response("/owner/", "<c:calendar-home-set><d:href>/calendar/</d:href></c:calendar-home-set>")
		case "PROPFIND /calendar/":
			body = response("/calendar/tasks/", "<d:displayname>Tasks</d:displayname><d:resourcetype><c:calendar/></d:resourcetype>")
		case "REPORT /calendar/tasks/":
			data, _ := io.ReadAll(r.Body)
			if !strings.Contains(string(data), "<c:expand") {
				t.Error("missing recurrence expansion request")
			}
			body = response("/calendar/tasks/daily.ics", "<c:calendar-data><![CDATA["+recurringFeed+"]]></c:calendar-data>")
		default:
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusMultiStatus)
		fmt.Fprint(w, xmlResponse(body))
	}))
	defer server.Close()
	start := time.Date(2026, 12, 12, 14, 30, 0, 0, time.UTC)
	events, err := calendarEvents(context.Background(), calendarConfig{Provider: "caldav", URL: server.URL, Calendar: "tasks", Username: "owner", Password: "test"}, start, start.AddDate(0, 0, 4))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("unexpected events: %+v", events)
	}
}

func TestUsageReset(t *testing.T) {
	old, new := 90.0, 2.0
	tracker := usageTracker{}
	tracker.observe(&rate{Percent: &old, Resets: 10000})
	tracker.observe(&rate{Percent: &new, Resets: 90000})
	if tracker.spent != 2 {
		t.Fatalf("spent %g after reset, want 2", tracker.spent)
	}
}

func TestAgentSubprocess(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	t.Setenv("GREMLIN_TEST_AGENT", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := "\"" + strings.ReplaceAll(executable, "\\", "\\\\") + "\" -test.run=^TestAgentFixture$ --"
	cfg := config{MaxTaskMinutes: 1, UsagePollSeconds: 1, Agents: map[string]agentConfig{"claude": {Command: command}, "codex": {Command: command}}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	codex, err := probe(ctx, "codex", cfg.Agents["codex"])
	if err != nil || codex.weekly == nil || *codex.weekly.Percent != 27 || codex.fiveHour == nil || *codex.fiveHour.Percent != 3 {
		t.Fatalf("Codex probe: %+v, %v", codex, err)
	}
	spec := taskSpec{task: task{ID: "abc123", Prompt: "fixture prompt", Agent: "claude", Workdir: t.TempDir()}}
	baseline, err := probe(ctx, "claude", cfg.Agents["claude"])
	if err != nil {
		t.Fatal(err)
	}
	for window, spent := range map[usageWindow]float64{weeklyWindow: 3, fiveHourWindow: 6} {
		result, err := runAgent(ctx, cfg, spec, 2, window, nil, baseline)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != "budget_spent" || result.Spent != spent || result.Window != window {
			t.Fatalf("unexpected %s result: %+v", window, result)
		}
		log, err := os.ReadFile(result.Log)
		if err != nil || !strings.Contains(string(log), "gremlin.stopping") {
			t.Fatalf("unexpected log: %s, %v", log, err)
		}
	}
	unsupported, err := runAgent(ctx, cfg, spec, 2, fiveHourWindow, nil, usageSnapshot{weekly: baseline.weekly})
	if err != nil || unsupported.Status != "unmetered" || unsupported.ExitCode != nil {
		t.Fatalf("agent with a missing selected limit should not start: %+v, %v", unsupported, err)
	}
}

func TestAgentFixture(t *testing.T) {
	if os.Getenv("GREMLIN_TEST_AGENT") != "1" {
		return
	}
	if os.Args[len(os.Args)-1] == "app-server" {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var event object
			_ = json.Unmarshal(scanner.Bytes(), &event)
			switch str(event["method"]) {
			case "initialize":
				fmt.Println("{\"id\":1,\"result\":{}}")
			case "account/rateLimits/read":
				fmt.Println("{\"id\":2,\"result\":{\"rateLimits\":{\"primary\":{\"usedPercent\":3,\"windowDurationMins\":300},\"secondary\":{\"usedPercent\":27,\"windowDurationMins\":10080}}}}")
				os.Exit(0)
			}
		}
		os.Exit(1)
	}
	prompt, _ := io.ReadAll(os.Stdin)
	if strings.Contains(string(prompt), "Reply with the single word: ok") {
		fmt.Println("{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"rateLimitType\":\"seven_day\",\"utilization\":0.10}}")
		fmt.Println("{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"rateLimitType\":\"five_hour\",\"utilization\":0.20}}")
		os.Exit(0)
	}
	taskID := os.Getenv("GREMLIN_TASK")
	if !strings.Contains(string(prompt), "fixture prompt") || (taskID != "abc123" && taskID != "calendar") {
		os.Exit(2)
	}
	fmt.Println("{\"type\":\"rate_limit_event\",\"rate_limit_info\":{\"unifiedWindows\":{\"seven_day\":{\"utilization\":0.13},\"five_hour\":{\"utilization\":0.26}}}}")
	if control := os.Getenv("GREMLIN_TEST_PARALLEL"); control != "" {
		name := strings.TrimPrefix(os.Getenv("GREMLIN_SLOT"), "gremlin: fixture prompt ")
		if err := os.WriteFile(filepath.Join(control, name+".started"), nil, 0600); err != nil {
			os.Exit(1)
		}
		for {
			if _, err := os.Stat(filepath.Join(control, name+".release")); err == nil {
				os.Exit(0)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	time.Sleep(20 * time.Second)
	os.Exit(0)
}

func TestParallelSlots(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	t.Setenv("GREMLIN_TEST_AGENT", "1")
	control := t.TempDir()
	t.Setenv("GREMLIN_TEST_PARALLEL", control)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := "\"" + strings.ReplaceAll(executable, "\\", "\\\\") + "\" -test.run=^TestAgentFixture$ --"
	feedPath := filepath.Join(control, "calendar.ics")
	start := time.Now().UTC().Add(-time.Minute)
	writeFeed := func(names ...string) {
		t.Helper()
		var feed strings.Builder
		feed.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Gremlin test//EN\r\n")
		for _, name := range names {
			fmt.Fprintf(&feed, "BEGIN:VEVENT\r\nUID:%s\r\nDTSTART:%s\r\nDTEND:%s\r\nSUMMARY:gremlin: fixture prompt %s\r\nEND:VEVENT\r\n",
				name, start.Format("20060102T150405Z"), start.Add(time.Hour).Format("20060102T150405Z"), name)
		}
		feed.WriteString("END:VCALENDAR\r\n")
		if err := writePrivate(feedPath, []byte(feed.String())); err != nil {
			t.Fatal(err)
		}
	}
	writeFeed("first")
	c := config{
		Agent: "claude", Agents: map[string]agentConfig{"claude": {Command: command}},
		Keyword: "gremlin", Workdir: t.TempDir(), BudgetWindow: weeklyWindow, WeeklyCeiling: 100,
		DefaultBudget: 10, MaxTaskMinutes: 1, MaxParallelSlots: 2,
		Calendar: calendarConfig{Provider: "ics", URL: feedPath},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	events, err := activeSlots(ctx, c, false)
	if err != nil || len(events) != 1 {
		t.Fatalf("initial events = %v, err = %v", events, err)
	}
	s, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	runner := slotRunner{state: &s}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = runner.runParallel(ctx, c, events, 25*time.Millisecond)
	}()
	defer func() { cancel(); <-done }()
	waitForStart := func(name string) {
		t.Helper()
		for {
			if _, err := os.Stat(filepath.Join(control, name+".started")); err == nil {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s did not start: %v", name, ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	release := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(control, name+".release"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	waitForStart("first")
	writeFeed("first", "second", "third")
	waitForStart("second")
	if _, err := os.Stat(filepath.Join(control, "third.started")); !os.IsNotExist(err) {
		t.Fatalf("third slot should wait for capacity, stat returned %v", err)
	}
	release("first")
	waitForStart("third")
	release("second")
	release("third")
	<-done
	if runErr != nil || ctx.Err() != nil {
		t.Fatalf("parallel slots: %v, context: %v", runErr, ctx.Err())
	}
	persisted, err := loadState()
	if err != nil {
		t.Fatal(err)
	}
	for key, record := range persisted.Slots {
		wantSpent := 3.0
		if strings.HasPrefix(key, "third@") {
			wantSpent = 0 // The account reading is unchanged since the first slot finished.
		}
		if !record.CalendarDone || record.Spent != wantSpent {
			t.Fatalf("unexpected progress: %+v", record)
		}
	}
	history, err := os.ReadFile(historyPath())
	if err != nil || len(persisted.Slots) != 3 || strings.Count(string(history), "\n") != 3 {
		t.Fatalf("expected three distinct runs, history = %q, err = %v", history, err)
	}
}

func TestBudgetWindowForSlot(t *testing.T) {
	plan := parsePlan(slot{Description: "Fix the tests\nbudget: 5%\nbudget_window: 5h"}, "gremlin")
	c := config{BudgetWindow: weeklyWindow}
	if plan.Task != "Fix the tests" || budgetWindowFor(c, plan, nil) != fiveHourWindow {
		t.Fatalf("unexpected five-hour plan: %+v", plan)
	}
	for _, record := range []*slotProgress{{BudgetWindow: weeklyWindow}, {Spent: 2}} {
		if budgetWindowFor(c, plan, record) != weeklyWindow {
			t.Fatalf("existing weekly usage was reclassified: %+v", record)
		}
	}
	d := defaults()
	d["budget_window"] = "5h"
	loaded, err := decodeConfig(d)
	if err != nil || loaded.BudgetWindow != fiveHourWindow {
		t.Fatalf("unexpected config window %q: %v", loaded.BudgetWindow, err)
	}
}

func TestCodexUsageKeepsAccountRejection(t *testing.T) {
	usage := codexUsage(object{
		"primary":   map[string]any{"windowDurationMins": 10080.0, "usedPercent": 23.0, "resetsAt": 20000.0},
		"secondary": map[string]any{"windowDurationMins": 300.0, "usedPercent": 100.0, "resetsAt": 12000.0},
	})
	if usage.weekly == nil || *usage.weekly.Percent != 23 || !usage.rejected || usage.retry != 12000 {
		t.Fatalf("missing short-window rejection while metering weekly usage: %+v", usage)
	}
	missing := codexUsage(object{"primary": map[string]any{"windowDurationMins": 10080.0, "usedPercent": 23.0}})
	if missing.reading(fiveHourWindow) != nil {
		t.Fatal("weekly usage was used as a five-hour reading")
	}
}

func TestRunnerLock(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	file, err := lock(runnerLockPath())
	if err != nil || file == nil {
		t.Fatalf("first lock: %v", err)
	}
	defer file.Close()
	other, err := lock(runnerLockPath())
	if err != nil || other != nil {
		t.Fatalf("second lock: %v, %v", other, err)
	}
}

func TestCronEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cron is not used on Windows")
	}
	t.Setenv("GREMLIN_HOME", filepath.Join(t.TempDir(), "with 'quotes'"))
	line, err := cronEntry("/tmp/gremlin", "/tmp/100% log", 15)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(line, "*/15 ") || !strings.Contains(line, "100\\% log") || !strings.HasSuffix(line, cronMarker) {
		t.Fatalf("unexpected cron line: %s", line)
	}
}
