package gremlin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCalendarLogKeepsPromptAndBudget(t *testing.T) {
	entry := calendarRunLog{ID: "bb22dd44ff66aa88cc00ee11", Text: "Summary: finished <script> and gremlin"}
	for _, tc := range []struct {
		description string
		rich        bool
	}{
		{"Fix the tests\nbudget: 5%", false},
		{"<html><body><p>Fix the tests</p><p>budget: 5%</p></body></html>", true},
	} {
		description, changed := entry.appendTo(tc.description, tc.rich)
		if !changed || !strings.Contains(description, "Gremlin run log") {
			t.Fatalf("log missing from %q", description)
		}
		if tc.rich && (strings.Contains(description, "<script>") || !strings.HasSuffix(description, "</body></html>")) {
			t.Fatalf("invalid HTML update: %q", description)
		}
		if _, changed := entry.appendTo(description, tc.rich); changed {
			t.Fatal("same run was appended twice")
		}
		event := slot{Description: description}
		if event.matches("gremlin") {
			t.Fatalf("a run log made an unrelated event match: %q", taskDescription(description))
		}
		plan := parsePlan(event, "gremlin")
		if plan.Task != "Fix the tests" || plan.Budget == nil || *plan.Budget != 5 {
			t.Fatalf("calendar log changed the plan: %+v", plan)
		}
	}
}

func TestAPICalendarWriteBack(t *testing.T) {
	for _, provider := range []string{"google", "microsoft"} {
		t.Run(provider, func(t *testing.T) {
			t.Setenv("GREMLIN_HOME", t.TempDir())
			c := calendarConfig{Provider: provider, Calendar: "calendar", WriteRunLog: true}
			if err := saveJSON(tokenPath(c), object{"access_token": "test-token", "expires_at": time.Now().Add(time.Hour).Unix()}); err != nil {
				t.Fatal(err)
			}
			entry := calendarRunLog{
				Provider: provider, Calendar: "calendar", EventID: "instance-id", ID: "bb22dd44ff66aa88cc00ee11", Text: "status done",
			}
			original := "<html><body><p>User edited this text</p><!-- meeting blob --></body></html>"
			saved := original
			previous := httpClient
			t.Cleanup(func() { httpClient = previous })
			updates := 0
			httpClient = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				wantPath := "/calendar/v3/calendars/calendar/events/instance-id"
				if provider == "microsoft" {
					wantPath = "/v1.0/me/calendars/calendar/events/instance-id"
				}
				if r.URL.Path != wantPath || r.Header.Get("Authorization") != "Bearer test-token" {
					return nil, fmt.Errorf("unexpected event request: %s %s", r.Method, r.URL)
				}
				body := "{}"
				switch r.Method {
				case "GET":
					result := object{"id": "instance-id", "etag": "\"revision\"", "description": saved}
					if provider == "microsoft" {
						result = object{"id": "instance-id", "@odata.etag": "\"revision\"", "type": "occurrence", "body": object{"content": saved, "contentType": "html"}}
					}
					raw, _ := json.Marshal(result)
					body = string(raw)
				case "PATCH":
					updates++
					if r.Header.Get("If-Match") != "\"revision\"" {
						return nil, fmt.Errorf("update was unconditional")
					}
					var update object
					if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
						return nil, err
					}
					if len(update) != 1 {
						return nil, fmt.Errorf("updated fields beyond the description")
					}
					saved = str(update["description"])
					if provider == "microsoft" {
						saved = str(obj(update["body"])["content"])
					} else if r.URL.Query().Get("sendUpdates") != "none" {
						return nil, fmt.Errorf("Google notifications were not suppressed")
					}
				default:
					return nil, fmt.Errorf("unexpected method %s", r.Method)
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			for i := 0; i < 2; i++ {
				if err := writeCalendarLog(context.Background(), c, entry); err != nil {
					t.Fatal(err)
				}
			}
			if updates != 1 || !strings.Contains(saved, "User edited this text</p><!-- meeting blob -->") || !strings.Contains(saved, entry.Text) {
				t.Fatalf("unexpected updates (%d): %s", updates, saved)
			}
		})
	}
}

func TestCalDAVWriteBackCreatesOneRecurringException(t *testing.T) {
	var mu sync.Mutex
	raw := strings.ReplaceAll(recurringFeed, "BEGIN:VEVENT\r\n", "BEGIN:VEVENT\r\nDTSTAMP:20261212T120000Z\r\n")
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/calendar/daily.ics" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case "GET":
			w.Header().Set("ETag", "\"revision\"")
			fmt.Fprint(w, raw)
		case "PUT":
			writes++
			if r.Header.Get("If-Match") != "\"revision\"" {
				t.Error("CalDAV update was unconditional")
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			raw = string(body)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()
	start := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	entry := calendarRunLog{
		Provider: "caldav", EventID: server.URL + "/calendar/daily.ics", UID: "daily",
		Start: start, Recurrence: start, ID: "bb22dd44ff66aa88cc00ee11", Text: "status done",
	}
	c := calendarConfig{Provider: "caldav", URL: server.URL, WriteRunLog: true}
	for i := 0; i < 2; i++ {
		if err := writeCalendarLog(context.Background(), c, entry); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	events, err := parseICS(raw, start, start.AddDate(0, 0, 4))
	if err != nil || len(events) != 2 || writes != 1 {
		t.Fatalf("unexpected recurrence update: %d writes, %+v, %v", writes, events, err)
	}
	for _, event := range events {
		if event.Start.Equal(start) != strings.Contains(event.Description, entry.Text) {
			t.Fatalf("wrong occurrence updated: %+v", event)
		}
	}
	if !strings.Contains(raw, "RRULE:FREQ=DAILY;COUNT=4") {
		t.Fatal("series definition was removed")
	}
}

func TestTickRetriesCalendarLogWithoutRerunningTask(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	t.Setenv("GREMLIN_TEST_AGENT", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := "\"" + strings.ReplaceAll(executable, "\\", "\\\\") + "\" -test.run=^TestAgentFixture$ --"
	now := time.Now().UTC()
	raw := fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Gremlin test//EN\r\nBEGIN:VEVENT\r\nUID:active\r\nDTSTAMP:%s\r\nSUMMARY:gremlin\r\nDTSTART:%s\r\nDTEND:%s\r\nDESCRIPTION:fixture prompt\\nbudget: 2%%\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
		now.Format("20060102T150405Z"),
		now.Add(-time.Minute).Format("20060102T150405Z"), now.Add(time.Hour).Format("20060102T150405Z"))
	var mu sync.Mutex
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "REPORT /calendar/":
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, "<d:multistatus xmlns:d=\"DAV:\" xmlns:c=\"urn:ietf:params:xml:ns:caldav\"><d:response><d:href>/calendar/active.ics</d:href><d:propstat><d:prop><c:calendar-data><![CDATA[%s]]></c:calendar-data></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>", raw)
		case "GET /calendar/active.ics":
			w.Header().Set("ETag", "\"etag\"")
			fmt.Fprint(w, raw)
		case "PUT /calendar/active.ics":
			writes++
			if writes == 1 {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			raw = string(body)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := config{
		Agent: "claude", Agents: map[string]agentConfig{"claude": {Command: command}},
		Keyword: "gremlin", Workdir: t.TempDir(), BudgetWindow: weeklyWindow, WeeklyCeiling: 100,
		MaxTaskMinutes: 1, UsagePollSeconds: 1, Calendar: calendarConfig{
			Provider: "caldav", URL: server.URL, Calendar: server.URL + "/calendar/", WriteRunLog: true,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tick(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	s, err := loadState()
	if err != nil || len(s.PendingCalendarLogs) != 1 {
		t.Fatalf("failed update should remain queued: %+v, %v", s.PendingCalendarLogs, err)
	}
	if err := tick(ctx, c, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	attempts := writes
	mu.Unlock()
	if attempts != 1 {
		t.Fatalf("dry run retried a queued update: %d attempts", attempts)
	}
	if err := tick(ctx, c, false); err != nil {
		t.Fatal(err)
	}
	s, err = loadState()
	if err != nil || len(s.PendingCalendarLogs) != 0 {
		t.Fatalf("published log should leave the queue: %+v, %v", s.PendingCalendarLogs, err)
	}
	history, err := os.ReadFile(historyPath())
	if err != nil || strings.Count(string(history), "\n") != 1 {
		t.Fatalf("task ran more than once: %s, %v", history, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if writes != 2 || !strings.Contains(raw, "budget_spent") {
		t.Fatalf("unexpected calendar result (%d writes): %s", writes, raw)
	}
}
