package diagnostics

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// LogLine is one line a fetchmount unit logged.
type LogLine struct {
	Time time.Time `json:"time"`
	// Source is the unit (fetchmountd@work) or program (fetchmount-tray)
	// that logged it.
	Source  string `json:"source"`
	Message string `json:"message"`
}

// Logs is the end of fetchmount's journal.
type Logs struct {
	Since time.Time `json:"since"`
	// Limit is the most lines kept; Omitted counts the earlier ones left
	// out to keep to it.
	Limit   int       `json:"limit"`
	Omitted int       `json:"omitted"`
	Lines   []LogLine `json:"lines"`
	// Error says why the journal couldn't be read.
	Error string `json:"error,omitempty"`
}

// LogOptions says which logs to read.
type LogOptions struct {
	// Since is how far back to read; Lines the most lines to keep (the
	// latest ones).
	Since time.Duration
	Lines int
	// Now is the report's time.
	Now time.Time
	// Journal reads the user's journal from since on, as journalctl -o
	// json prints it. Nil runs journalctl (ReadJournal).
	Journal func(ctx context.Context, since time.Time) ([]byte, error)
}

// ReadJournal runs journalctl for the user's journal since a time, with
// only the fields the report uses.
func ReadJournal(ctx context.Context, since time.Time) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "journalctl", "--user", "--no-pager", "-o", "json",
		"--since", "@"+strconv.FormatInt(since.Unix(), 10),
		"--output-fields", "MESSAGE,SYSLOG_IDENTIFIER,_SYSTEMD_USER_UNIT,USER_UNIT,_COMM")
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("journalctl isn't installed, so the logs can't be read")
		}
		if msg := firstLine(stderr.Bytes()); msg != "" {
			return nil, fmt.Errorf("journalctl: %v: %s", err, msg)
		}
		return nil, fmt.Errorf("journalctl: %w", err)
	}
	return out, nil
}

// ReadLogs reads what fetchmount's units logged in the last o.Since, up
// to o.Lines lines, with anything that looks like a secret redacted.
func ReadLogs(ctx context.Context, o LogOptions) Logs {
	l := Logs{Since: o.Now.Add(-o.Since), Limit: o.Lines, Lines: []LogLine{}}
	if o.Lines <= 0 {
		return l
	}
	read := o.Journal
	if read == nil {
		read = ReadJournal
	}
	b, err := read(ctx, l.Since)
	if err != nil {
		l.Error = err.Error()
		return l
	}
	l.Lines, l.Omitted = parseJournal(b, o.Lines)
	return l
}

// entry is a journal entry in journalctl's JSON. A field that isn't
// valid UTF-8 is an array of bytes; a field given more than once is an
// array of values.
type entry struct {
	Realtime   string          `json:"__REALTIME_TIMESTAMP"`
	Message    json.RawMessage `json:"MESSAGE"`
	Identifier json.RawMessage `json:"SYSLOG_IDENTIFIER"`
	Unit       json.RawMessage `json:"_SYSTEMD_USER_UNIT"`
	UserUnit   json.RawMessage `json:"USER_UNIT"`
	Comm       json.RawMessage `json:"_COMM"`
}

// field reads a journal field: a string, an array of bytes, or an array
// of either (the first is used).
func field(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var bs []byte
	var ints []int
	if json.Unmarshal(raw, &ints) == nil {
		for _, n := range ints {
			bs = append(bs, byte(n))
		}
		return strings.ToValidUTF8(string(bs), "\uFFFD")
	}
	var many []json.RawMessage
	if json.Unmarshal(raw, &many) == nil && len(many) > 0 {
		return field(many[0])
	}
	return ""
}

// fetchmount's own entries: a daemon's unit (fetchmountd@work.service),
// the tray's however it was started (an autostart unit, D-Bus
// activation, a desktop's app unit), its helpers (fetchmount-places),
// and systemd's messages about them. GNOME Shell starts apps with their
// output under its own name, so the tray's lines are also recognised by
// the prefix it gives them.
func ours(e entry) bool {
	for _, u := range []string{field(e.Unit), field(e.UserUnit)} {
		if strings.Contains(strings.ToLower(u), "fetchmount") {
			return true
		}
	}
	return strings.HasPrefix(field(e.Identifier), "fetchmount") || strings.HasPrefix(field(e.Message), "fetchmount-tray: ")
}

// source names who logged an entry: a daemon by its unit, since every
// profile's daemon is fetchmountd; the tray as fetchmount-tray, since
// its unit's name depends on how it was started and its program is
// python3; anything else by its name.
func source(e entry) string {
	u := field(e.Unit)
	if strings.HasPrefix(u, "fetchmountd@") {
		return strings.TrimSuffix(u, ".service")
	}
	if l := strings.ToLower(u); strings.Contains(l, "fetchmount.tray") || strings.Contains(l, `fetchmount\x2dtray`) ||
		strings.HasPrefix(field(e.Message), "fetchmount-tray: ") {
		return "fetchmount-tray"
	}
	if id := field(e.Identifier); id != "" {
		return id
	}
	if c := field(e.Comm); c != "" {
		return c
	}
	return u
}

// parseJournal keeps fetchmount's lines from journalctl's JSON, the last
// max of them, redacted. It also says how many earlier ones it left out.
func parseJournal(b []byte, max int) (lines []LogLine, omitted int) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var e entry
		if json.Unmarshal(sc.Bytes(), &e) != nil || !ours(e) {
			continue
		}
		var t time.Time
		if us, err := strconv.ParseInt(e.Realtime, 10, 64); err == nil {
			t = time.UnixMicro(us)
		}
		src := source(e)
		for _, m := range strings.Split(strings.TrimRight(field(e.Message), "\n"), "\n") {
			// The tray's prefix says what Source already says.
			m = strings.TrimPrefix(m, "fetchmount-tray: ")
			lines = append(lines, LogLine{Time: t, Source: src, Message: Redact(m)})
		}
	}
	if len(lines) > max {
		omitted = len(lines) - max
		lines = lines[omitted:]
	}
	if lines == nil {
		lines = []LogLine{}
	}
	return lines, omitted
}

const redacted = "<redacted>"

// What looks like a secret in a log line. Redaction errs on the side of
// hiding: a report is meant to be pasted publicly, and a hidden value
// rarely matters for a bug report.
var (
	// "Bearer …" and "Basic …" credentials, as in an Authorization
	// header.
	authScheme = regexp.MustCompile(`(?i)\b(bearer|basic)(\s+)[A-Za-z0-9._~+/=-]{8,}`)
	// A secret-sounding key with a value: token=…, "access_token":"…",
	// password: …, client_secret=…, X-Amz-Signature=…, as slog, JSON,
	// headers and URL queries write them.
	secretKey = regexp.MustCompile(`(?i)((?:^|[^A-Za-z0-9])[A-Za-z0-9_.-]*(?:token|secret|password|passwd|pass|pwd|apikey|api_key|api-key|auth|authorization|credential|credentials|signature|sig|cookie|key)` +
		`\\?["']?\s*[:=]\s*\\?["']?)([^\s"'\\&,;<>{}\[\]]+)`)
	// An OAuth code or state in a URL's query.
	oauthQuery = regexp.MustCompile(`([?&](?:code|state)=)[^&\s"'<>]+`)
	// A password in a URL: scheme://user:password@host.
	urlPassword = regexp.MustCompile(`(://[^/\s:@]+:)[^/\s@]+@`)
	// A JSON Web Token.
	jwt = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]*`)
	// A long run of mixed-case letters and digits, as OAuth access and
	// refresh tokens are. Paths and file names have "/", "." or spaces
	// in them often enough not to match; hex hashes have no capitals.
	opaque = regexp.MustCompile(`[A-Za-z0-9_+=~-]{40,}`)
)

// Redact hides anything in a log line that looks like a secret.
func Redact(s string) string {
	s = authScheme.ReplaceAllString(s, "${1}${2}"+redacted)
	s = secretKey.ReplaceAllString(s, "${1}"+redacted)
	s = oauthQuery.ReplaceAllString(s, "${1}"+redacted)
	s = urlPassword.ReplaceAllString(s, "${1}"+redacted+"@")
	s = jwt.ReplaceAllString(s, redacted)
	s = opaque.ReplaceAllStringFunc(s, func(m string) string {
		var upper, lower, digit bool
		for _, r := range m {
			switch {
			case r >= 'A' && r <= 'Z':
				upper = true
			case r >= 'a' && r <= 'z':
				lower = true
			case r >= '0' && r <= '9':
				digit = true
			}
		}
		if upper && lower && digit {
			return redacted
		}
		return m
	})
	return s
}
