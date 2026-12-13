package gremlin

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTerminalBanner(t *testing.T) {
	ansi := regexp.MustCompile("\\x1b\\[[0-9;]*m")
	for _, tc := range []struct {
		name  string
		width int
		color bool
		want  string
	}{
		{"wide", 92, true, "╭"},
		{"wide without color", 72, false, "╭"},
		{"narrow", 42, true, "‹(◣_◢)›"},
		{"pipe", 0, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			view := terminalView{out: &out, width: tc.width, color: tc.color}
			view.banner("Background schedule", "Calendar checks continue when you close this terminal.")
			if tc.width == 0 {
				if out.Len() != 0 {
					t.Fatalf("non-terminal banner printed %q", out.String())
				}
				return
			}
			if !strings.Contains(out.String(), tc.want) || ansi.Match(out.Bytes()) != tc.color {
				t.Fatalf("unexpected banner %q", out.String())
			}
			text := ansi.ReplaceAllString(out.String(), "")
			for _, line := range strings.Split(text, "\n") {
				if utf8.RuneCountInString(line) > tc.width {
					t.Errorf("line exceeds %d columns: %q", tc.width, line)
				}
			}
		})
	}
}
