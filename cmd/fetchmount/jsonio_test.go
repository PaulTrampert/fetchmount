package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/lib/oauthutil"
)

// A backend whose set-up is like an OAuth one's: a browser sign-in, then
// a choice (OneDrive's drive, say).
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "jsontest",
		Description: "JSON protocol test backend",
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			return nil, errors.New("not a real backend")
		},
		Options: []fs.Option{{Name: "region", Help: "Region.", Default: "global"}},
		Config: func(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
			switch in.State {
			case "":
				if err := oauthutil.OpenURL("http://127.0.0.1:53682/auth?state=x"); err != nil {
					return nil, err
				}
				m.Set("token", `{"access_token":"t"}`)
				return fs.ConfigChooseExclusiveFixed("drive", "config_drive", "Which drive?", []fs.OptionExample{
					{Value: "a", Help: "Drive A"}, {Value: "b", Help: "Drive B"},
				})
			case "drive":
				m.Set("drive", in.Result)
				return nil, nil
			}
			return nil, errors.New("bad state " + in.State)
		},
	})
}

// lines decodes the JSON lines of the protocol.
func lines(t *testing.T, out string) []jsonMsg {
	t.Helper()
	var ms []jsonMsg
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(l, "{") {
			continue // cobra's "Error:" line goes to the same buffer in tests
		}
		var m jsonMsg
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		ms = append(ms, m)
	}
	return ms
}

func types(ms []jsonMsg) string {
	var ts []string
	for _, m := range ms {
		ts = append(ts, m.Type)
	}
	return strings.Join(ts, ",")
}

func TestJSONAdd(t *testing.T) {
	run, dir := setupCLI(t)
	var opened []string
	old := oauthutil.OpenURL
	oauthutil.OpenURL = func(u string) error { opened = append(opened, u); return nil }
	t.Cleanup(func() { oauthutil.OpenURL = old; jsonOut = nil })

	// A refused answer is asked again, with the reason.
	out, err := run(`{"settings":{"region":"de"}}`+"\n"+`{"answer":"c"}`+"\n"+`{"answer":"b"}`+"\n",
		"remote", "add", "od", "jsontest", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	ms := lines(t, out)
	if types(ms) != "browser,question,question,done" {
		t.Fatalf("messages: %s\n%s", types(ms), out)
	}
	if ms[0].URL != "http://127.0.0.1:53682/auth?state=x" || len(opened) != 1 {
		t.Errorf("browser %+v, opened %v", ms[0], opened)
	}
	q := ms[1]
	if q.Name != "config_drive" || !q.Exclusive || len(q.Examples) != 2 || q.Examples[1].Help != "Drive B" || q.Error != "" {
		t.Errorf("question %+v", q)
	}
	if !strings.Contains(ms[2].Error, `"c" isn't one of the choices`) {
		t.Errorf("second ask %+v", ms[2])
	}
	b, _ := os.ReadFile(filepath.Join(dir, "config", "fetchmount", "remotes.conf"))
	if !strings.Contains(string(b), "drive = b") || !strings.Contains(string(b), "region = de") {
		t.Errorf("remotes.conf:\n%s", b)
	}

	// Closing the input cancels, and leaves no remote behind.
	out, err = run("", "remote", "add", "od2", "jsontest", "--json")
	if err == nil {
		t.Fatalf("cancelled add succeeded:\n%s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config", "fetchmount", "remotes.conf")); strings.Contains(string(b), "od2") {
		t.Errorf("cancelled remote left behind:\n%s", b)
	}

	// Reconnect asks the same way.
	out, err = run(`{"settings":{}}`+"\n"+`{"answer":"a"}`+"\n", "remote", "reconnect", "od", "--json")
	if err != nil || types(lines(t, out)) != "browser,question,done" {
		t.Errorf("reconnect: %v\n%s", err, out)
	}
	if _, err := run("", "remote", "reconnect", "od", "region=us"); err == nil {
		t.Error("reconnect changed a setting")
	}

	// The settings line ends the input: nothing to answer the choice with.
	if _, err := run(`{"settings":{}}`+"\n", "remote", "add", "od3", "jsontest", "--json"); err == nil {
		t.Error("add without an answer succeeded")
	}

	// edit --json changes just the settings given, passwords included.
	out, err = run(`{"settings":{"region":"cn"}}`+"\n", "remote", "edit", "od", "--json")
	if err != nil || types(lines(t, out)) != "done" {
		t.Errorf("edit: %v\n%s", err, out)
	}

	// show --json lists secrets by key only.
	out, err = run("", "remote", "show", "od", "--json")
	var shown struct {
		Type     string
		Settings map[string]string
		Secrets  []string
	}
	if err != nil || json.Unmarshal([]byte(out), &shown) != nil {
		t.Fatalf("show: %v %q", err, out)
	}
	if shown.Type != "jsontest" || shown.Settings["drive"] != "a" || shown.Settings["region"] != "cn" || strings.Join(shown.Secrets, ",") != "token" ||
		strings.Contains(out, "access_token") {
		t.Errorf("show: %s", out)
	}
}

func TestRemoteListJSON(t *testing.T) {
	run, dir := setupCLI(t)
	if out, err := run("", "remote", "list", "--json"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Errorf("empty: %q %v", out, err)
	}
	run("", "remote", "add", "nas", "sftp", "host=nas.lan")
	run("", "init", "p", "--local", filepath.Join(dir, "P"), "--remote", "nas:x", "--no-check", "--no-start")
	out, _ := run("", "remote", "list", "--json")
	if strings.TrimSpace(out) != `[{"name":"nas","type":"sftp","used_by":["p"]}]` {
		t.Errorf("list: %s", out)
	}
}

func TestRemoteLs(t *testing.T) {
	run, dir := setupCLI(t)
	data := filepath.Join(dir, "data")
	os.MkdirAll(filepath.Join(data, "Work", "deep"), 0o755)
	os.MkdirAll(filepath.Join(data, "archive"), 0o755)
	os.WriteFile(filepath.Join(data, "a.txt"), []byte("hi"), 0o644)
	if out, err := run("", "remote", "add", "loc", "local"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out, err := run("", "remote", "ls", "loc:"+data, "--json", "--dirs")
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	var es []struct {
		Name string
		Dir  bool
	}
	if err := json.Unmarshal([]byte(out), &es); err != nil || len(es) != 2 || es[0].Name != "archive" || es[1].Name != "Work" {
		t.Errorf("%q: %v", out, err)
	}
	if out, _ := run("", "remote", "ls", "loc:"+data); !strings.Contains(out, "archive/\nWork/\na.txt") {
		t.Errorf("plain: %q", out)
	}
	if _, err := run("", "remote", "ls", "nope:x"); err == nil || !strings.Contains(err.Error(), `no remote "nope"`) {
		t.Errorf("unknown remote: %v", err)
	}
}
