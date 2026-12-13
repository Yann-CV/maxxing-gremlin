package gremlin

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (fn transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestAPICalendarsAndRefresh(t *testing.T) {
	t.Setenv("GREMLIN_HOME", t.TempDir())
	now := time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC)
	google := calendarConfig{Provider: "google", ClientID: "id", ClientSecret: "secret", Calendar: "shared/calendar"}
	microsoft := calendarConfig{Provider: "microsoft"}
	if err := saveJSON(tokenPath(google), object{"access_token": "old", "refresh_token": "legacy", "expires_at": 1}); err != nil {
		t.Fatal(err)
	}
	if err := saveJSON(tokenPath(microsoft), object{"access_token": "microsoft", "expires_at": time.Now().Add(time.Hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	previous := httpClient
	t.Cleanup(func() { httpClient = previous })
	httpClient = &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			if err := r.ParseForm(); err != nil {
				return nil, err
			}
			if r.Method != "POST" || r.Form.Get("refresh_token") != "legacy" || r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("client_secret") != "secret" {
				return nil, fmt.Errorf("unexpected refresh request: %s", r.Method)
			}
			body = "{\"access_token\":\"google\",\"expires_in\":3600}"
		case "www.googleapis.com":
			if r.Header.Get("Authorization") != "Bearer google" || !strings.Contains(r.URL.EscapedPath(), "shared%2Fcalendar") || r.URL.Query().Get("singleEvents") != "true" {
				return nil, fmt.Errorf("unexpected Google request: %s", r.URL)
			}
			if r.URL.Query().Get("pageToken") == "" {
				body = "{\"items\":[{\"id\":\"cancelled\",\"status\":\"cancelled\"}],\"nextPageToken\":\"page2\"}"
			} else {
				body = "{\"items\":[{\"id\":\"google-id\",\"summary\":\"gremlin: update docs\",\"start\":{\"dateTime\":\"2026-12-12T14:00:00Z\"},\"end\":{\"dateTime\":\"2026-12-12T15:00:00Z\"},\"organizer\":{\"self\":true}}]}"
			}
		case "graph.microsoft.com":
			if r.Header.Get("Authorization") != "Bearer microsoft" || !strings.Contains(r.Header.Get("Prefer"), "UTC") {
				return nil, fmt.Errorf("unexpected Graph request: %s", r.URL)
			}
			if r.URL.Query().Get("page") == "2" {
				body = "{\"value\":[{\"iCalUId\":\"graph-uid\",\"subject\":\"gremlin\",\"body\":{\"content\":\"Update docs\"},\"start\":{\"dateTime\":\"2026-12-12T14:00:00.0000000\"},\"end\":{\"dateTime\":\"2026-12-12T15:00:00.0000000\"},\"isOrganizer\":false,\"organizer\":{\"emailAddress\":{\"address\":\"guest@example.net\"}}}]}"
			} else {
				body = "{\"value\":[],\"@odata.nextLink\":\"https://graph.microsoft.com/v1.0/me/calendarView?page=2\"}"
			}
		default:
			return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	googleEvents, err := calendarEvents(context.Background(), google, now, now.Add(time.Hour))
	if err != nil || len(googleEvents) != 1 || googleEvents[0].UID != "google-id" || !googleEvents[0].trusted(config{}) {
		t.Fatalf("Google events: %+v, %v", googleEvents, err)
	}
	var stored object
	if err := readJSON(tokenPath(google), &stored); err != nil || str(stored["refresh_token"]) != "legacy" || str(stored["access_token"]) != "google" {
		t.Fatalf("refreshed token was not saved: %v", err)
	}
	graphEvents, err := calendarEvents(context.Background(), microsoft, now, now.Add(time.Hour))
	if err != nil || len(graphEvents) != 1 || graphEvents[0].UID != "graph-uid" || graphEvents[0].trusted(config{}) {
		t.Fatalf("Microsoft events: %+v, %v", graphEvents, err)
	}
}
