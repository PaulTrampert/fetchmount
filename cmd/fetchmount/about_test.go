package main

import (
	"context"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/PaulTrampert/fetchmount/desktop/icons"
	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/units"
)

var escapes = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestCopyrightIsLicenses(t *testing.T) {
	b, err := os.ReadFile("../../LICENSE")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\n"+copyright+"\n") || !strings.HasPrefix(string(b), licenseName+" License") {
		t.Errorf("LICENSE does not say %q, %q", licenseName, copyright)
	}
}

func TestParseArt(t *testing.T) {
	// The sizes #95 drew them at.
	for _, c := range []struct {
		src  string
		w, h int
	}{{icons.HeroArt, 44, 25}, {icons.HeroArtMini, 28, 17}} {
		a := parseArt(c.src)
		if a.width != c.w || len(a.lines) != c.h {
			t.Errorf("art %dx%d, want %dx%d", a.width, len(a.lines), c.w, c.h)
		}
		// Without colour, the art is the file without its markers.
		var plain []string
		for i := range a.lines {
			plain = append(plain, a.render(i, noColour, false))
		}
		want := regexp.MustCompile(`\$[1-9]`).ReplaceAllString(strings.TrimRight(c.src, "\n"), "")
		want = regexp.MustCompile(` +\n`).ReplaceAllString(want, "\n")
		if got := strings.Join(plain, "\n"); got != want {
			t.Errorf("plain art:\n%s\nwant:\n%s", got, want)
		}
	}

	a := parseArt("$1ab$2c\nd$$e$3f\n")
	if a.width != 4 {
		t.Errorf("width %d, want 4", a.width)
	}
	// A colour lasts into the next line; "$$" is a "$".
	if got := a.render(1, colour24, true); got != "\x1b[38;2;47;111;143md$e\x1b[0m\x1b[38;2;63;136;173mf\x1b[0m" {
		t.Errorf("line 2: %q", got)
	}
	if got := a.render(0, noColour, true); got != "abc " {
		t.Errorf("padded line 1: %q", got)
	}
	if got := a.render(5, noColour, true); got != "    " {
		t.Errorf("past the end: %q", got)
	}
}

func TestColourMode(t *testing.T) {
	for _, c := range []struct {
		tty  bool
		env  map[string]string
		want colourMode
	}{
		{false, map[string]string{"COLORTERM": "truecolor"}, noColour},
		{true, map[string]string{"COLORTERM": "truecolor", "NO_COLOR": "1"}, noColour},
		{true, map[string]string{"TERM": "dumb"}, noColour},
		{true, map[string]string{"COLORTERM": "truecolor"}, colour24},
		{true, map[string]string{"COLORTERM": "24bit"}, colour24},
		{true, map[string]string{"TERM": "xterm-256color"}, colour256},
		{true, map[string]string{"NO_COLOR": ""}, colour256},
	} {
		if got := colourModeFor(c.tty, func(k string) string { return c.env[k] }); got != c.want {
			t.Errorf("tty %v %v: %v, want %v", c.tty, c.env, got, c.want)
		}
	}
}

func TestXterm256(t *testing.T) {
	for _, c := range []struct{ r, g, b, want int }{
		{255, 0, 0, 196},
		{0, 0, 0, 16},
		{255, 255, 255, 231},
		{128, 128, 128, 244},
		{0x86, 0xb6, 0xcf, 110},
		{0x2f, 0x6f, 0x8f, 24},
		{0x3f, 0x88, 0xad, 67},
	} {
		if got := xterm256(c.r, c.g, c.b); got != c.want {
			t.Errorf("xterm256(%d, %d, %d) = %d, want %d", c.r, c.g, c.b, got, c.want)
		}
	}
	if got := colour256.style(true, "#ff0000", "x"); got != "\x1b[1;38;5;196mx\x1b[0m" {
		t.Errorf("256-colour bold red: %q", got)
	}
}

func TestLayout(t *testing.T) {
	text := []textLine{{"Key", ": " + strings.Repeat("v", 45)}, {}, {"", "last"}} // 50 wide
	big, mini := parseArt(icons.HeroArt), parseArt(icons.HeroArtMini)
	arts := []art{big, mini}
	firstLine := func(s string) string { return strings.SplitN(s, "\n", 2)[0] }
	for _, c := range []struct {
		width int
		want  string // what the output starts with
	}{
		{0, "               `:/+ooooo+/:`                   Key: v"},  // not a terminal
		{97, "               `:/+ooooo+/:`                   Key: v"}, // 44 + 3 + 50
		{96, "        .-/ooooo+:.            Key: v"},                 // 28 + 3 + 50
		{81, "        .-/ooooo+:.            Key: v"},
		{80, "               `:/+ooooo+/:`\n"}, // above
		{43, "        .-/ooooo+:.\n"},
		{27, "Key: v"}, // left out
	} {
		got := layoutInfo(text, arts, c.width, noColour)
		if !strings.HasPrefix(got, c.want) {
			t.Errorf("width %d: starts\n%q\nwant\n%q", c.width, firstLine(got), c.want)
		}
		for _, l := range strings.Split(got, "\n") {
			// The text itself can be wider: the terminal wraps it.
			if c.width > 0 && len([]rune(l)) > max(c.width, 50) {
				t.Errorf("width %d: line too long: %q", c.width, l)
			}
			if strings.HasSuffix(l, " ") {
				t.Errorf("width %d: trailing space: %q", c.width, l)
			}
		}
	}
	// Text longer than the art goes on below it.
	long := make([]textLine, 30)
	long[29] = textLine{"", "end"}
	got := strings.Split(layoutInfo(long, []art{mini}, 0, noColour), "\n")
	if len(got) != 31 || got[29] != strings.Repeat(" ", 31)+"end" {
		t.Errorf("long text: %d lines, line 30 %q", len(got), got[29])
	}
	// No art: the text alone.
	if got := layoutInfo(text, nil, 0, noColour); !strings.HasPrefix(got, "Key: v") {
		t.Errorf("no art: %q", firstLine(got))
	}
}

// stubInfo fakes what --info finds: the components, the running daemons
// and the terminal.
func stubInfo(t *testing.T, tty bool, width int, daemons ...components.Daemon) {
	oldC, oldT := collectComponents, outTerminal
	collectComponents = func(context.Context) components.Report {
		return components.Report{Version: "1.2.3", Commit: "abc1234", Daemons: daemons, Components: []components.Component{
			{Name: "fetchmount", Title: "Command-line tool", Installed: true, Version: "1.2.3", Commit: "abc1234"},
			{Name: "fetchmountd", Title: "Daemon", Installed: true, Version: "1.2.2", Commit: "fff0000", Mismatch: true},
			{Name: "tray", Title: "Tray and app"},
		}}
	}
	outTerminal = func(io.Writer) (bool, int) { return tty, width }
	t.Cleanup(func() { collectComponents, outTerminal = oldC, oldT })
}

func TestInfo(t *testing.T) {
	run, dir := setupCLI(t)
	mounted := false
	fu := stubbed(t, &mounted)
	makeProfile(t, run, dir, "work")
	makeProfile(t, run, dir, "home")
	makeProfile(t, run, dir, "byhand")
	fu.set("work", units.State{Active: "active"})
	t.Setenv("NO_COLOR", "")
	t.Setenv("COLORTERM", "truecolor")

	stubInfo(t, false, 0,
		components.Daemon{Profile: "work", Version: "1.2.3", Commit: "abc1234"},
		components.Daemon{Profile: "byhand", Version: "1.2.2", Mismatch: true},
		components.Daemon{Profile: "other", Version: "1.2.3", Commit: "abc1234"})
	out, err := run("", "--info", "--no-logo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"fetchmount 1.2.3 (abc1234)\n--------------------------\n" + description + "\n",
		"  Command-line tool  1.2.3 (abc1234)\n",
		"  Daemon             1.2.2 (fff0000), differs from fetchmount 1.2.3\n",
		"  Tray and app       not installed\n",
		"License: MIT\n" + copyright + "\n",
		"Website: " + projectURL + "\n",
		"Config: " + dir + "/config/fetchmount\n",
		"Data: " + dir + "/state/fetchmount\n",
		"Profiles:\n" +
			"  byhand  running, fetchmountd 1.2.2, differs from fetchmount 1.2.3\n" +
			"  home    stopped\n" +
			"  other   running, fetchmountd 1.2.3 (abc1234)\n" +
			"  work    running, fetchmountd 1.2.3 (abc1234)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("--info --no-logo: no %q in\n%s", want, out)
		}
	}
	if strings.HasPrefix(out, " ") || escapes.MatchString(out) {
		t.Errorf("--no-logo, not a terminal: art or colour in\n%s", out)
	}

	// Piped: the art, without colour.
	out, _ = run("", "--info")
	if !strings.HasPrefix(out, "               `:/+ooooo+/:`") || escapes.MatchString(out) {
		t.Errorf("--info piped:\n%s", out)
	}

	// In a terminal: colour, unless NO_COLOR.
	stubInfo(t, true, 120)
	out, _ = run("", "--info")
	if !strings.Contains(out, "\x1b[38;2;134;182;207m`:/+ooooo+/:`\x1b[0m") || !strings.Contains(out, "\x1b[1;38;2;63;136;173mLicense\x1b[0m: MIT") {
		t.Errorf("--info in a terminal:\n%q", out)
	}
	t.Setenv("NO_COLOR", "1")
	out, _ = run("", "--info")
	if escapes.MatchString(out) {
		t.Errorf("NO_COLOR: colour in\n%s", out)
	}
	// Without a terminal, and the daemon not on the bus, the mount tells.
	mounted = true
	if out, _ = run("", "--info", "--no-logo"); !strings.Contains(out, "  home    running\n") {
		t.Errorf("mounted, no systemd unit: \n%s", out)
	}

	// No profiles yet.
	run, _ = setupCLI(t)
	if out, _ = run("", "--info", "--no-logo"); !strings.Contains(out, "Profiles: none (add one with 'fetchmount init')\n") {
		t.Errorf("no profiles:\n%s", out)
	}
	// Without --info, the help.
	if out, err = run("", ""); err == nil {
		t.Errorf("an argument: no error\n%s", out)
	}
	if out, _ = run(""); !strings.Contains(out, "Usage:") {
		t.Errorf("no arguments: not the help\n%s", out)
	}
}
