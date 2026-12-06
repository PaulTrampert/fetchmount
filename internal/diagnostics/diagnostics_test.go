package diagnostics

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/components"
)

func report() Report {
	now := time.Date(2026, 12, 6, 10, 30, 0, 0, time.FixedZone("EST", -5*3600))
	return Report{
		Time:   now,
		Notice: Notice,
		Components: components.Report{Version: "0.0.4", Commit: "abc1234", Daemons: []components.Daemon{},
			Components: []components.Component{
				{Name: "fetchmount", Title: "Command-line tool", Installed: true, Path: "/usr/bin/fetchmount", Version: "0.0.4", Commit: "abc1234"},
				{Name: "caja", Title: "Caja extension"},
			}},
		System: []Dependency{
			{Name: "kernel", Title: "Linux kernel", Installed: true, Version: "6.17.1"},
			{Name: "gnome-shell", Title: "GNOME Shell"},
			{Name: "nemo", Title: "Nemo", Installed: true, Error: "nemo --version: exit status 1"},
		},
		Logs: Logs{Since: now.Add(-10 * time.Minute), Limit: 2, Omitted: 3, Lines: []LogLine{
			{Time: now.Add(-time.Minute), Source: "fetchmountd@work", Message: "level=INFO msg=started"},
			{Time: now.Add(-time.Second), Source: "fetchmount-tray", Message: "INFO ready"},
		}},
	}
}

func TestWriteText(t *testing.T) {
	var b bytes.Buffer
	if err := report().WriteText(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"fetchmount diagnostics, 2026-12-06 10:30:00 -05:00\n\nThis report has no passwords or tokens",
		"== fetchmount ==\nCOMPONENT",
		"fetchmount  0.0.4    abc1234  /usr/bin/fetchmount\n",
		"caja        -        -        not installed\n",
		"== System ==\nLinux kernel  6.17.1\nGNOME Shell   missing\nNemo          unknown (nemo --version: exit status 1)\n",
		"== Logs since 10:20:00 (at most 2 lines) ==\n(3 earlier lines left out)\n" +
			"10:29:00 fetchmountd@work: level=INFO msg=started\n10:29:59 fetchmount-tray: INFO ready\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// The notice is wrapped for a terminal.
	for _, l := range strings.Split(out, "\n")[:8] {
		if len(l) > 78 {
			t.Errorf("long line %q", l)
		}
	}

	r := report()
	r.Logs = Logs{Since: r.Time.Add(-10 * time.Minute), Limit: 256, Lines: []LogLine{}}
	b.Reset()
	r.WriteText(&b)
	if !strings.HasSuffix(b.String(), "(at most 256 lines) ==\nNothing logged.\n") {
		t.Errorf("no logs:\n%s", b.String())
	}
	r.Logs.Error = "journalctl isn't installed, so the logs can't be read"
	b.Reset()
	r.WriteText(&b)
	if !strings.HasSuffix(b.String(), "==\njournalctl isn't installed, so the logs can't be read\n") {
		t.Errorf("no journal:\n%s", b.String())
	}
}

func TestWriteJSON(t *testing.T) {
	var b bytes.Buffer
	if err := report().WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Notice     string
		Components struct {
			Version    string
			Components []map[string]any
		}
		System []map[string]any
		Logs   struct {
			Limit, Omitted int
			Lines          []struct{ Source, Message string }
		}
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Notice != Notice || got.Components.Version != "0.0.4" || len(got.Components.Components) != 2 ||
		len(got.System) != 3 || got.System[1]["installed"] != false || got.Logs.Omitted != 3 ||
		got.Logs.Lines[1].Source != "fetchmount-tray" {
		t.Errorf("JSON: %s", b.String())
	}
}
