// Package diagnostics gathers `fetchmount diagnostics`: a report to
// paste into a bug report. It has fetchmount's components and their
// builds (package components), the versions of what fetchmount relies on
// but doesn't link in (the kernel, FUSE, systemd, D-Bus, the desktops and
// their file managers, Qt and Python), and the last minutes of every
// fetchmount unit's journal. The About window's Diagnostics tab shows the same
// text.
//
// The report is meant to be shared publicly, so it holds no credentials:
// remotes.conf isn't read, nothing about the remotes is reported, and
// anything that looks like a secret in the logs is redacted (Redact). The
// logs do name files, folders and profiles, which the report says first.
package diagnostics

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/PaulTrampert/fetchmount/internal/components"
)

// Notice heads the report: what's in it that the user may not want to
// share.
const Notice = "This report has no passwords or tokens: anything in the logs that looks like one is replaced by " +
	redacted + ". The logs do show the names of files, folders and profiles. Read the report before you share it, " +
	"and remove anything you would rather keep private."

// Report is the whole report.
type Report struct {
	Time       time.Time         `json:"time"`
	Notice     string            `json:"notice"`
	Components components.Report `json:"components"`
	System     []Dependency      `json:"system"`
	Logs       Logs              `json:"logs"`
}

// WriteText writes the report as plain text, to paste into an issue.
func (r Report) WriteText(w io.Writer) error {
	ew := &errWriter{w: w}
	fmt.Fprintf(ew, "fetchmount diagnostics, %s\n\n", r.Time.Format("2006-01-02 15:04:05 -07:00"))
	fmt.Fprintln(ew, wrap(r.Notice, 78))

	fmt.Fprintln(ew, "\n== fetchmount ==")
	if ew.err == nil {
		ew.err = r.Components.WriteText(ew.w)
	}

	fmt.Fprintln(ew, "\n== System ==")
	tw := tabwriter.NewWriter(ew, 0, 4, 2, ' ', 0)
	for _, d := range r.System {
		var v string
		switch {
		case !d.Installed:
			v = "missing"
		case d.Error != "":
			v = "unknown (" + d.Error + ")"
		default:
			v = d.Version
		}
		fmt.Fprintf(tw, "%s\t%s\n", d.Title, v)
	}
	tw.Flush()

	l := r.Logs
	fmt.Fprintf(ew, "\n== Logs since %s (at most %d lines) ==\n", l.Since.Format("15:04:05"), l.Limit)
	switch {
	case l.Error != "":
		fmt.Fprintln(ew, l.Error)
	case l.Limit <= 0:
		fmt.Fprintln(ew, "Left out (--log-lines 0).")
	case len(l.Lines) == 0:
		fmt.Fprintln(ew, "Nothing logged.")
	}
	if l.Omitted > 0 {
		fmt.Fprintf(ew, "(%d earlier lines left out)\n", l.Omitted)
	}
	for _, x := range l.Lines {
		fmt.Fprintf(ew, "%s %s: %s\n", x.Time.Format("15:04:05"), x.Source, x.Message)
	}
	return ew.err
}

// WriteJSON writes the report as one JSON object.
func (r Report) WriteJSON(w io.Writer) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}

type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	e.err = err
	return n, err
}

// wrap breaks text into lines of at most width characters, at spaces.
func wrap(text string, width int) string {
	var b strings.Builder
	n := 0
	for i, w := range strings.Fields(text) {
		if i > 0 && n+1+len(w) > width {
			b.WriteByte('\n')
			n = 0
		} else if i > 0 {
			b.WriteByte(' ')
			n++
		}
		b.WriteString(w)
		n += len(w)
	}
	return b.String()
}
