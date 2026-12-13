package gremlin

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	ical "github.com/emersion/go-ical"
	"github.com/teambition/rrule-go"
)

type object map[string]any

func obj(v any) object     { m, _ := v.(map[string]any); return m }
func str(v any) string     { s, _ := v.(string); return s }
func flag(v any) bool      { b, _ := v.(bool); return b }
func number(v any) float64 { n, _ := v.(float64); return n }
func array(v any) []any    { a, _ := v.([]any); return a }

type slot struct {
	UID, Title, Description, Organizer string
	Start, End                         time.Time
	Mine                               *bool
	EventID                            string
	Recurrence                         time.Time
}

func (s slot) key() string {
	return s.UID + "@" + s.Start.UTC().Format("2006-01-02T15:04:05.999999-07:00")
}
func (s slot) active(at time.Time) bool { return !s.Start.After(at) && s.End.After(at) }
func (s slot) matches(keyword string) bool {
	return strings.Contains(strings.ToLower(s.Title+"\n"+taskDescription(s.Description)), strings.ToLower(keyword))
}
func (s slot) trusted(c config) bool {
	if s.Mine != nil && *s.Mine {
		return true
	}
	organizer := strings.TrimSpace(s.Organizer)
	if organizer == "" {
		return s.Mine == nil
	}
	for _, own := range []string{c.Calendar.Email, c.Calendar.Username} {
		if strings.Contains(own, "@") && strings.EqualFold(organizer, strings.TrimSpace(own)) {
			return true
		}
	}
	for _, trusted := range c.Trusted {
		if strings.EqualFold(organizer, strings.TrimSpace(trusted)) {
			return true
		}
	}
	return false
}

type slotPlan struct {
	Task, Agent, Workdir, Model string
	Budget                      *float64
	BudgetWindow                usageWindow
	Warnings                    []string
}

var (
	directive    = regexp.MustCompile("(?i)^\\s*(budget|budget_window|agent|dir|workdir|cwd|folder|model)\\s*[:=]\\s*(.*?)\\s*$")
	budgetNumber = regexp.MustCompile("[0-9]+([.,][0-9]+)?")
	htmlTags     = regexp.MustCompile("<[a-zA-Z/][^>]*>")
	htmlBreaks   = regexp.MustCompile("(?i)<\\s*(br\\s*/?|/p|/div|/pre|/li|/h[0-9])\\s*>")
)

func taskDescription(text string) string {
	if htmlTags.MatchString(text) {
		text = htmlTags.ReplaceAllString(htmlBreaks.ReplaceAllString(text, "\n"), "")
	}
	return calendarLogBlock.ReplaceAllString(strings.ReplaceAll(html.UnescapeString(text), "\u00a0", " "), "")
}

func parsePlan(s slot, keyword string) slotPlan {
	text := taskDescription(s.Description)
	fields := map[string]string{}
	var body []string
	for _, line := range strings.Split(text, "\n") {
		match := directive.FindStringSubmatch(line)
		if len(match) == 0 {
			body = append(body, line)
			continue
		}
		key := strings.ToLower(match[1])
		switch key {
		case "cwd", "folder", "workdir":
			key = "dir"
		}
		fields[key] = match[2]
	}
	marker := regexp.QuoteMeta(keyword)
	prefix := regexp.MustCompile("(?i)^\\W*" + marker + "\\W*?\\s*[:–—-]\\s*")
	markerOnly := regexp.MustCompile("(?i)^\\W*" + marker + "\\W*$")
	text = strings.TrimSpace(strings.Join(body, "\n"))
	if head, tail, _ := strings.Cut(text, "\n"); markerOnly.MatchString(head) {
		text = strings.TrimSpace(tail)
	}
	text = strings.TrimSpace(prefix.ReplaceAllString(text, ""))
	if title := strings.TrimSpace(s.Title); text == "" && prefix.MatchString(title) {
		text = strings.TrimSpace(prefix.ReplaceAllString(title, ""))
	}
	p := slotPlan{Task: text, Agent: strings.ToLower(fields["agent"]), Workdir: fields["dir"], Model: fields["model"]}
	if raw, ok := fields["budget"]; ok {
		if match := budgetNumber.FindString(raw); match != "" {
			n, _ := strconv.ParseFloat(strings.ReplaceAll(match, ",", "."), 64)
			if n > 100 {
				p.Warnings = append(p.Warnings, fmt.Sprintf("budget %g%% is over 100%%, using 100%%", n))
				n = 100
			}
			if n == 0 {
				p.Warnings = append(p.Warnings, "budget is 0%: nothing will run in this slot")
			}
			p.Budget = &n
		} else {
			p.Warnings = append(p.Warnings, fmt.Sprintf("could not read the budget %q, using the default", raw))
		}
	}
	if raw, ok := fields["budget_window"]; ok {
		window, err := parseUsageWindow(raw)
		if err != nil {
			p.Warnings = append(p.Warnings, err.Error()+"; using the configured window")
		} else {
			p.BudgetWindow = window
		}
	}
	if p.Agent != "" && !validAgent(p.Agent) {
		p.Warnings = append(p.Warnings, fmt.Sprintf("unknown agent %q, using the default agent", p.Agent))
		p.Agent = ""
	}
	return p
}

var httpClient = &http.Client{Timeout: 60 * time.Second}

type httpFailure struct {
	Status string
	Body   []byte
}

func (e *httpFailure) Error() string {
	var data object
	_ = json.Unmarshal(e.Body, &data)
	return fallback(str(data["error_description"]), str(data["error"]), e.Status)
}
func request(ctx context.Context, method, address, body string, headers map[string]string) ([]byte, error) {
	data, _, err := requestWithHeaders(ctx, method, address, body, headers)
	return data, err
}
func requestWithHeaders(ctx context.Context, method, address, body string, headers map[string]string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, method, address, strings.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	const maxResponse = 64 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxResponse {
		return nil, nil, errors.New("calendar response exceeds 64 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil, &httpFailure{resp.Status, data}
	}
	return data, resp.Header, nil
}
func getJSON(ctx context.Context, address string, headers map[string]string) (object, error) {
	body, err := request(ctx, "GET", address, "", headers)
	if err != nil {
		return nil, err
	}
	var data object
	err = json.Unmarshal(body, &data)
	return data, err
}
func calendarEvents(ctx context.Context, c calendarConfig, start, end time.Time) ([]slot, error) {
	var events []slot
	var err error
	switch c.Provider {
	case "google", "microsoft":
		events, err = apiEvents(ctx, c, start, end)
	case "ics", "caldav":
		if c.URL == "" {
			return nil, errors.New("calendar.url is empty")
		}
		password := ""
		if c.Provider == "caldav" || c.Username != "" {
			password, err = calendarPassword(ctx, c)
			if err != nil {
				return nil, err
			}
		}
		if c.Provider == "ics" {
			var body []byte
			address := c.URL
			if strings.HasPrefix(address, "webcal://") {
				address = "https://" + strings.TrimPrefix(address, "webcal://")
			}
			if strings.HasPrefix(address, "http://") || strings.HasPrefix(address, "https://") {
				headers := basicAuth(c.Username, password)
				headers["Accept"] = "text/calendar"
				body, err = request(ctx, "GET", address, "", headers)
			} else {
				if strings.HasPrefix(address, "file://") {
					address, err = url.PathUnescape(strings.TrimPrefix(address, "file://"))
					if err != nil {
						return nil, err
					}
				}
				body, err = os.ReadFile(expandHome(address))
			}
			if err == nil {
				events, err = parseICS(string(body), start, end)
			}
		} else {
			events, err = davEvents(ctx, c, password, start, end)
		}
	default:
		return nil, errors.New("no calendar is set up yet: run gremlin init")
	}
	if err != nil {
		return nil, fmt.Errorf("%s calendar: %w", c.Provider, err)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Start.Before(events[j].Start) })
	return events, nil
}
func eventTime(raw object, google, allDay bool) (time.Time, error) {
	value := str(raw["dateTime"])
	if google && value == "" {
		value = str(raw["date"])
		allDay = true
	}
	if allDay && len(value) >= 10 {
		return time.ParseInLocation("2006-01-02", value[:10], time.Local)
	}
	if at, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return at, nil
	}
	return time.Parse("2006-01-02T15:04:05", value)
}
func apiEvents(ctx context.Context, c calendarConfig, start, end time.Time) ([]slot, error) {
	google := c.Provider == "google"
	var base, endpoint string
	params := url.Values{}
	headers := map[string]string{}
	access, err := accessToken(ctx, c)
	if err != nil {
		return nil, err
	}
	headers["Authorization"] = "Bearer " + access
	if google {
		base = "https://www.googleapis.com"
		endpoint = base + "/calendar/v3/calendars/" + url.PathEscape(fallback(c.Calendar, "primary")) + "/events"
		params = url.Values{"timeMin": {start.UTC().Format(time.RFC3339)}, "timeMax": {end.UTC().Format(time.RFC3339)}, "singleEvents": {"true"}, "orderBy": {"startTime"}, "maxResults": {"250"}}
	} else {
		base = "https://graph.microsoft.com"
		endpoint = base + "/v1.0/me"
		if c.Calendar != "" {
			endpoint += "/calendars/" + url.PathEscape(c.Calendar)
		}
		endpoint += "/calendarView"
		params = url.Values{"startDateTime": {start.UTC().Format(time.RFC3339)}, "endDateTime": {end.UTC().Format(time.RFC3339)}, "$select": {"id,iCalUId,subject,body,start,end,isAllDay,isCancelled,isOrganizer,organizer"}, "$top": {"100"}}
		headers["Prefer"] = "outlook.timezone=\"UTC\", outlook.body-content-type=\"text\""
	}
	var events []slot
	seen := map[string]bool{}
	address := endpoint + "?" + params.Encode()
	for address != "" {
		if seen[address] {
			return nil, errors.New("calendar pagination repeated a page")
		}
		seen[address] = true
		page, err := getJSON(ctx, address, headers)
		if err != nil {
			return nil, err
		}
		key := "value"
		if google {
			key = "items"
		}
		for _, entry := range array(page[key]) {
			item := obj(entry)
			if str(item["status"]) == "cancelled" || flag(item["isCancelled"]) || item["start"] == nil || item["end"] == nil {
				continue
			}
			from, err := eventTime(obj(item["start"]), google, flag(item["isAllDay"]))
			if err != nil {
				return nil, err
			}
			to, err := eventTime(obj(item["end"]), google, flag(item["isAllDay"]))
			if err != nil {
				return nil, err
			}
			organizer := obj(item["organizer"])
			s := slot{Start: from, End: to, EventID: str(item["id"])}
			if google {
				mine := flag(organizer["self"])
				s.UID, s.Title, s.Description, s.Organizer, s.Mine = fallback(str(item["id"]), str(item["iCalUID"])), str(item["summary"]), str(item["description"]), str(organizer["email"]), &mine
			} else {
				s.UID, s.Title, s.Description, s.Organizer = fallback(str(item["iCalUId"]), str(item["id"])), str(item["subject"]), str(obj(item["body"])["content"]), str(obj(organizer["emailAddress"])["address"])
				if mine, ok := item["isOrganizer"].(bool); ok {
					s.Mine = &mine
				}
			}
			if from.Before(end) && to.After(start) {
				events = append(events, s)
			}
		}
		address = ""
		if google {
			if token := str(page["nextPageToken"]); token != "" {
				params.Set("pageToken", token)
				address = endpoint + "?" + params.Encode()
			}
		} else {
			address = str(page["@odata.nextLink"])
			if address != "" {
				next, err := url.Parse(address)
				if err != nil || next.Scheme != "https" || next.Host != "graph.microsoft.com" || next.User != nil {
					return nil, errors.New("invalid Microsoft Graph next page URL")
				}
			}
		}
	}
	return events, nil
}

type icsOccurrence struct {
	slot
	recurrence time.Time
	allDay     bool
	event      ical.Event
}

func parseICS(data string, start, end time.Time) ([]slot, error) {
	cal, err := ical.NewDecoder(strings.NewReader(data)).Decode()
	if err != nil {
		return nil, fmt.Errorf("invalid iCalendar: %w", err)
	}
	var entries []icsOccurrence
	overrides := map[string]bool{}
	occurrenceKey := func(uid string, at time.Time) string { return uid + "@" + strconv.FormatInt(at.Unix(), 10) }
	for _, event := range cal.Events() {
		props := event.Props
		text := func(key string) string { value, _ := props.Text(key); return value }
		if id := props.Get("RECURRENCE-ID"); id != nil && id.Params.Get("RANGE") != "" {
			return nil, errors.New("iCalendar recurrence overrides with a RANGE parameter are unsupported")
		}
		recurrence, err := props.DateTime("RECURRENCE-ID", time.Local)
		if err != nil {
			return nil, err
		}
		uid := text("UID")
		if !recurrence.IsZero() {
			overrides[occurrenceKey(uid, recurrence)] = true
		}
		cancelled := strings.EqualFold(text("STATUS"), "CANCELLED")
		if cancelled || props.Get("DTSTART") == nil {
			continue
		}
		from, err := event.DateTimeStart(time.Local)
		if err != nil {
			return nil, err
		}
		to, err := event.DateTimeEnd(time.Local)
		if err != nil {
			return nil, err
		}
		allDay := len(props.Get("DTSTART").Value) == 8
		if allDay && props.Get("DTEND") == nil && props.Get("DURATION") == nil {
			to = from.AddDate(0, 0, 1)
		} else if allDay && to.After(from) && props.Get("DTEND") == nil {
			to = from.AddDate(0, 0, int(to.Sub(from)/(24*time.Hour)))
		}
		organizer := ""
		if prop := props.Get("ORGANIZER"); prop != nil {
			organizer = strings.TrimSpace(prop.Value)
			if strings.HasPrefix(strings.ToLower(organizer), "mailto:") {
				organizer = organizer[7:]
			}
		}
		entries = append(entries, icsOccurrence{slot: slot{UID: uid, Title: text("SUMMARY"), Description: text("DESCRIPTION"), Organizer: organizer, Start: from, End: to, Recurrence: recurrence}, recurrence: recurrence, allDay: allDay, event: event})
	}
	var out []slot
	appendSlot := func(s slot) {
		if s.Start.Before(end) && s.End.After(start) {
			out = append(out, s)
		}
	}
	for _, entry := range entries {
		if !entry.recurrence.IsZero() {
			appendSlot(entry.slot)
			continue
		}
		props := entry.event.Props
		recurrence := &rrule.Set{}
		recurrence.DTStart(entry.Start)
		recurrence.RDate(entry.Start)
		if prop := props.Get("RRULE"); prop != nil {
			options, err := rrule.StrToROptionInLocation(prop.Value, entry.Start.Location())
			if err != nil {
				return nil, err
			}
			options.Dtstart = entry.Start
			rule, err := rrule.NewRRule(*options)
			if err != nil {
				return nil, err
			}
			recurrence.RRule(rule)
		}
		periods := map[int64]time.Time{}
		for _, key := range []string{"EXDATE", "RDATE"} {
			for _, prop := range props.Values(key) {
				for _, value := range strings.Split(prop.Value, ",") {
					copy := prop
					from, until, period := strings.Cut(value, "/")
					copy.Value = from
					if period {
						copy.Params = ical.Params{}
						for k, v := range prop.Params {
							if k != "VALUE" {
								copy.Params[k] = v
							}
						}
					}
					at, err := copy.DateTime(entry.Start.Location())
					if err != nil {
						return nil, err
					}
					if key == "EXDATE" {
						recurrence.ExDate(at)
					} else {
						recurrence.RDate(at)
						if period {
							copy.Value = until
							if strings.HasPrefix(until, "P") {
								duration := ical.Prop{Value: until}
								length, err := duration.Duration()
								if err != nil {
									return nil, err
								}
								periods[at.Unix()] = at.Add(length)
							} else {
								finish, err := copy.DateTime(entry.Start.Location())
								if err != nil {
									return nil, err
								}
								periods[at.Unix()] = finish
							}
						}
					}
				}
			}
		}
		duration := entry.End.Sub(entry.Start)
		lookback := duration
		for at, finish := range periods {
			if length := finish.Sub(time.Unix(at, 0)); length > lookback {
				lookback = length
			}
		}
		dayCount := 0
		if entry.allDay {
			for day := entry.Start; day.Before(entry.End); day = day.AddDate(0, 0, 1) {
				dayCount++
			}
			lookback = time.Duration(dayCount) * 25 * time.Hour
		}
		for _, at := range recurrence.Between(start.Add(-lookback), end, true) {
			if overrides[occurrenceKey(entry.UID, at)] {
				continue
			}
			s := entry.slot
			s.Start, s.End = at, at.Add(duration)
			if props.Get("RRULE") != nil || props.Get("RDATE") != nil {
				s.Recurrence = at
			}
			if entry.allDay {
				s.End = at.AddDate(0, 0, dayCount)
			}
			if finish, ok := periods[at.Unix()]; ok {
				s.End = finish
			}
			appendSlot(s)
		}
	}
	return out, nil
}

type davProperties struct {
	Principal string    `xml:"current-user-principal>href"`
	Home      string    `xml:"calendar-home-set>href"`
	Calendar  *struct{} `xml:"resourcetype>calendar"`
	Name      string    `xml:"displayname"`
	Data      string    `xml:"calendar-data"`
}
type davResponse struct {
	Href  string `xml:"href"`
	Stats []struct {
		Status string        `xml:"status"`
		Props  davProperties `xml:"prop"`
	} `xml:"propstat"`
}

func davEvents(ctx context.Context, c calendarConfig, password string, start, end time.Time) ([]slot, error) {
	headers := basicAuth(c.Username, password)
	// Zimbra can ignore DAV request bodies when the content type has a charset parameter.
	headers["Content-Type"] = "application/xml"
	call := func(method, address, depth, body string) ([]davResponse, error) {
		headers["Depth"] = depth
		data, err := request(ctx, method, address, body, headers)
		if err != nil {
			return nil, err
		}
		var result struct {
			Responses []davResponse `xml:"response"`
		}
		err = xml.Unmarshal(data, &result)
		return result.Responses, err
	}
	resolve := func(base, href string) (string, error) {
		u, err := url.Parse(base)
		if err != nil {
			return "", err
		}
		next, err := u.Parse(strings.TrimSpace(href))
		if err != nil {
			return "", err
		}
		if next.Host != u.Host || next.Scheme != u.Scheme || next.User != nil {
			return "", errors.New("CalDAV discovery returned a different origin")
		}
		return next.String(), nil
	}
	propfind := func(address, depth, properties string) ([]davResponse, error) {
		return call("PROPFIND", address, depth, "<d:propfind xmlns:d=\"DAV:\" xmlns:c=\"urn:ietf:params:xml:ns:caldav\"><d:prop>"+properties+"</d:prop></d:propfind>")
	}
	var calendars []string
	if strings.HasPrefix(c.Calendar, "http://") || strings.HasPrefix(c.Calendar, "https://") {
		calendars = append(calendars, c.Calendar)
	} else {
		roots, err := propfind(c.URL, "0", "<d:current-user-principal/><c:calendar-home-set/><d:resourcetype/>")
		if err != nil {
			return nil, err
		}
		var principal, home string
		for _, response := range roots {
			for _, p := range response.Stats {
				if !strings.Contains(p.Status, " 200 ") {
					continue
				}
				principal = fallback(p.Props.Principal, principal)
				home = fallback(p.Props.Home, home)
				if p.Props.Calendar != nil && c.Calendar == "" {
					calendars = append(calendars, c.URL)
				}
			}
		}
		if len(calendars) == 0 {
			base := c.URL
			if home == "" && principal != "" {
				base, err = resolve(c.URL, principal)
				if err != nil {
					return nil, err
				}
				rows, err := propfind(base, "0", "<c:calendar-home-set/>")
				if err != nil {
					return nil, err
				}
				for _, row := range rows {
					for _, p := range row.Stats {
						if strings.Contains(p.Status, " 200 ") {
							home = fallback(p.Props.Home, home)
						}
					}
				}
			}
			if home != "" {
				base, err = resolve(base, home)
				if err != nil {
					return nil, err
				}
			}
			rows, err := propfind(base, "1", "<d:displayname/><d:resourcetype/>")
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				var name string
				isCalendar := false
				for _, p := range row.Stats {
					if strings.Contains(p.Status, " 200 ") {
						isCalendar = isCalendar || p.Props.Calendar != nil
						name = fallback(p.Props.Name, name)
					}
				}
				if isCalendar && (c.Calendar == "" || strings.EqualFold(c.Calendar, fallback(name, row.Href))) {
					address, err := resolve(base, row.Href)
					if err != nil {
						return nil, err
					}
					calendars = append(calendars, address)
				}
			}
		}
	}
	if len(calendars) == 0 {
		return nil, fmt.Errorf("no CalDAV calendar found for %q", c.Calendar)
	}
	stamp := func(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
	query := func(expand bool) string {
		data := "<c:calendar-data/>"
		if expand {
			data = fmt.Sprintf("<c:calendar-data><c:expand start=\"%s\" end=\"%s\"/></c:calendar-data>", stamp(start), stamp(end))
		}
		return fmt.Sprintf("<c:calendar-query xmlns:d=\"DAV:\" xmlns:c=\"urn:ietf:params:xml:ns:caldav\"><d:prop>%s</d:prop><c:filter><c:comp-filter name=\"VCALENDAR\"><c:comp-filter name=\"VEVENT\"><c:time-range start=\"%s\" end=\"%s\"/></c:comp-filter></c:comp-filter></c:filter></c:calendar-query>", data, stamp(start), stamp(end))
	}
	var result []slot
	for _, address := range calendars {
		rows, err := call("REPORT", address, "1", query(true))
		if err != nil {
			var failure *httpFailure
			if !errors.As(err, &failure) || (!strings.HasPrefix(failure.Status, "400") && !strings.HasPrefix(failure.Status, "403") && !strings.HasPrefix(failure.Status, "501")) {
				return nil, err
			}
			rows, err = call("REPORT", address, "1", query(false))
			if err != nil {
				return nil, err
			}
		}
		for _, row := range rows {
			resource, resolveErr := resolve(address, row.Href)
			for _, p := range row.Stats {
				if strings.Contains(p.Status, " 200 ") && p.Props.Data != "" {
					events, err := parseICS(p.Props.Data, start, end)
					if err != nil {
						return nil, err
					}
					if resolveErr == nil && row.Href != "" {
						for i := range events {
							events[i].EventID = resource
						}
					}
					result = append(result, events...)
				}
			}
		}
	}
	return result, nil
}
