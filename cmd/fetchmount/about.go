package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/PaulTrampert/fetchmount/desktop/icons"
	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/version"
)

// What `fetchmount --info` says about the project (#97), as the About
// window does (#93). The copyright is LICENSE's (TestCopyrightIsLicenses).
const (
	description = "On-demand sync of remote storage into a local directory"
	projectURL  = "https://github.com/PaulTrampert/fetchmount"
	licenseName = "MIT"
	copyright   = "Copyright (c) 2026 Paul Trampert"
)

// artGap separates the art from the text beside it.
const artGap = 3

// outTerminal says whether w is a terminal and, if so, how wide (a
// variable for tests).
var outTerminal = func(w io.Writer) (tty bool, width int) {
	f, ok := w.(*os.File)
	if !ok || !term.IsTerminal(int(f.Fd())) {
		return false, 0
	}
	width, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return true, 0
	}
	return true, width
}

// printInfo is `fetchmount --info`: what the About window shows, beside
// the stacked hero as text art, as fastfetch shows a distribution's logo.
func printInfo(cmd *cobra.Command, cfgPath string, logo bool) error {
	ctx := cmd.Context()
	out := cmd.OutOrStdout()
	tty, width := outTerminal(out)
	mode := colourModeFor(tty, os.Getenv)

	r := collectComponents(ctx)
	a := aboutInfo{report: r, configDir: filepath.Dir(cfgPath)}
	if dir, err := config.StateDir(""); err == nil {
		a.dataDir = dir
	}
	a.profiles, a.profilesErr = profileStates(ctx, cfgPath, r.Daemons)

	var arts []art
	if logo {
		arts = []art{parseArt(icons.HeroArt), parseArt(icons.HeroArtMini)}
	}
	_, err := io.WriteString(out, layoutInfo(a.lines(), arts, width, mode))
	return err
}

// aboutInfo is what --info lists.
type aboutInfo struct {
	report             components.Report
	configDir, dataDir string
	profiles           []profileState
	profilesErr        error
}

// profileState is a profile and whether its daemon runs: State as 'profile
// list' says it, and the running daemon's build, if it answers.
type profileState struct {
	name, state string
	daemon      *components.Daemon
}

// profileStates says how each profile's daemon is. A daemon run by hand
// is running even when systemd says its unit is stopped; one on the bus
// for a profile not in this config file is listed too.
func profileStates(ctx context.Context, cfgPath string, daemons []components.Daemon) ([]profileState, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	onBus := map[string]*components.Daemon{}
	for i := range daemons {
		onBus[daemons[i].Profile] = &daemons[i]
	}
	var names []string
	if cfg != nil {
		for n := range cfg.Profiles {
			names = append(names, n)
		}
	}
	for n := range onBus {
		if cfg == nil || cfg.Profiles[n] == nil {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	m, err := connectUnits(ctx)
	if err != nil {
		m = nil
	} else {
		defer m.Close()
	}
	var rows []profileState
	for _, n := range names {
		ps := profileState{name: n, state: "stopped", daemon: onBus[n]}
		if m != nil {
			if st, err := m.State(ctx, n); err == nil {
				ps.state = st.Summary()
			}
		}
		if ps.state == "stopped" {
			if ps.daemon != nil {
				ps.state = "running"
			} else if cfg != nil && cfg.Profiles[n] != nil && mountedAt(cfg.Profiles[n].Local) {
				ps.state = "running"
			}
		}
		rows = append(rows, ps)
	}
	return rows, nil
}

// textLine is a line of the text beside the art: key is shown in the
// word's colour, rest as it is.
type textLine struct{ key, rest string }

func (l textLine) width() int { return utf8.RuneCountInString(l.key + l.rest) }

// build describes a version and commit as the About window does.
func build(v, commit string) string {
	if v == "" {
		v = "unknown"
	}
	if commit != "" {
		v += " (" + commit + ")"
	}
	return v
}

func (a aboutInfo) lines() []textLine {
	r := a.report
	title := textLine{"fetchmount", " " + build(r.Version, r.Commit)}
	ls := []textLine{title, {"", strings.Repeat("-", title.width())}, {"", description}, {}}

	differs := ", differs from fetchmount " + build(r.Version, "")
	ls = append(ls, textLine{"Components", ":"})
	var rows [][2]string
	for _, c := range r.Components {
		v := "not installed"
		if c.Installed {
			v = build(c.Version, c.Commit)
			if c.Mismatch {
				v += differs
			}
		}
		rows = append(rows, [2]string{c.Title, v})
	}
	ls = append(ls, table(rows)...)

	ls = append(ls, textLine{},
		textLine{"License", ": " + licenseName},
		textLine{"", copyright},
		textLine{"Website", ": " + projectURL},
		textLine{"Config", ": " + a.configDir},
		textLine{"Data", ": " + a.dataDir},
		textLine{})

	switch {
	case a.profilesErr != nil:
		ls = append(ls, textLine{"Profiles", ": " + a.profilesErr.Error()})
	case len(a.profiles) == 0:
		ls = append(ls, textLine{"Profiles", ": none (add one with 'fetchmount init')"})
	default:
		ls = append(ls, textLine{"Profiles", ":"})
		rows = rows[:0]
		for _, p := range a.profiles {
			v := p.state
			if d := p.daemon; d != nil {
				v += ", fetchmountd " + build(d.Version, d.Commit)
				if d.Mismatch {
					v += differs
				}
			}
			rows = append(rows, [2]string{p.name, v})
		}
		ls = append(ls, table(rows)...)
	}
	return ls
}

// table indents rows under a heading, their values lined up.
func table(rows [][2]string) []textLine {
	w := 0
	for _, r := range rows {
		w = max(w, utf8.RuneCountInString(r[0]))
	}
	var ls []textLine
	for _, r := range rows {
		ls = append(ls, textLine{"", "  " + r[0] + strings.Repeat(" ", w-utf8.RuneCountInString(r[0])) + "  " + r[1]})
	}
	return ls
}

// layoutInfo lays the text out beside the first of arts that fits the
// terminal's width, as fastfetch does; above it if none fits beside; or
// alone if none fits at all. A width of 0 is unknown (not a terminal):
// the first art goes beside the text.
func layoutInfo(text []textLine, arts []art, width int, m colourMode) string {
	textW := 0
	for _, l := range text {
		textW = max(textW, l.width())
	}
	var b strings.Builder
	writeText := func(l textLine) {
		if l.key != "" {
			b.WriteString(m.style(true, icons.WordColour, l.key))
		}
		b.WriteString(l.rest)
	}
	for _, a := range arts {
		if width != 0 && a.width+artGap+textW > width {
			continue
		}
		for i := 0; i < max(len(a.lines), len(text)); i++ {
			if i >= len(text) || text[i].width() == 0 {
				b.WriteString(a.render(i, m, false))
				b.WriteByte('\n')
				continue
			}
			b.WriteString(a.render(i, m, true))
			b.WriteString(strings.Repeat(" ", artGap))
			writeText(text[i])
			b.WriteByte('\n')
		}
		return b.String()
	}
	for _, a := range arts {
		if a.width > width {
			continue
		}
		for i := range a.lines {
			b.WriteString(a.render(i, m, false))
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
		break
	}
	for _, l := range text {
		writeText(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// art is text art in fastfetch's logo format: "$N" starts colour N (it
// lasts across lines until the next), "$$" is a "$".
type art struct {
	lines [][]artSpan
	width int
}

type artSpan struct {
	colour int
	text   string
}

// artColours are the colours the hero's art numbers.
var artColours = map[int]string{1: icons.CloudColour, 2: icons.DriveColour, 3: icons.WordColour}

func parseArt(s string) art {
	var a art
	cur := 0
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		var spans []artSpan
		var t strings.Builder
		flush := func() {
			if t.Len() > 0 {
				spans = append(spans, artSpan{cur, t.String()})
				t.Reset()
			}
		}
		w := 0
		for i := 0; i < len(line); i++ {
			if line[i] == '$' && i+1 < len(line) {
				if n := line[i+1]; n >= '1' && n <= '9' {
					flush()
					cur = int(n - '0')
					i++
					continue
				} else if n == '$' {
					i++
				}
			}
			t.WriteByte(line[i])
			if utf8.RuneStart(line[i]) {
				w++
			}
		}
		flush()
		a.lines = append(a.lines, spans)
		a.width = max(a.width, w)
	}
	return a
}

// render gives line i, padded to the art's width if pad (to put text
// beside it), without trailing spaces otherwise. Past the art's last line
// it is blank.
func (a art) render(i int, m colourMode, pad bool) string {
	var b strings.Builder
	w := 0
	if i < len(a.lines) {
		var plain strings.Builder
		for _, s := range a.lines[i] {
			plain.WriteString(s.text)
		}
		// Trailing spaces would only spoil pasted text.
		keep := utf8.RuneCountInString(strings.TrimRight(plain.String(), " "))
		for _, s := range a.lines[i] {
			t := []rune(s.text)
			t = t[:min(len(t), keep-w)]
			if strings.TrimSpace(string(t)) == "" {
				b.WriteString(string(t))
			} else {
				b.WriteString(m.style(false, artColours[s.colour], string(t)))
			}
			w += len(t)
		}
	}
	if pad {
		b.WriteString(strings.Repeat(" ", a.width-w))
	}
	return b.String()
}

// colourMode is how much colour the terminal takes.
type colourMode int

const (
	noColour colourMode = iota
	colour256
	colour24
)

// colourModeFor follows the conventions: no colour when the output isn't a
// terminal, NO_COLOR is set (no-color.org) or TERM is dumb; 24-bit colour
// when COLORTERM says the terminal has it, and xterm's 256 colours
// otherwise, which nearly every terminal has.
func colourModeFor(tty bool, getenv func(string) string) colourMode {
	if !tty || getenv("NO_COLOR") != "" || getenv("TERM") == "dumb" {
		return noColour
	}
	switch getenv("COLORTERM") {
	case "truecolor", "24bit":
		return colour24
	}
	return colour256
}

// style wraps s in a colour given as #rrggbb (none if ""), bold if asked.
func (m colourMode) style(bold bool, hex, s string) string {
	if m == noColour || s == "" {
		return s
	}
	var codes []string
	if bold {
		codes = append(codes, "1")
	}
	if v, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32); err == nil && len(hex) == 7 {
		r, g, b := int(v>>16&0xff), int(v>>8&0xff), int(v&0xff)
		if m == colour24 {
			codes = append(codes, fmt.Sprintf("38;2;%d;%d;%d", r, g, b))
		} else {
			codes = append(codes, fmt.Sprintf("38;5;%d", xterm256(r, g, b)))
		}
	}
	if len(codes) == 0 {
		return s
	}
	return "\x1b[" + strings.Join(codes, ";") + "m" + s + "\x1b[0m"
}

// xterm256 is the closest of xterm's 256 colours to r, g, b: from its
// 6×6×6 cube (16–231) or its grey ramp (232–255). The first 16 are left
// out: terminals' themes change them.
func xterm256(r, g, b int) int {
	levels := []int{0, 95, 135, 175, 215, 255}
	nearest := func(c int) int {
		best := 0
		for i, l := range levels {
			if abs(c-l) < abs(c-levels[best]) {
				best = i
			}
		}
		return best
	}
	ri, gi, bi := nearest(r), nearest(g), nearest(b)
	cube := 16 + 36*ri + 6*gi + bi
	dist := func(r2, g2, b2 int) int { return (r-r2)*(r-r2) + (g-g2)*(g-g2) + (b-b2)*(b-b2) }
	cubeDist := dist(levels[ri], levels[gi], levels[bi])
	gi2 := min(23, max(0, ((r+g+b)/3-8+5)/10))
	grey := 8 + 10*gi2
	if dist(grey, grey, grey) < cubeDist {
		return 232 + gi2
	}
	return cube
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// collectComponents lists the installed components and running daemons
// with the CLI's own settings (a variable for tests, which mustn't find
// the host's).
var collectComponents = func(ctx context.Context) components.Report {
	o := components.Options{Locations: components.DefaultLocations(), Version: version.Version, Commit: version.Commit}
	// Without a session bus, no running daemons are listed.
	if bus, err := dbus.ConnectSessionBus(); err == nil {
		defer bus.Close()
		o.Bus = bus
	}
	return components.Collect(ctx, o)
}
