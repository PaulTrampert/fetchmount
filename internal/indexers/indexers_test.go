package indexers

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

func fake(t *testing.T, installed bool, listed string) *[]string {
	t.Helper()
	// Exclude also writes network_mounts.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var calls []string
	oldCmd, oldLook := Command, LookPath
	t.Cleanup(func() { Command, LookPath = oldCmd, oldLook })
	LookPath = func(name string) (string, error) {
		if installed {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	Command = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if name == "gsettings" && args[0] == "get" {
			if listed == "" {
				return nil, errors.New("exit status 1: No such schema “org.freedesktop.Tracker3.Miner.Files”")
			}
			return []byte(listed + "\n"), nil
		}
		return nil, nil
	}
	return &calls
}

func TestBaloo(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	ctx := context.Background()

	calls := fake(t, false, "")
	Exclude(ctx, "/home/u/Cloud", log)
	if len(*calls) != 0 {
		t.Errorf("without Baloo: %v", *calls)
	}

	calls = fake(t, true, "")
	Exclude(ctx, "/home/u/Cloud/", log)
	if strings.Join(*calls, "|") != "balooctl6 config add excludeFolders /home/u/Cloud|gsettings get org.freedesktop.Tracker3.Miner.Files ignored-directories" {
		t.Errorf("calls %v", *calls)
	}
}

func TestLocalSearch(t *testing.T) {
	ctx := context.Background()
	const get = "gsettings get org.freedesktop.Tracker3.Miner.Files ignored-directories"
	for _, tc := range []struct{ listed, set string }{
		{"['po', 'CVS']", "['po', 'CVS', '/home/u/My Cloud']"},
		{"@as []", "['/home/u/My Cloud']"},
		{`['po', "it's"]`, `['po', 'it\'s', '/home/u/My Cloud']`},
		{"['po', '/home/u/My Cloud']", ""}, // already there
	} {
		calls := fake(t, true, tc.listed)
		excludeLocalSearch(ctx, "/home/u/My Cloud/")
		want := []string{get}
		if tc.set != "" {
			want = append(want, "gsettings set org.freedesktop.Tracker3.Miner.Files ignored-directories "+tc.set)
		}
		if strings.Join(*calls, "|") != strings.Join(want, "|") {
			t.Errorf("%s: calls\n%v\nwant\n%v", tc.listed, *calls, want)
		}
	}
}

func TestParseStrings(t *testing.T) {
	for _, bad := range []string{"", "[", "['a'", "['a' 'b']", "[a]"} {
		if _, err := parseStrings(bad); err == nil {
			t.Errorf("parseStrings(%q) succeeded", bad)
		}
	}
	got, err := parseStrings(`['a\\b', "c'd", 'e\'f']`)
	if err != nil || strings.Join(got, "|") != `a\b|c'd|e'f` {
		t.Errorf("got %q, %v", got, err)
	}
	if back, _ := parseStrings(formatStrings(got)); strings.Join(back, "|") != strings.Join(got, "|") {
		t.Errorf("round trip: %q", back)
	}
}
