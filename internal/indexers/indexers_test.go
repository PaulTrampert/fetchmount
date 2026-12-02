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
		if args[1] == "list" {
			return []byte(listed), nil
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

	calls = fake(t, true, "/home/u/.cache\n/home/u/CloudOld\n")
	Exclude(ctx, "/home/u/Cloud/", log)
	want := []string{"balooctl6 config list excludeFolders", "balooctl6 config add excludeFolders /home/u/Cloud"}
	if strings.Join(*calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls %v", *calls)
	}

	for _, listed := range []string{"/home/u/Cloud\n", "/home/u/Cloud/\n", "/home/u\n"} {
		calls = fake(t, true, listed)
		Exclude(ctx, "/home/u/Cloud", log)
		if len(*calls) != 1 {
			t.Errorf("already excluded by %q: %v", listed, *calls)
		}
	}
}
