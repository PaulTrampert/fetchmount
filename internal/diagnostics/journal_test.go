package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// jentry is a journal entry as journalctl -o json prints it.
func jentry(t *testing.T, us int64, fields map[string]any) string {
	t.Helper()
	// journalctl gives every field as a string.
	m := map[string]any{"__REALTIME_TIMESTAMP": strconv.FormatInt(us, 10)}
	for k, v := range fields {
		m[k] = v
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReadLogs(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	base := now.Add(-5 * time.Minute).UnixMicro()
	lines := []string{
		// Someone else's: left out.
		jentry(t, base, map[string]any{"MESSAGE": "unrelated", "SYSLOG_IDENTIFIER": "kwin_wayland",
			"_SYSTEMD_USER_UNIT": "plasma-kwin_wayland.service"}),
		// systemd about a daemon.
		jentry(t, base+1, map[string]any{"MESSAGE": "Started fetchmountd@work.service - fetchmount daemon (work).",
			"SYSLOG_IDENTIFIER": "systemd", "_SYSTEMD_USER_UNIT": "init.scope", "USER_UNIT": "fetchmountd@work.service"}),
		// A daemon, with a secret in its line.
		jentry(t, base+2, map[string]any{"MESSAGE": `level=INFO msg="token refreshed" access_token=ya29.abcdefgh path=Docs/a.txt`,
			"SYSLOG_IDENTIFIER": "fetchmountd", "_SYSTEMD_USER_UNIT": "fetchmountd@work.service"}),
		// The tray from Plasma's autostart: its program is python3.
		jentry(t, base+3, map[string]any{"MESSAGE": "fetchmount-tray: INFO started", "SYSLOG_IDENTIFIER": "python3",
			"_SYSTEMD_USER_UNIT": "app-org.fetchmount.Tray@autostart.service"}),
		// The tray started by GNOME Shell: only its prefix says it's ours.
		jentry(t, base+4, map[string]any{"MESSAGE": "fetchmount-tray: WARNING no tray", "SYSLOG_IDENTIFIER": "org.gnome.Shell.desktop",
			"_SYSTEMD_USER_UNIT": "org.gnome.Shell@wayland.service"}),
		// A message that isn't UTF-8 comes as bytes; two lines in one.
		jentry(t, base+5, map[string]any{"MESSAGE": []int{'b', 'a', 'd', 0xff, '\n', 'x'}, "SYSLOG_IDENTIFIER": "fetchmountd",
			"_SYSTEMD_USER_UNIT": "fetchmountd@home.service"}),
		"not json",
		// The Places helper, run by hand.
		jentry(t, base+6, map[string]any{"MESSAGE": "added", "SYSLOG_IDENTIFIER": "fetchmount-places",
			"_SYSTEMD_USER_UNIT": "app-org.kde.konsole-1.scope"}),
	}
	var since time.Time
	o := LogOptions{Since: 10 * time.Minute, Lines: 100, Now: now,
		Journal: func(_ context.Context, s time.Time) ([]byte, error) {
			since = s
			return []byte(strings.Join(lines, "\n") + "\n"), nil
		}}
	l := ReadLogs(context.Background(), o)
	if !since.Equal(now.Add(-10*time.Minute)) || !l.Since.Equal(since) {
		t.Errorf("read since %s (%s)", since, l.Since)
	}
	var got []string
	for _, x := range l.Lines {
		got = append(got, x.Source+": "+x.Message)
	}
	want := []string{
		"systemd: Started fetchmountd@work.service - fetchmount daemon (work).",
		`fetchmountd@work: level=INFO msg="token refreshed" access_token=<redacted> path=Docs/a.txt`,
		"fetchmount-tray: INFO started",
		"fetchmount-tray: WARNING no tray",
		"fetchmountd@home: bad�",
		"fetchmountd@home: x",
		"fetchmount-places: added",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if l.Lines[0].Time.UnixMicro() != base+1 {
		t.Errorf("time %s", l.Lines[0].Time)
	}

	// The limit keeps the latest lines.
	o.Lines = 2
	l = ReadLogs(context.Background(), o)
	if l.Omitted != 5 || len(l.Lines) != 2 || l.Lines[0].Message != "x" || l.Limit != 2 {
		t.Errorf("limited: %+v", l)
	}

	// No lines asked for: the journal isn't read.
	o.Lines = 0
	o.Journal = func(context.Context, time.Time) ([]byte, error) { t.Error("read"); return nil, nil }
	if l = ReadLogs(context.Background(), o); len(l.Lines) != 0 || l.Error != "" {
		t.Errorf("none: %+v", l)
	}

	o.Lines = 10
	o.Journal = func(context.Context, time.Time) ([]byte, error) { return nil, errors.New("no journal") }
	if l = ReadLogs(context.Background(), o); l.Error != "no journal" || l.Lines == nil {
		t.Errorf("failed: %+v", l)
	}
}

func TestRedact(t *testing.T) {
	for in, want := range map[string]string{
		// Nothing secret: unchanged.
		`level=INFO msg="uploaded" path="Photos/2024/IMG_1234.jpg" size=123`: ``,
		`listing od:Documents: 404 Not Found`:                                ``,
		`hash 3f786850e387550fdab836ed7e6dc881de23001b`:                      ``,
		`commit da5ef03, version v0.0.3-6-gda5ef03`:                          ``,
		`/home/me/Cloud/Work/Projects/2024 Budget Final Version.xlsx`:        ``,
		// Key and value, as slog, JSON, headers and queries write them.
		`refresh failed: token=abc.def-123`:                        `refresh failed: token=<redacted>`,
		`{"access_token":"ya29.a0AfB","expiry":"2026-01-01"}`:      `{"access_token":"<redacted>","expiry":"2026-01-01"}`,
		`"token":"{\"access_token\":\"ya29.a0\"}"`:                 `"token":"{\"access_token\":\"<redacted>\"}"`,
		`password: hunter2`:                                        `password: <redacted>`,
		`client_secret=s3cr3t&grant_type=refresh_token`:            `client_secret=<redacted>&grant_type=refresh_token`,
		`GET /x?X-Amz-Signature=deadbeef&X-Amz-Date=1`:             `GET /x?X-Amz-Signature=<redacted>&X-Amz-Date=1`,
		`Cookie: session=abcdef`:                                   `Cookie: <redacted>`,
		`Authorization: Bearer abcdefghijklmnop`:                   `Authorization: <redacted> <redacted>`,
		`sent bearer abcdefghijklmnop`:                             `sent bearer <redacted>`,
		`http://localhost:53682/?code=4/0Adeu5BW&state=xyz&scope`:  `http://localhost:53682/?code=<redacted>&state=<redacted>&scope`,
		`dial https://me:hunter2@dav.example.com/remote.php`:       `dial https://me:<redacted>@dav.example.com/remote.php`,
		`id eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.c2lnbmF0dXJl`: `id <redacted>`,
		// A long opaque token on its own.
		`got 1//0gAbCdEfGhIjKlMnOpQrStUvWxYz0123456789AbCdEf for od`: `got 1//<redacted> for od`,
	} {
		if want == "" {
			want = in
		}
		if got := Redact(in); got != want {
			t.Errorf("Redact(%q)\n = %q\nwant %q", in, got, want)
		}
	}
}
