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

	calls = fake(t, true, "")
	Exclude(ctx, "/home/u/Cloud/", log)
	if strings.Join(*calls, "|") != "balooctl6 config add excludeFolders /home/u/Cloud" {
		t.Errorf("calls %v", *calls)
	}
}
