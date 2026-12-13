package gremlin

import (
	"fmt"
	"math"
	"strings"
	"time"
)

type usageWindow string

const (
	weeklyWindow   usageWindow = "weekly"
	fiveHourWindow usageWindow = "5h"
)

func parseUsageWindow(value string) (usageWindow, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "weekly":
		return weeklyWindow, nil
	case "5h", "5-hour", "five-hour":
		return fiveHourWindow, nil
	default:
		return "", fmt.Errorf("invalid budget window %q: use weekly or 5h", value)
	}
}

func (w usageWindow) label() string {
	if w == fiveHourWindow {
		return "5-hour"
	}
	return "weekly"
}

type rate struct {
	Percent *float64    `json:"percent"`
	Resets  float64     `json:"resets_at"`
	At      float64     `json:"at"`
	Window  usageWindow `json:"window,omitempty"`
}

type usageSnapshot struct {
	weekly, fiveHour *rate
	rejected         bool
	retry            float64
}

func (u usageSnapshot) reading(window usageWindow) *rate {
	if window == fiveHourWindow {
		return u.fiveHour
	}
	return u.weekly
}

func (u *usageSnapshot) update(next usageSnapshot) {
	if next.weekly != nil {
		u.weekly = next.weekly
	}
	if next.fiveHour != nil {
		u.fiveHour = next.fiveHour
	}
	u.rejected, u.retry = next.rejected, next.retry
}

func nowUnix() float64               { return float64(time.Now().UnixNano()) / 1e9 }
func roundPercent(n float64) float64 { return math.Round(n*100) / 100 }

type usageTracker struct {
	spent float64
	last  *rate
}

func (t *usageTracker) observe(r *rate) {
	if r == nil || r.Percent == nil {
		return
	}
	if previous := t.last; previous != nil {
		resetPassed := previous.Resets != 0 && r.Resets > previous.Resets && r.At >= previous.Resets
		resetMoved := previous.Resets != 0 && r.Resets > previous.Resets+3600
		if resetPassed || resetMoved || *r.Percent < *previous.Percent-1.5 {
			t.spent += *r.Percent
		} else {
			t.spent += max(0, *r.Percent-*previous.Percent)
		}
	}
	t.last = r
}

func claudeUsage(event object) usageSnapshot {
	info := obj(event["rate_limit_info"])
	windows := obj(info["unifiedWindows"])
	read := func(kind string) *rate {
		window := obj(windows[kind])
		if window["utilization"] == nil && str(info["rateLimitType"]) == kind {
			window = info
		}
		n, ok := window["utilization"].(float64)
		if !ok || n < 0 {
			return nil
		}
		percent := roundPercent(n * 100)
		return &rate{Percent: &percent, Resets: number(window["resetsAt"]), At: nowUnix()}
	}
	u := usageSnapshot{
		weekly: read("seven_day"), fiveHour: read("five_hour"),
		rejected: str(info["status"]) == "rejected",
	}
	if u.rejected {
		u.retry = number(info["resetsAt"])
	}
	return u
}

func codexUsage(snapshot object) usageSnapshot {
	u := usageSnapshot{rejected: str(snapshot["rateLimitReachedType"]) != ""}
	var latest, fullReset float64
	full := false
	for _, key := range []string{"primary", "secondary"} {
		window := obj(snapshot[key])
		reset := number(window["resetsAt"])
		latest = max(latest, reset)
		percent, ok := window["usedPercent"].(float64)
		if !ok || percent < 0 {
			continue
		}
		if percent >= 100 {
			full = true
			fullReset = max(fullReset, reset)
		}
		r := &rate{Percent: &percent, Resets: reset, At: nowUnix()}
		switch number(window["windowDurationMins"]) {
		case 7 * 24 * 60:
			u.weekly = r
		case 5 * 60:
			u.fiveHour = r
		}
	}
	if full {
		u.rejected, u.retry = true, fullReset
	} else if u.rejected {
		u.retry = latest
	}
	return u
}
