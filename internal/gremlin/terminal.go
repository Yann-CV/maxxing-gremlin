package gremlin

import (
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	mint   = "92"
	violet = "95"
	amber  = "93"
	red    = "91"
	dim    = "2"
	bold   = "1"
)

type terminalView struct {
	out   io.Writer
	width int
	color bool
}

func newTerminalView(out io.Writer) terminalView {
	view := terminalView{out: out}
	if file, ok := out.(interface{ Fd() uintptr }); ok && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(file.Fd())) {
		view.width, _, _ = term.GetSize(int(file.Fd()))
		if view.width <= 0 {
			view.width = 80
		}
		view.color = os.Getenv("NO_COLOR") == ""
	}
	return view
}

type terminalKey struct{}

func terminalOutput(ctx context.Context) terminalView {
	if view, ok := ctx.Value(terminalKey{}).(terminalView); ok {
		return view
	}
	return terminalView{out: os.Stdout}
}

func (v terminalView) interactive() bool { return v.width > 0 }

func (v terminalView) paint(style, s string) string {
	if !v.color || s == "" {
		return s
	}
	return "\x1b[" + style + "m" + s + "\x1b[0m"
}

func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func (v terminalView) print(format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if v.interactive() {
		message = terminalText(message)
	}
	fmt.Fprint(v.out, message)
}

type terminalMark struct{ glyph, color string }

var (
	successMark = terminalMark{"✓", mint}
	noteMark    = terminalMark{"›", violet}
	warningMark = terminalMark{"!", amber}
	errorMark   = terminalMark{"×", red}
)

func (v terminalView) notice(mark terminalMark, format string, args ...any) {
	message := fmt.Sprintf(format, args...)
	if !v.interactive() {
		fmt.Fprintln(v.out, message)
		return
	}
	fmt.Fprintf(v.out, "  %s  %s\n", v.paint("1;"+mark.color, mark.glyph), terminalText(message))
}

func (v terminalView) section(title string) {
	fmt.Fprintf(v.out, "\n  %s %s\n", v.paint(violet, "╶─"), v.paint(bold, title))
}

func (v terminalView) field(label, value string) {
	fmt.Fprintf(v.out, "  %s  %s\n", v.paint(dim, fmt.Sprintf("%-10s", label)), terminalText(value))
}

func (v terminalView) entry(label, text string) {
	fmt.Fprintf(v.out, "  %s  %s\n", v.paint("1;"+mint, terminalText(label)), terminalText(text))
}

func (v terminalView) prompt(label, current string) {
	prefix, suffix := "", ": "
	if v.interactive() {
		prefix, suffix = "  "+v.paint(violet, "›")+"  ", " "+v.paint(violet, "→")+" "
		label, current = terminalText(label), terminalText(current)
	}
	if current != "" {
		label += " " + v.paint(dim, "["+current+"]")
	}
	fmt.Fprint(v.out, prefix+label+suffix)
}

func (v terminalView) meter(percent float64) {
	cells := min(28, v.width-8)
	if cells < 8 {
		return
	}
	filled := int(math.Round(min(100, max(0, percent)) * float64(cells) / 100))
	color := mint
	if percent >= 90 {
		color = amber
	}
	fmt.Fprintf(v.out, "  %s%s\n", v.paint(color, strings.Repeat("█", filled)), v.paint(dim, strings.Repeat("░", cells-filled)))
}

func stamp(ctx context.Context, format string, args ...any) {
	v := terminalOutput(ctx)
	message := fmt.Sprintf(format, args...)
	if !v.interactive() {
		fmt.Fprintln(v.out, time.Now().Format("2006-01-02 15:04:05"), message)
		return
	}
	mark := noteMark
	if strings.HasPrefix(message, "Error:") {
		mark = errorMark
	}
	fmt.Fprintf(v.out, "  %s %s  %s\n", v.paint(mark.color, "│"), v.paint(dim, time.Now().Format("15:04:05")), terminalText(message))
}

// PrintError reports a command failure on the error stream.
func PrintError(out io.Writer, err error) {
	newTerminalView(out).notice(errorMark, "Error: %v", err)
}

// Two pixel rows fit in one terminal line. Spaces leave the terminal background
// visible so the portrait works on both light and dark themes.
var gremlinPixels = [...]string{
	"    p         m       p          ",
	" mm         mmgmm            mm  ",
	"  gmmg      mgmggm       ggmmg   ",
	"   geeeggg mggggggmg ggggeeeg    ",
	"   pgeeegmmndddndddnmgeeeegp     ",
	"    pgeegndyyydndyyydgeegp       ",
	"     pgmgndyeydddyeyddggp        ",
	"      pgggndddgmgdddngggp        ",
	"      p gggnddmmmddnggg p        ",
	"        ggggttgggtgggg           ",
	"         nggnddddnggn      p     ",
	"          ngggmmgggn     p       ",
	"     p   ppnnggggnnpp      p     ",
	"        ppeppnnnnppep            ",
}

const portraitWidth = 33

type portraitInk struct{ ansi, shade string }

var portraitPalette = map[byte]portraitInk{
	'p': {"60", "░"},  // purple shadow
	'n': {"238", "▒"}, // outline
	'd': {"23", "▓"},  // goggles
	'g': {"65", "▒"},  // green skin
	'm': {"151", "▓"}, // green highlight
	'e': {"136", "▒"}, // inner ear
	'y': {"220", "█"}, // lenses
	't': {"230", "▓"}, // teeth
}

func (v terminalView) portraitLine(row int) string {
	var line strings.Builder
	top, bottom := gremlinPixels[row*2], gremlinPixels[row*2+1]
	for i := 0; i < portraitWidth; i++ {
		upper, lower := portraitPalette[top[i]], portraitPalette[bottom[i]]
		switch {
		case upper.ansi == "" && lower.ansi == "":
			line.WriteByte(' ')
		case upper.ansi == "":
			line.WriteString(v.paint("38;5;"+lower.ansi, "▄"))
		case lower.ansi == "":
			line.WriteString(v.paint("38;5;"+upper.ansi, "▀"))
		case !v.color:
			line.WriteString(upper.shade)
		case upper == lower:
			line.WriteString(v.paint("38;5;"+upper.ansi, "█"))
		default:
			line.WriteString(v.paint("38;5;"+upper.ansi+";48;5;"+lower.ansi, "▀"))
		}
	}
	return line.String()
}

func wrapBanner(text string, width int) []string {
	var lines []string
	var line string
	for _, word := range strings.Fields(text) {
		if line != "" && utf8.RuneCountInString(line)+1+utf8.RuneCountInString(word) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

func (v terminalView) banner(title, subtitle string) {
	if !v.interactive() {
		return
	}
	if v.width < 72 {
		if v.width >= 11+utf8.RuneCountInString(title) {
			fmt.Fprintf(v.out, "\n  %s  %s\n", v.paint(mint, "‹(◣_◢)›"), v.paint(bold, title))
		} else {
			fmt.Fprintf(v.out, "\n  %s\n", v.paint(bold, title))
		}
		for _, line := range wrapBanner(subtitle, max(1, v.width-4)) {
			fmt.Fprintf(v.out, "  %s\n", v.paint(dim, line))
		}
		fmt.Fprintln(v.out)
		return
	}

	width := min(v.width-4, 84)
	left := width - portraitWidth - 4
	brand := "G R E M L I N"
	lines := [len(gremlinPixels) / 2]string{brand, "", title, ""}
	copy(lines[4:], wrapBanner(subtitle, left))
	frame := func(s string) string { return v.paint("2;"+violet, s) }

	var banner strings.Builder
	fmt.Fprintf(&banner, "\n  %s\n", frame("╭"+strings.Repeat("─", width)+"╮"))
	for i, line := range lines {
		if utf8.RuneCountInString(line) > left {
			line = truncate(line, left-1) + "…"
		}
		style := dim
		switch i {
		case 0:
			style = "1;" + mint
		case 2:
			style = bold
		}
		fmt.Fprintf(&banner, "  %s  %s%s%s %s\n", frame("│"), v.paint(style, line),
			strings.Repeat(" ", left+1-utf8.RuneCountInString(line)), v.portraitLine(i), frame("│"))
	}
	fmt.Fprintf(&banner, "  %s\n\n", frame("╰"+strings.Repeat("─", width)+"╯"))
	fmt.Fprint(v.out, banner.String())
}

func installTerminalHelp(root *cobra.Command) {
	plainHelp := root.HelpFunc()
	root.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		view := newTerminalView(cmd.OutOrStdout())
		if !view.interactive() {
			plainHelp(cmd, args)
			return
		}
		title, subtitle := cmd.CommandPath(), cmd.Short
		if cmd == root {
			title = "Calendar-driven coding"
			subtitle = "Put Claude Code or Codex to work on your calendar, within a usage budget."
		}
		view.banner(title, subtitle)
		if cmd.Long != "" && cmd.Long != cmd.Short {
			view.print("%s\n\n", strings.TrimSpace(cmd.Long))
		}
		var commands bool
		for _, line := range strings.Split(strings.TrimSpace(cmd.UsageString()), "\n") {
			switch {
			case strings.HasSuffix(line, ":") && !strings.HasPrefix(line, " "):
				commands = line == "Available Commands:" || line == "Additional Commands:" || line == "Additional help topics:"
				fmt.Fprintln(view.out, "  "+view.paint("1;"+mint, strings.TrimSuffix(line, ":")))
			case commands && strings.HasPrefix(line, "  "):
				name, description, _ := strings.Cut(line[2:], " ")
				fmt.Fprintln(view.out, "  "+view.paint(bold, name)+" "+description)
			case line != "" && !strings.HasPrefix(line, " "):
				fmt.Fprintln(view.out, "  "+view.paint(dim, line))
			default:
				fmt.Fprintln(view.out, line)
			}
		}
	})
}
