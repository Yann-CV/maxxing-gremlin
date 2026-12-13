package gremlin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	ical "github.com/emersion/go-ical"
)

const (
	calendarLogStart = "--- Begin Gremlin run log "
	calendarLogEnd   = "--- End Gremlin run log ---"
)

var (
	calendarLogBlock = regexp.MustCompile("(?ms)^" + calendarLogStart + "[a-f0-9]{24} ---[ \t]*\\r?\\n.*?^" + calendarLogEnd + "[ \t]*(?:\\r?\\n|$)")
	htmlBodyEnd      = regexp.MustCompile("(?i)</body\\s*>")
)

type calendarRunLog struct {
	Provider   string
	Calendar   string
	EventID    string
	UID        string
	Start      time.Time
	Recurrence time.Time
	ID         string
	Text       string
}

func newCalendarRunLog(c calendarConfig, event slot, spec taskSpec, result runResult) (calendarRunLog, bool) {
	if !c.WriteRunLog || c.Provider == "ics" || event.EventID == "" {
		return calendarRunLog{}, false
	}
	id := sha256.Sum256([]byte(result.Log))
	summary := strings.Join(strings.Fields(result.Summary), " ")
	if len([]rune(summary)) > 2000 {
		summary = truncate(summary, 1997) + "..."
	}
	builder := strings.Builder{}
	fmt.Fprintf(&builder, "Gremlin run log\n%s to %s\n%s · %s · %s\nUsage spent: %g%% of the %s limit\n",
		result.Started.Format(time.RFC3339), result.Ended.Format(time.RFC3339),
		spec.label(), spec.Agent, result.Status, result.Spent, result.Window.label())
	if summary != "" {
		fmt.Fprintf(&builder, "Summary: %s\n", summary)
	}
	fmt.Fprintf(&builder, "Local log: %s", filepath.Base(result.Log))
	return calendarRunLog{
		Provider: c.Provider, Calendar: c.Calendar, EventID: event.EventID, UID: event.UID,
		Start: event.Start, Recurrence: event.Recurrence, ID: fmt.Sprintf("%x", id[:12]), Text: builder.String(),
	}, true
}

func (entry calendarRunLog) appendTo(description string, rich bool) (string, bool) {
	marker := calendarLogStart + entry.ID + " ---"
	if strings.Contains(description, marker) {
		return description, false
	}
	if !rich {
		return description + "\n\n" + marker + "\n" + entry.Text + "\n" + calendarLogEnd, true
	}
	block := "<br>\n<p>" + marker + "</p>\n<pre>" + html.EscapeString(entry.Text) + "</pre>\n<p>" + calendarLogEnd + "</p>\n"
	if endings := htmlBodyEnd.FindAllStringIndex(description, -1); len(endings) != 0 {
		end := endings[len(endings)-1][0]
		return description[:end] + block + description[end:], true
	}
	return description + block, true
}

func writeCalendarLog(ctx context.Context, c calendarConfig, entry calendarRunLog) error {
	switch c.Provider {
	case "google", "microsoft":
		return writeAPICalendarLog(ctx, c, entry)
	case "caldav":
		return writeCalDAVLog(ctx, c, entry)
	default:
		return errors.New("calendar provider does not support event updates")
	}
}

func writeAPICalendarLog(ctx context.Context, c calendarConfig, entry calendarRunLog) error {
	access, err := accessToken(ctx, c)
	if err != nil {
		return err
	}
	google := c.Provider == "google"
	var address string
	if google {
		address = "https://www.googleapis.com/calendar/v3/calendars/" + url.PathEscape(fallback(entry.Calendar, "primary")) + "/events/" + url.PathEscape(entry.EventID)
	} else {
		address = "https://graph.microsoft.com/v1.0/me"
		if entry.Calendar != "" {
			address += "/calendars/" + url.PathEscape(entry.Calendar)
		}
		address += "/events/" + url.PathEscape(entry.EventID)
	}
	headers := map[string]string{"Authorization": "Bearer " + access}
	event, err := getJSON(ctx, address, headers)
	if err != nil {
		return err
	}
	if str(event["id"]) != entry.EventID || str(event["status"]) == "cancelled" || flag(event["isCancelled"]) || str(event["type"]) == "seriesMaster" {
		return errors.New("calendar event is missing, cancelled, or no longer refers to this occurrence")
	}
	var update object
	if google {
		if len(array(event["recurrence"])) != 0 {
			return errors.New("calendar event refers to a series rather than one occurrence")
		}
		description, changed := entry.appendTo(str(event["description"]), true)
		if !changed {
			return nil
		}
		update = object{"description": description}
		address += "?sendUpdates=none"
		headers["If-Match"] = str(event["etag"])
	} else {
		body := obj(event["body"])
		format := fallback(str(body["contentType"]), "text")
		content, changed := entry.appendTo(str(body["content"]), strings.EqualFold(format, "html"))
		if !changed {
			return nil
		}
		update = object{"body": object{"contentType": format, "content": content}}
		headers["If-Match"] = str(event["@odata.etag"])
	}
	if headers["If-Match"] == "" {
		delete(headers, "If-Match")
	}
	headers["Content-Type"] = "application/json"
	data, err := json.Marshal(update)
	if err != nil {
		return err
	}
	_, err = request(ctx, "PATCH", address, string(data), headers)
	if deniedCalendarUpdate(err) {
		return fmt.Errorf("event update requires calendar write permission; run gremlin login again: %w", err)
	}
	return err
}

func deniedCalendarUpdate(err error) bool {
	var failure *httpFailure
	return errors.As(err, &failure) && (strings.HasPrefix(failure.Status, "401") || strings.HasPrefix(failure.Status, "403"))
}

func writeCalDAVLog(ctx context.Context, c calendarConfig, entry calendarRunLog) error {
	base := c.URL
	if strings.HasPrefix(entry.Calendar, "http://") || strings.HasPrefix(entry.Calendar, "https://") {
		base = entry.Calendar
	}
	configured, err := url.Parse(base)
	if err != nil {
		return err
	}
	resource, err := url.Parse(entry.EventID)
	if err != nil {
		return err
	}
	if (resource.Scheme != "https" && resource.Scheme != "http") || resource.Scheme != configured.Scheme || resource.Host != configured.Host || resource.Host == "" || resource.User != nil {
		return errors.New("CalDAV event resource is outside the configured server")
	}
	password, err := calendarPassword(ctx, c)
	if err != nil {
		return err
	}
	headers := basicAuth(c.Username, password)
	raw, response, err := requestWithHeaders(ctx, "GET", entry.EventID, "", headers)
	if err != nil {
		return err
	}
	data, changed, err := updateICalendarLog(string(raw), entry)
	if err != nil || !changed {
		return err
	}
	etag := response.Get("ETag")
	if etag == "" || strings.HasPrefix(etag, "W/") {
		return errors.New("CalDAV server did not supply a strong event ETag")
	}
	headers["If-Match"] = etag
	headers["Content-Type"] = "text/calendar; charset=utf-8"
	_, err = request(ctx, "PUT", entry.EventID, data, headers)
	return err
}

func updateICalendarLog(raw string, entry calendarRunLog) (string, bool, error) {
	events, err := parseICS(raw, entry.Start, entry.Start.Add(time.Second))
	if err != nil {
		return "", false, err
	}
	index := slices.IndexFunc(events, func(s slot) bool {
		return s.UID == entry.UID && s.Start.Equal(entry.Start) && (entry.Recurrence.IsZero() || s.Recurrence.Equal(entry.Recurrence))
	})
	if index < 0 {
		return "", false, errors.New("CalDAV occurrence is missing or its start time has changed")
	}
	s := events[index]
	description, changed := entry.appendTo(s.Description, false)
	if !changed {
		return "", false, nil
	}
	calendar, err := ical.NewDecoder(strings.NewReader(raw)).Decode()
	if err != nil {
		return "", false, err
	}
	var master, target *ical.Component
	for _, event := range calendar.Events() {
		uid, err := event.Props.Text("UID")
		if err != nil || uid != s.UID {
			continue
		}
		recurrence, err := event.Props.DateTime("RECURRENCE-ID", time.Local)
		if err != nil {
			return "", false, err
		}
		if recurrence.IsZero() {
			master = event.Component
		} else if recurrence.Equal(s.Recurrence) {
			target = event.Component
			break
		}
	}
	if target == nil {
		if master == nil {
			return "", false, errors.New("CalDAV event component is missing")
		}
		target = master
		if !s.Recurrence.IsZero() {
			target = recurrenceException(master, s)
			calendar.Children = append(calendar.Children, target)
		}
	}
	target.Props.SetText("DESCRIPTION", description)
	var output strings.Builder
	if err := ical.NewEncoder(&output).Encode(calendar); err != nil {
		return "", false, err
	}
	return output.String(), true, nil
}

func recurrenceException(master *ical.Component, s slot) *ical.Component {
	target := ical.NewComponent(ical.CompEvent)
	target.Children = master.Children
	for key, properties := range master.Props {
		switch key {
		case "RRULE", "RDATE", "EXDATE", "EXRULE", "DURATION", "DTSTART", "DTEND":
			continue
		}
		target.Props[key] = slices.Clone(properties)
	}
	start := master.Props.Get("DTSTART")
	for key, value := range map[string]time.Time{"RECURRENCE-ID": s.Recurrence, "DTSTART": s.Start, "DTEND": s.End} {
		prop := ical.NewProp(key)
		switch {
		case len(start.Value) == 8:
			prop.SetDate(value.In(s.Start.Location()))
		case start.Params.Get("TZID") != "":
			prop.SetDateTime(value.In(s.Start.Location()))
		case strings.HasSuffix(start.Value, "Z"):
			prop.SetDateTime(value.UTC())
		default:
			prop.Value = value.In(s.Start.Location()).Format("20060102T150405")
		}
		target.Props.Set(prop)
	}
	return target
}
