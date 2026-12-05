// Package remotecfg sets up rclone remotes in fetchmount's own rclone config
// file (PLAN.md §14, M5), using rclone's config code as a library: no
// rclone program is needed.
//
// Questions are asked through rclone's configuration state machine (the
// one behind `rclone config` and the rc API), one at a time, through an
// Asker. The CLI asks them on the terminal; a GUI can ask them its own way
// and still get rclone's exact flow, including OAuth in the browser.
package remotecfg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/fs/config/configfile"
	"github.com/rclone/rclone/fs/config/obscure"
	"github.com/rclone/rclone/fs/fspath"
	"github.com/rclone/rclone/fs/rc"
	"github.com/unknwon/goconfig"

	// Every backend can be set up, as every backend can be used (M4).
	_ "github.com/PaulTrampert/fetchmount/internal/remote"
)

// EnvPath names the environment variable that overrides the default
// location of fetchmount's rclone config file.
const EnvPath = "FETCHMOUNT_REMOTES"

// DefaultPath returns where fetchmount keeps its remotes: override if set,
// else $FETCHMOUNT_REMOTES, else $XDG_CONFIG_HOME/fetchmount/remotes.conf. It is
// a file in rclone's format, separate from rclone's own, so fetchmount never
// changes a remote rclone uses (and the other way round).
func DefaultPath(override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if p := os.Getenv(EnvPath); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "fetchmount", "remotes.conf"), nil
}

// RcloneDefaultPath returns the config file rclone itself would use:
// $RCLONE_CONFIG, else $XDG_CONFIG_HOME/rclone/rclone.conf, else the old
// ~/.rclone.conf if only that exists.
func RcloneDefaultPath() (string, error) {
	if p := os.Getenv("RCLONE_CONFIG"); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "rclone", "rclone.conf")
	if _, err := os.Stat(p); err != nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			old := filepath.Join(home, ".rclone.conf")
			if _, err := os.Stat(old); err == nil {
				return old, nil
			}
		}
	}
	return p, nil
}

// Use makes rclone read and write remotes in the file at path. With
// create set, a missing file is created empty (owner-only: it will hold
// passwords and tokens), so rclone doesn't report it missing. It can be
// called again (tests do).
func Use(path string, create bool) error {
	if path == "" {
		return errors.New("remotecfg: no config file path")
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			err = f.Close()
		} else if errors.Is(err, os.ErrExist) {
			err = nil
		}
		if err != nil {
			return err
		}
	}
	if err := config.SetConfigPath(path); err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil && !create {
		// Nothing to read (rclone would complain that it is missing):
		// start with no remotes, in memory.
		config.SetData(&memory{})
		return nil
	}
	configfile.Install()
	return nil
}

// memory is an empty in-memory config, for when the file doesn't exist.
type memory struct{ gc *goconfig.ConfigFile }

func (m *memory) c() *goconfig.ConfigFile {
	if m.gc == nil {
		m.gc, _ = goconfig.LoadFromReader(bytes.NewReader(nil))
	}
	return m.gc
}
func (m *memory) GetSectionList() []string { return m.c().GetSectionList() }
func (m *memory) HasSection(section string) bool {
	_, err := m.c().GetSection(section)
	return err == nil
}
func (m *memory) DeleteSection(section string) { m.c().DeleteSection(section) }
func (m *memory) GetKeyList(section string) []string {
	return m.c().GetKeyList(section)
}
func (m *memory) GetValue(section, key string) (string, bool) {
	v, err := m.c().GetValue(section, key)
	return v, err == nil
}
func (m *memory) SetValue(section, key, value string) { m.c().SetValue(section, key, value) }
func (m *memory) DeleteKey(section, key string) bool  { return m.c().DeleteKey(section, key) }
func (m *memory) Load() error                         { return nil }
func (m *memory) Save() error                         { return errors.New("remotecfg: the config file doesn't exist") }
func (m *memory) Serialize() (string, error)          { return "", nil }

// Path returns the file in use.
func Path() string { return config.GetConfigPath() }

// Remote is one configured remote.
type Remote struct {
	Name, Type string
}

// List returns the remotes in the file, by name.
func List() []Remote {
	names := config.LoadedData().GetSectionList()
	sort.Strings(names)
	out := make([]Remote, 0, len(names))
	for _, n := range names {
		t, _ := config.LoadedData().GetValue(n, "type")
		out = append(out, Remote{Name: n, Type: t})
	}
	return out
}

// Exists reports whether a remote called name is in the file.
func Exists(name string) bool { return config.LoadedData().HasSection(name) }

// Defined reports whether rclone can open a remote called name: it is in
// the file, or defined in the environment (RCLONE_CONFIG_<NAME>_TYPE).
func Defined(name string) bool {
	if Exists(name) {
		return true
	}
	return os.Getenv("RCLONE_CONFIG_"+strings.ToUpper(strings.ReplaceAll(name, "-", "_"))+"_TYPE") != ""
}

// NameOf returns the remote name in a remote spec such as "work:docs",
// or "" for one that names no config section (":sftp,host=x:path", or a
// local path).
func NameOf(spec string) string {
	p, err := fspath.Parse(spec)
	if err != nil || p.Name == "" || strings.HasPrefix(p.Name, ":") {
		return ""
	}
	return p.Name
}

// Kind returns the backend type of the remote a spec names, and its
// vendor setting (webdav), or "" for what isn't known. A connection string
// (":sftp,host=x:path") gives its type. The type is that of the named
// remote itself: a crypt or alias remote is "crypt" or "alias", whatever
// it wraps.
func Kind(spec string) (typ, vendor string) {
	p, err := fspath.Parse(spec)
	if err != nil || p.Name == "" {
		return "", ""
	}
	if strings.HasPrefix(p.Name, ":") {
		typ, _, _ = strings.Cut(p.Name[1:], ",")
		return typ, ""
	}
	get := func(key string) string {
		if v, ok := config.LoadedData().GetValue(p.Name, key); ok {
			return v
		}
		return os.Getenv("RCLONE_CONFIG_" + strings.ToUpper(strings.ReplaceAll(p.Name, "-", "_")) + "_" + strings.ToUpper(key))
	}
	return get("type"), get("vendor")
}

// CheckName returns an error if name can't be used for a new remote.
func CheckName(name string) error {
	if err := fspath.CheckConfigName(name); err != nil {
		return fmt.Errorf("can't use %q as a remote name: %w", name, err)
	}
	if Exists(name) {
		return fmt.Errorf("remote %q already exists", name)
	}
	return nil
}

// Setting is one key of a remote, for showing it.
type Setting struct {
	Key, Value string
	// Secret is set when Value was hidden: a password (stored obscured,
	// which isn't encryption) or a token, client secret or other value
	// rclone marks sensitive.
	Secret bool
}

// Show returns a remote's settings in file order, with secrets hidden.
func Show(name string) (typ string, settings []Setting, err error) {
	if !Exists(name) {
		return "", nil, fmt.Errorf("no remote %q in %s", name, Path())
	}
	typ, _ = config.LoadedData().GetValue(name, "type")
	ri, _ := fs.Find(typ) // nil for an unknown type: then everything but "type" is hidden
	for _, k := range config.LoadedData().GetKeyList(name) {
		v, _ := config.LoadedData().GetValue(name, k)
		s := Setting{Key: k, Value: v}
		if k != "type" && v != "" && secret(ri, k) {
			s.Value, s.Secret = "(hidden)", true
		}
		settings = append(settings, s)
	}
	return typ, settings, nil
}

// secret reports whether a key's value must not be shown: passwords
// (stored obscured, which isn't encryption), tokens, secrets and private
// keys. (rclone also marks hosts and user names sensitive, for bug
// reports; on the user's own terminal they are shown.)
func secret(ri *fs.RegInfo, key string) bool {
	if ri != nil {
		if o := ri.Options.Get(key); o != nil && o.IsPassword {
			return true
		}
	}
	for _, w := range []string{"token", "secret", "pass", "pem", "credentials", "private"} {
		if strings.Contains(key, w) {
			return true
		}
	}
	return false
}

// Backend describes a remote type.
type Backend struct {
	Name, Description string
}

// Backends returns every remote type that can be set up, by name.
func Backends() []Backend {
	var out []Backend
	for _, ri := range fs.Registry {
		if ri.Hide {
			continue
		}
		out = append(out, Backend{Name: ri.Name, Description: ri.Description})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Question is one thing the user is asked while a remote is set up.
type Question struct {
	// Option is rclone's description of the answer wanted: Name, Help,
	// Default, Examples (Exclusive: only those), Required, IsPassword. A
	// yes/no question has a bool Default and examples "true" and "false".
	// While editing, Default is the current value.
	Option *fs.Option
	// Error, if set, is why the previous answer was refused (or something
	// the backend reports, with Option nil: then there is nothing to ask).
	Error string
}

// IsConfirm reports whether q is a yes/no question.
func (q Question) IsConfirm() bool {
	o := q.Option
	if o == nil {
		return false
	}
	_, isBool := o.Default.(bool)
	return isBool && len(o.Examples) == 2 && o.Examples[0].Value == "true" && o.Examples[1].Value == "false"
}

// An Asker gets answers from the user. For a password it returns the
// password itself; returning the question's Default unchanged keeps the
// current value (which for a password is already obscured).
type Asker interface {
	Ask(ctx context.Context, q Question) (string, error)
}

// AskerFunc adapts a function to Asker.
type AskerFunc func(ctx context.Context, q Question) (string, error)

// Ask implements Asker.
func (f AskerFunc) Ask(ctx context.Context, q Question) (string, error) { return f(ctx, q) }

// Create adds a remote called name of type typ with the settings given,
// then asks whatever else the backend needs (an OAuth sign-in, for
// instance). With all set, every option is asked, as `rclone config`
// does for a new remote; settings given are used as answers. If anything
// fails, the remote isn't left half made.
func Create(ctx context.Context, name, typ string, settings map[string]string, all bool, ask Asker) (err error) {
	if err := CheckName(name); err != nil {
		return err
	}
	ri, err := fs.Find(typ)
	if err != nil {
		return fmt.Errorf("unknown remote type %q (see 'fetchmount remote types')", typ)
	}
	if err := checkKeys(ri, settings); err != nil {
		return err
	}
	settings = withDefaults(ri, settings)
	defer func() {
		if err != nil {
			config.LoadedData().DeleteSection(name)
			config.SaveConfig()
		}
	}()
	params := toParams(settings)
	out, err := config.CreateRemote(ctx, name, typ, params, config.UpdateRemoteOpt{NonInteractive: true, All: all, Obscure: true})
	if err != nil {
		return err
	}
	return converse(ctx, name, ri, params, out, ask)
}

// Edit asks every option of an existing remote again, with its current
// values as the defaults, then whatever the backend asks after that (for
// an OAuth backend, whether to sign in again).
func Edit(ctx context.Context, name string, ask Asker) error {
	ri, err := find(name)
	if err != nil {
		return err
	}
	params := rc.Params{sharedClientIDKey: "false"}
	out, err := config.UpdateRemote(ctx, name, params, config.UpdateRemoteOpt{NonInteractive: true, All: true})
	if err != nil {
		return err
	}
	return converse(ctx, name, ri, params, out, ask)
}

// Reconnect runs the backend's own set-up questions again: for an OAuth
// backend, a new sign-in (for when the token was revoked or expired).
// answers answer questions of the same name (config_is_local=true).
func Reconnect(ctx context.Context, name string, answers map[string]string, ask Asker) error {
	ri, err := find(name)
	if err != nil {
		return err
	}
	if ri.Config == nil {
		return fmt.Errorf("remote %q (%s) has nothing to reconnect: change its settings with 'fetchmount remote edit'", name, ri.Name)
	}
	for k := range answers {
		if !strings.HasPrefix(k, fs.ConfigKeyEphemeralPrefix) {
			return fmt.Errorf("%s: only answers to set-up questions (config_…) can be given here; change settings with 'fetchmount remote edit'", k)
		}
	}
	params := toParams(answers)
	params["config_refresh_token"] = "true"
	params[sharedClientIDKey] = "false"
	out, err := config.UpdateRemote(ctx, name, params, config.UpdateRemoteOpt{NonInteractive: true})
	if err != nil {
		return err
	}
	return converse(ctx, name, ri, params, out, ask)
}

// Set changes settings of an existing remote without asking anything. An
// empty value removes the key. Passwords are given in plain text.
func Set(name string, settings map[string]string) error {
	ri, err := find(name)
	if err != nil {
		return err
	}
	if _, ok := settings["type"]; ok {
		return errors.New(`can't change a remote's type: delete it and add it again`)
	}
	if err := checkKeys(ri, settings); err != nil {
		return err
	}
	for k, v := range settings {
		if strings.ContainsAny(k+v, "\r\n") {
			return fmt.Errorf("%s: values can't contain line breaks", k)
		}
	}
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := settings[k]
		if v == "" {
			config.LoadedData().DeleteKey(name, k)
			continue
		}
		if o := ri.Options.Get(k); o != nil && o.IsPassword {
			if v, err = obscure.Obscure(v); err != nil {
				return err
			}
		}
		config.LoadedData().SetValue(name, k, v)
	}
	config.SaveConfig()
	return nil
}

// Rename gives a remote a new name.
func Rename(from, to string) error {
	if !Exists(from) {
		return fmt.Errorf("no remote %q in %s", from, Path())
	}
	if err := CheckName(to); err != nil {
		return err
	}
	data := config.LoadedData()
	for _, k := range data.GetKeyList(from) {
		v, _ := data.GetValue(from, k)
		data.SetValue(to, k, v)
	}
	data.DeleteSection(from)
	config.SaveConfig()
	return nil
}

// Delete removes a remote.
func Delete(name string) error {
	if !Exists(name) {
		return fmt.Errorf("no remote %q in %s", name, Path())
	}
	config.LoadedData().DeleteSection(name)
	config.SaveConfig()
	return nil
}

// Import copies remotes from another rclone config file (all of them if
// names is empty). A remote that already exists is skipped unless replace
// is set. It returns the names copied and skipped.
func Import(from string, names []string, replace bool) (copied, skipped []string, err error) {
	src, err := readFile(from)
	if err != nil {
		return nil, nil, err
	}
	all := src.GetSectionList()
	if len(names) == 0 {
		names = all
	}
	have := map[string]bool{}
	for _, n := range all {
		have[n] = true
	}
	for _, n := range names {
		if !have[n] {
			return nil, nil, fmt.Errorf("no remote %q in %s", n, from)
		}
	}
	data := config.LoadedData()
	for _, n := range names {
		if Exists(n) && !replace {
			skipped = append(skipped, n)
			continue
		}
		data.DeleteSection(n)
		for _, k := range src.GetKeyList(n) {
			v, _ := src.GetValue(n, k)
			data.SetValue(n, k, v)
		}
		copied = append(copied, n)
	}
	if len(copied) > 0 {
		config.SaveConfig()
	}
	return copied, skipped, nil
}

// ListFile returns the remotes in another rclone config file.
func ListFile(path string) ([]Remote, error) {
	src, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var out []Remote
	for _, n := range src.GetSectionList() {
		t, _ := src.GetValue(n, "type")
		out = append(out, Remote{Name: n, Type: t})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// readFile parses an rclone config file, decrypting it if it is encrypted
// (rclone asks for its password, or takes $RCLONE_CONFIG_PASS).
func readFile(path string) (*goconfig.ConfigFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := config.Decrypt(bytes.NewReader(b))
	// Our own file must never be saved with that file's password.
	config.ClearConfigPassword()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	b, err = io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	return goconfig.LoadFromReader(bytes.NewReader(b))
}

// Authorize does the browser sign-in for a remote type on this machine and
// prints the result to paste into the machine being set up (which shows
// the arguments to use), as `rclone authorize` does.
func Authorize(ctx context.Context, args []string, noBrowser bool) error {
	return config.Authorize(ctx, args, noBrowser, "")
}

func find(name string) (*fs.RegInfo, error) {
	if !Exists(name) {
		return nil, fmt.Errorf("no remote %q in %s", name, Path())
	}
	typ, _ := config.LoadedData().GetValue(name, "type")
	ri, err := fs.Find(typ)
	if err != nil {
		return nil, fmt.Errorf("remote %q: unknown type %q", name, typ)
	}
	return ri, nil
}

// checkKeys refuses settings the backend doesn't have (a typo would
// otherwise be saved and silently ignored). Keys starting "config_" are
// answers to set-up questions, not settings, and are let through.
func checkKeys(ri *fs.RegInfo, settings map[string]string) error {
	for k := range settings {
		if k == "type" || strings.HasPrefix(k, fs.ConfigKeyEphemeralPrefix) || ri.Options.Get(k) != nil {
			continue
		}
		return fmt.Errorf("%s remotes have no setting %q (see 'fetchmount remote types %s')", ri.Name, k, ri.Name)
	}
	return nil
}

// withDefaults adds the settings fetchmount needs that differ from rclone's
// defaults, unless given.
func withDefaults(_ *fs.RegInfo, settings map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range settings {
		out[k] = v
	}
	// rclone's shared OAuth client IDs (Google Drive's, for one) are
	// being retired: always go on to ask for the user's own.
	if _, ok := out[sharedClientIDKey]; !ok {
		out[sharedClientIDKey] = "false"
	}
	// Google Docs aren't set here: the daemon opens Drive remotes with
	// the options the profile's gdocs_mode needs (PLAN.md §11.1).
	return out
}

const sharedClientIDKey = "config_shared_client_id"

func toParams(m map[string]string) rc.Params {
	p := rc.Params{}
	for k, v := range m {
		p[k] = v
	}
	return p
}

// converse answers the backend's questions until it is done. params are
// passed again with every step: they answer questions of the same name.
func converse(ctx context.Context, name string, ri *fs.RegInfo, params rc.Params, out *fs.ConfigOut, ask Asker) error {
	for out != nil && out.State != "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := out.Result
		q := Question{Error: out.Error}
		if out.Option != nil {
			q.Option = explain(ri, out.Option)
		}
		switch {
		case q.Option == nil && q.Error == "":
		case ask == nil && q.Option == nil:
			return errors.New(q.Error)
		case ask == nil:
			return fmt.Errorf("%s needs an answer for %q: give it as %s=VALUE", ri.Name, q.Option.Name, q.Option.Name)
		default:
			a, err := ask.Ask(ctx, q)
			if err != nil {
				return err
			}
			if q.Option != nil {
				if result, err = canonical(q.Option, a); err != nil {
					return err
				}
			}
		}
		var err error
		out, err = config.UpdateRemote(ctx, name, params, config.UpdateRemoteOpt{Continue: true, State: out.State, Result: result})
		if err != nil {
			return err
		}
	}
	return nil
}

// canonical turns an answer into what rclone stores: passwords obscured
// (unless the current, already obscured, value was kept) and typed values
// in their normal form.
func canonical(o *fs.Option, a string) (string, error) {
	if o.IsPassword {
		if a == "" || a == fmt.Sprint(o.Default) {
			return a, nil
		}
		return obscure.Obscure(a)
	}
	if a == "" {
		return "", nil
	}
	if err := o.Copy().Set(a); err != nil {
		return "", fmt.Errorf("%s: %w", o.Name, err)
	}
	return a, nil
}

// explain adjusts rclone's wording for fetchmount: sign-in on another
// machine goes through `fetchmount remote authorize`, and Google Drive's
// client ID is required, with a pointer to how to make one.
func explain(ri *fs.RegInfo, o *fs.Option) *fs.Option {
	o = o.Copy()
	if o.Default == nil {
		o.Default = ""
	}
	for _, r := range [][2]string{
		{"rclone authorize", "fetchmount remote authorize"},
		{"authenticate rclone", "authenticate fetchmount"},
		{"machine running rclone", "machine running fetchmount"},
		{"running rclone on", "running fetchmount on"},
		{"you will need rclone available", "you will need fetchmount available"},
		{"same rclone version", "same fetchmount version"},
		{"same rclone\nversion", "same fetchmount\nversion"},
	} {
		o.Help = strings.ReplaceAll(o.Help, r[0], r[1])
	}
	if ri.Name == "drive" && (o.Name == config.ConfigClientID || o.Name == config.ConfigClientSecret) {
		o.Required = true
		// Not rclone's advice to leave it blank for its shared one.
		var keep []string
		for _, l := range strings.Split(strings.TrimSpace(o.Help), "\n") {
			if !strings.Contains(l, "shared client_id") && !strings.Contains(l, "making-your-own-client-id") {
				keep = append(keep, l)
			}
		}
		o.Help = strings.TrimSpace(strings.Join(keep, "\n")) + "\n\n" + DriveClientIDHelp
	}
	return o
}

// DriveClientIDHelp is shown with the questions for Google Drive's client ID.
const DriveClientIDHelp = `Google Drive needs an OAuth client of your own (rclone's shared one is
being retired). Making one takes a few minutes in the Google Cloud console:
see docs/remotes.md#google-drive in fetchmount, or
https://rclone.org/drive/#making-your-own-client-id`
