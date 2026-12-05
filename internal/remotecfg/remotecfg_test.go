package remotecfg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/config/obscure"
)

// A backend with the kinds of question real ones ask: plain and password
// options, an advanced one, and, after them, a yes/no question and a
// choice (as an OAuth backend asks whether to sign in, then which drive).
func init() {
	fs.Register(&fs.RegInfo{
		Name:        "cfgtest",
		Description: "remotecfg test backend",
		NewFs: func(ctx context.Context, name, root string, m configmap.Mapper) (fs.Fs, error) {
			return nil, errors.New("not a real backend")
		},
		Options: []fs.Option{
			{Name: "host", Help: "Host to connect to.", Required: true},
			{Name: "pass", Help: "Password.", IsPassword: true},
			{Name: "port", Help: "Port.", Default: 22},
			{Name: "tuning", Help: "Something advanced.", Advanced: true},
		},
		Config: func(ctx context.Context, name string, m configmap.Mapper, in fs.ConfigIn) (*fs.ConfigOut, error) {
			switch in.State {
			case "":
				return fs.ConfigConfirm("signin", true, "config_signin", "Sign in now?")
			case "signin":
				if in.Result == "false" {
					return nil, nil
				}
				if host, _ := m.Get("host"); host == "fail" {
					return nil, errors.New("sign-in failed")
				}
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

func setup(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "remotes.conf")
	if err := Use(p, true); err != nil {
		t.Fatal(err)
	}
	return p
}

// answers replies to questions by option name and records what was asked.
type answers struct {
	m     map[string]string
	asked []string
	qs    map[string]Question
}

func (a *answers) Ask(ctx context.Context, q Question) (string, error) {
	if q.Option == nil {
		return "", nil
	}
	a.asked = append(a.asked, q.Option.Name)
	if a.qs == nil {
		a.qs = map[string]Question{}
	}
	a.qs[q.Option.Name] = q
	v, ok := a.m[q.Option.Name]
	if !ok {
		return "", errors.New("unexpected question " + q.Option.Name)
	}
	return v, nil
}

func value(name, key string) string {
	v, _ := config.LoadedData().GetValue(name, key)
	return v
}

func TestKind(t *testing.T) {
	setup(t)
	config.LoadedData().SetValue("od", "type", "onedrive")
	config.LoadedData().SetValue("nc", "type", "webdav")
	config.LoadedData().SetValue("nc", "vendor", "nextcloud")
	config.LoadedData().SetValue("secret", "type", "crypt")
	config.LoadedData().SetValue("secret", "remote", "od:private")
	t.Setenv("RCLONE_CONFIG_ENV_REMOTE_TYPE", "dropbox")
	for _, tc := range []struct{ spec, typ, vendor string }{
		{"od:", "onedrive", ""},
		{"nc:Documents", "webdav", "nextcloud"},
		{"secret:", "crypt", ""},
		{"env-remote:x", "dropbox", ""},
		{":sftp,host=example.com:data", "sftp", ""},
		{"missing:", "", ""},
		{"/local/path", "", ""},
	} {
		typ, vendor := Kind(tc.spec)
		if typ != tc.typ || vendor != tc.vendor {
			t.Errorf("Kind(%q) = %q, %q; want %q, %q", tc.spec, typ, vendor, tc.typ, tc.vendor)
		}
	}
}

func TestDefaultPath(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	t.Setenv(EnvPath, "")
	if p, _ := DefaultPath(""); p != "/cfg/fetchmount/remotes.conf" {
		t.Errorf("default = %q", p)
	}
	t.Setenv(EnvPath, "/elsewhere.conf")
	if p, _ := DefaultPath(""); p != "/elsewhere.conf" {
		t.Errorf("with $%s = %q", EnvPath, p)
	}
	if p, _ := DefaultPath("/flag.conf"); p != "/flag.conf" {
		t.Errorf("with override = %q", p)
	}
}

func TestCreateWithSettings(t *testing.T) {
	path := setup(t)
	ask := &answers{m: map[string]string{"config_signin": "true", "config_drive": "b"}}
	err := Create(context.Background(), "work", "cfgtest", map[string]string{"host": "h.example", "pass": "s3cret"}, false, ask)
	if err != nil {
		t.Fatal(err)
	}
	// Only the backend's own questions: the settings were given.
	if want := []string{"config_signin", "config_drive"}; !reflect.DeepEqual(ask.asked, want) {
		t.Errorf("asked %v, want %v", ask.asked, want)
	}
	if !ask.qs["config_signin"].IsConfirm() {
		t.Error("sign-in question isn't a yes/no question")
	}
	if got := value("work", "host"); got != "h.example" {
		t.Errorf("host = %q", got)
	}
	if got := obscure.MustReveal(value("work", "pass")); got != "s3cret" {
		t.Errorf("pass revealed = %q (stored %q)", got, value("work", "pass"))
	}
	if got := value("work", "drive"); got != "b" {
		t.Errorf("drive = %q", got)
	}
	// Answers to set-up questions aren't settings.
	for _, k := range config.LoadedData().GetKeyList("work") {
		if strings.HasPrefix(k, "config_") {
			t.Errorf("saved %s", k)
		}
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v, want 0600", st.Mode().Perm())
	}
}

func TestCreateWizard(t *testing.T) {
	setup(t)
	ask := &answers{m: map[string]string{
		"host": "h", "pass": "pw", "port": "2222", "config_fs_advanced": "false",
		"config_signin": "false",
	}}
	if err := Create(context.Background(), "w", "cfgtest", nil, true, ask); err != nil {
		t.Fatal(err)
	}
	if want := []string{"host", "pass", "port", "config_fs_advanced", "config_signin"}; !reflect.DeepEqual(ask.asked, want) {
		t.Errorf("asked %v, want %v", ask.asked, want)
	}
	if !ask.qs["pass"].Option.IsPassword {
		t.Error("pass not asked as a password")
	}
	if value("w", "port") != "2222" || obscure.MustReveal(value("w", "pass")) != "pw" {
		t.Errorf("port %q pass %q", value("w", "port"), value("w", "pass"))
	}
}

func TestCreateBadAnswer(t *testing.T) {
	setup(t)
	ask := &answers{m: map[string]string{"host": "h", "pass": "", "port": "not a number"}}
	err := Create(context.Background(), "w", "cfgtest", nil, true, ask)
	if err == nil || !strings.Contains(err.Error(), "port") {
		t.Errorf("err = %v, want one about port", err)
	}
	if Exists("w") {
		t.Error("half-made remote left behind")
	}
}

func TestCreateFailureLeavesNothing(t *testing.T) {
	path := setup(t)
	ask := &answers{m: map[string]string{"config_signin": "true"}}
	err := Create(context.Background(), "w", "cfgtest", map[string]string{"host": "fail"}, false, ask)
	if err == nil || !strings.Contains(err.Error(), "sign-in failed") {
		t.Fatalf("err = %v", err)
	}
	if Exists("w") {
		t.Error("half-made remote left in memory")
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "[w]") {
		t.Errorf("half-made remote left in the file:\n%s", b)
	}
}

func TestCreateCancelled(t *testing.T) {
	setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	ask := AskerFunc(func(context.Context, Question) (string, error) {
		cancel()
		return "", context.Canceled
	})
	if err := Create(ctx, "w", "cfgtest", map[string]string{"host": "h"}, false, ask); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if Exists("w") {
		t.Error("cancelled remote left behind")
	}
}

func TestCreateNonInteractive(t *testing.T) {
	setup(t)
	err := Create(context.Background(), "w", "cfgtest", map[string]string{"host": "h"}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "config_signin=VALUE") {
		t.Errorf("err = %v, want a hint to give config_signin", err)
	}
	// Answers given as settings need no asking.
	err = Create(context.Background(), "w", "cfgtest", map[string]string{"host": "h", "config_signin": "true", "config_drive": "a"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if value("w", "drive") != "a" {
		t.Errorf("drive = %q", value("w", "drive"))
	}
}

func TestCreateRefuses(t *testing.T) {
	setup(t)
	ctx := context.Background()
	if err := Create(ctx, "w", "nosuchtype", nil, false, nil); err == nil {
		t.Error("unknown type accepted")
	}
	if err := Create(ctx, "w", "cfgtest", map[string]string{"hots": "typo"}, false, nil); err == nil || !strings.Contains(err.Error(), "hots") {
		t.Errorf("unknown key: err = %v", err)
	}
	if err := Create(ctx, "bad name!", "cfgtest", nil, false, nil); err == nil {
		t.Error("bad name accepted")
	}
	if err := Create(ctx, "w", "cfgtest", map[string]string{"host": "h", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := Create(ctx, "w", "cfgtest", map[string]string{"host": "h2", "config_signin": "false"}, false, nil); err == nil {
		t.Error("existing remote replaced")
	}
	if value("w", "host") != "h" {
		t.Error("existing remote changed")
	}
}

func TestEditShowsCurrentValues(t *testing.T) {
	setup(t)
	ctx := context.Background()
	if err := Create(ctx, "w", "cfgtest", map[string]string{"host": "old", "pass": "pw", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	stored := value("w", "pass")
	defaults := map[string]string{}
	ask := AskerFunc(func(_ context.Context, q Question) (string, error) {
		d := fmt.Sprint(q.Option.Default)
		defaults[q.Option.Name] = d
		switch q.Option.Name {
		case "host":
			return "new", nil
		case "config_fs_advanced", "config_signin":
			return "false", nil
		}
		return d, nil // keep
	})
	if err := Edit(ctx, "w", ask); err != nil {
		t.Fatal(err)
	}
	if defaults["host"] != "old" {
		t.Errorf("host default %v, want the current value", defaults["host"])
	}
	if value("w", "host") != "new" {
		t.Errorf("host = %q", value("w", "host"))
	}
	if value("w", "pass") != stored {
		t.Errorf("kept password changed: %q -> %q", stored, value("w", "pass"))
	}
}

func TestReconnect(t *testing.T) {
	setup(t)
	ctx := context.Background()
	if err := Create(ctx, "w", "cfgtest", map[string]string{"host": "h", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	ask := &answers{m: map[string]string{"config_signin": "true", "config_drive": "a"}}
	if err := Reconnect(ctx, "w", nil, ask); err != nil {
		t.Fatal(err)
	}
	if value("w", "drive") != "a" {
		t.Errorf("drive = %q", value("w", "drive"))
	}
}

func TestSet(t *testing.T) {
	setup(t)
	if err := Create(context.Background(), "w", "cfgtest", map[string]string{"host": "h", "tuning": "x", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := Set("w", map[string]string{"pass": "pw", "tuning": ""}); err != nil {
		t.Fatal(err)
	}
	if obscure.MustReveal(value("w", "pass")) != "pw" {
		t.Errorf("pass = %q", value("w", "pass"))
	}
	if _, ok := config.LoadedData().GetValue("w", "tuning"); ok {
		t.Error("empty value didn't remove the key")
	}
	if err := Set("w", map[string]string{"type": "local"}); err == nil {
		t.Error("type changed")
	}
	if err := Set("w", map[string]string{"nope": "1"}); err == nil {
		t.Error("unknown key accepted")
	}
	if err := Set("missing", map[string]string{"host": "h"}); err == nil {
		t.Error("missing remote accepted")
	}
}

func TestRenameDelete(t *testing.T) {
	setup(t)
	if err := Create(context.Background(), "a", "cfgtest", map[string]string{"host": "h", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := Create(context.Background(), "c", "cfgtest", map[string]string{"host": "h", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if err := Rename("a", "c"); err == nil {
		t.Error("renamed onto an existing remote")
	}
	if err := Rename("a", "b"); err != nil {
		t.Fatal(err)
	}
	if Exists("a") || value("b", "host") != "h" || value("b", "type") != "cfgtest" {
		t.Errorf("after rename: a=%v b=%v", Exists("a"), List())
	}
	if err := Delete("b"); err != nil {
		t.Fatal(err)
	}
	if got := List(); len(got) != 1 || got[0].Name != "c" {
		t.Errorf("List = %v", got)
	}
	if err := Delete("b"); err == nil {
		t.Error("deleted a missing remote")
	}
}

func TestShowHidesSecrets(t *testing.T) {
	setup(t)
	if err := Create(context.Background(), "w", "cfgtest", map[string]string{"host": "h", "pass": "pw", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	config.LoadedData().SetValue("w", "token", `{"access_token":"x"}`)
	typ, ss, err := Show("w")
	if err != nil || typ != "cfgtest" {
		t.Fatal(typ, err)
	}
	got := map[string]Setting{}
	for _, s := range ss {
		got[s.Key] = s
	}
	if got["host"].Value != "h" || got["host"].Secret {
		t.Errorf("host = %+v", got["host"])
	}
	for _, k := range []string{"pass", "token"} {
		if !got[k].Secret || strings.Contains(got[k].Value, "x") || got[k].Value == value("w", "pass") {
			t.Errorf("%s shown: %+v", k, got[k])
		}
	}
}

func TestImport(t *testing.T) {
	setup(t)
	src := filepath.Join(t.TempDir(), "rclone.conf")
	os.WriteFile(src, []byte("[one]\ntype = local\n\n[two]\ntype = sftp\nhost = x\ntoken = {\"a\":1}\n"), 0o600)
	if err := Create(context.Background(), "two", "cfgtest", map[string]string{"host": "mine", "config_signin": "false"}, false, nil); err != nil {
		t.Fatal(err)
	}
	copied, skipped, err := Import(src, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(copied, []string{"one"}) || !reflect.DeepEqual(skipped, []string{"two"}) {
		t.Errorf("copied %v skipped %v", copied, skipped)
	}
	if value("two", "host") != "mine" {
		t.Error("existing remote replaced without asking")
	}
	if _, _, err := Import(src, []string{"two"}, true); err != nil {
		t.Fatal(err)
	}
	if value("two", "host") != "x" || value("two", "type") != "sftp" || value("two", "token") != `{"a":1}` {
		t.Errorf("two after replace: %v %v %v", value("two", "host"), value("two", "type"), value("two", "token"))
	}
	if _, _, err := Import(src, []string{"three"}, false); err == nil {
		t.Error("imported a missing remote")
	}
}

func TestDriveDefaults(t *testing.T) {
	ri, err := fs.Find("drive")
	if err != nil {
		t.Fatal(err)
	}
	s := withDefaults(ri, map[string]string{"client_id": "id"})
	if _, ok := s["skip_gdocs"]; ok || s[sharedClientIDKey] != "false" || s["client_id"] != "id" {
		t.Errorf("drive defaults: %v", s)
	}
	o := explain(ri, ri.Options.Get("client_id"))
	if !o.Required || !strings.Contains(o.Help, "docs/remotes.md") {
		t.Errorf("client_id question: required=%v help=%q", o.Required, o.Help)
	}
}

func TestExplainAuthorize(t *testing.T) {
	ri, _ := fs.Find("onedrive")
	o := explain(ri, &fs.Option{Name: "config_token", Help: "Execute:\n\trclone authorize \"onedrive\"\nThen paste"})
	if !strings.Contains(o.Help, `fetchmount remote authorize "onedrive"`) {
		t.Errorf("help = %q", o.Help)
	}
}

func TestNameOf(t *testing.T) {
	for spec, want := range map[string]string{
		"work:docs": "work", "work:": "work", ":sftp,host=x:p": "", "/local/path": "", "od,drive_type=x:a": "od",
	} {
		if got := NameOf(spec); got != want {
			t.Errorf("NameOf(%q) = %q, want %q", spec, got, want)
		}
	}
}
