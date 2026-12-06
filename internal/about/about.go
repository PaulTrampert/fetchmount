// Package about gathers what the About window and `fetchmount about` show:
// what fetchmount is, its installed components and their versions
// (package components), its license and the third-party licenses it
// carries, where to find the project, and this install's config and data
// directories and profiles. It is the text a user would paste into a bug
// report.
//
// `fetchmount about` prints it as text, and with --json as one object
// that the tray's About window reads. The JSON carries the text form too,
// so that the window's Copy button copies what the command prints.
package about

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/PaulTrampert/fetchmount"
	"github.com/PaulTrampert/fetchmount/internal/components"
	"github.com/PaulTrampert/fetchmount/internal/config"
)

//go:generate go run ./gennotices -o third_party.txt

// ThirdParty is the licenses of the Go modules linked into the binaries,
// written by gennotices.
//
//go:embed third_party.txt
var ThirdParty string

const (
	Name = "fetchmount"
	// Description is the README's opening.
	Description = "fetchmount makes a folder on a remote store look like a local folder on Linux. " +
		"Every file and folder shows up straight away, and a file's content is downloaded the first " +
		"time a program reads it."
	URL     = "https://github.com/PaulTrampert/fetchmount"
	BugsURL = URL + "/issues"
	License = "MIT"
)

// Profile is a profile in the config, or a daemon running for one that
// isn't (any more).
type Profile struct {
	Name       string `json:"name"`
	Configured bool   `json:"configured"`
	Running    bool   `json:"running"`
}

// Module is a third-party Go module linked into the binaries.
type Module struct {
	Path    string `json:"path"`
	Version string `json:"version"`
	License string `json:"license"`
}

// Info is what the About window shows.
type Info struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	URL         string `json:"url"`
	BugsURL     string `json:"bugs_url"`
	License     string `json:"license"`
	Copyright   string `json:"copyright"`
	// LicenseText is LICENSE in full.
	LicenseText string `json:"license_text"`
	// ThirdParty lists the linked Go modules; their texts are in
	// package variable ThirdParty (fetchmount about --licenses).
	ThirdParty []Module          `json:"third_party"`
	Components components.Report `json:"components"`

	ConfigFile  string `json:"config_file"`
	ConfigDir   string `json:"config_dir"`
	RemotesFile string `json:"remotes_file"`
	// DataDir holds each profile's state (its database).
	DataDir string `json:"data_dir"`
	// Profiles are the configured ones, then any running daemon whose
	// profile isn't configured, each sorted by name.
	Profiles []Profile `json:"profiles"`
	// ProfilesError says why the config couldn't be read.
	ProfilesError string `json:"profiles_error,omitempty"`
	// DaemonsUnknown is set when there was no session bus to ask which
	// daemons are running.
	DaemonsUnknown bool `json:"daemons_unknown,omitempty"`

	// Text is the plain text form (WriteText), for the window's Copy
	// button.
	Text string `json:"text"`
}

// Options is what Collect needs.
type Options struct {
	Components  components.Options
	ConfigFile  string
	RemotesFile string
	DataDir     string
}

// DataDir is where profiles keep their state: config.StateDir's parent.
func DataDir() (string, error) {
	d, err := config.StateDir("x")
	if err != nil {
		return "", err
	}
	return filepath.Dir(d), nil
}

// Collect gathers the information.
func Collect(ctx context.Context, o Options) Info {
	in := Info{
		Name: Name, Description: Description, URL: URL, BugsURL: BugsURL, License: License,
		Version: o.Components.Version, Commit: o.Components.Commit,
		Copyright:   copyright(fetchmount.License),
		LicenseText: fetchmount.License,
		ThirdParty:  Modules(ThirdParty),
		ConfigFile:  o.ConfigFile, ConfigDir: filepath.Dir(o.ConfigFile),
		RemotesFile: o.RemotesFile, DataDir: o.DataDir,
		Profiles: []Profile{},
	}
	in.Components = components.Collect(ctx, o.Components)
	in.DaemonsUnknown = o.Components.Bus == nil

	running := map[string]bool{}
	for _, d := range in.Components.Daemons {
		running[d.Profile] = true
	}
	cfg, err := config.Load(o.ConfigFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No profile added yet.
	case err != nil:
		in.ProfilesError = err.Error()
	default:
		for _, p := range cfg.Profiles {
			in.Profiles = append(in.Profiles, Profile{Name: p.Name, Configured: true, Running: running[p.Name]})
			delete(running, p.Name)
		}
	}
	sort.Slice(in.Profiles, func(i, j int) bool { return in.Profiles[i].Name < in.Profiles[j].Name })
	var rest []string
	for p := range running {
		rest = append(rest, p)
	}
	sort.Strings(rest)
	for _, p := range rest {
		in.Profiles = append(in.Profiles, Profile{Name: p, Running: true})
	}
	return in
}

// copyright is the license's copyright line.
func copyright(license string) string {
	for _, l := range strings.Split(license, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "Copyright") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

// Modules reads the module list at the top of third_party.txt: the lines
// after the MODULE header, up to the first blank line.
func Modules(notices string) []Module {
	var out []Module
	in := false
	for _, l := range strings.Split(notices, "\n") {
		if !in {
			in = strings.HasPrefix(l, "MODULE ")
			continue
		}
		if strings.TrimSpace(l) == "" {
			break
		}
		f := strings.Fields(l)
		if len(f) < 3 {
			continue
		}
		out = append(out, Module{Path: f[0], Version: f[1], License: strings.Join(f[2:], " ")})
	}
	return out
}

// WriteText writes the information as plain text, for people and bug
// reports.
func (in Info) WriteText(w io.Writer) error {
	or := func(s, def string) string {
		if s == "" {
			return def
		}
		return s
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", in.Name, or(in.Version, "(unknown version)"))
	if in.Commit != "" {
		fmt.Fprintf(&b, " (%s)", in.Commit)
	}
	fmt.Fprintf(&b, "\n%s\n\n", in.Description)
	fmt.Fprintf(&b, "Website:      %s\nReport bugs:  %s\n\n", in.URL, in.BugsURL)

	b.WriteString("Components:\n")
	var t strings.Builder
	if err := in.Components.WriteText(&t); err != nil {
		return err
	}
	for _, l := range strings.Split(strings.TrimRight(t.String(), "\n"), "\n") {
		fmt.Fprintf(&b, "  %s\n", l)
	}

	b.WriteString("\nThis computer:\n")
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintf(tw, "  Config\t%s\n", in.ConfigDir)
	fmt.Fprintf(tw, "  Remotes\t%s\n", in.RemotesFile)
	fmt.Fprintf(tw, "  Data\t%s\n", in.DataDir)
	tw.Flush()
	b.WriteString("\nProfiles:\n")
	switch {
	case in.ProfilesError != "":
		fmt.Fprintf(&b, "  can't read %s: %s\n", in.ConfigFile, in.ProfilesError)
	case len(in.Profiles) == 0:
		b.WriteString("  none\n")
	}
	tw = tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	for _, p := range in.Profiles {
		fmt.Fprintf(tw, "  %s\t%s\n", p.Name, in.profileState(p))
	}
	tw.Flush()

	fmt.Fprintf(&b, "\nLicense: %s. %s\n", in.License, in.Copyright)
	fmt.Fprintf(&b, "It includes %s, each under its own license: see 'fetchmount about --licenses'.\n",
		in.includes())
	_, err := io.WriteString(w, b.String())
	return err
}

// notable are the modules named when saying what fetchmount includes.
var notable = []struct{ path, name string }{
	{"github.com/rclone/rclone", "rclone"},
	{"github.com/hanwen/go-fuse/v2", "go-fuse"},
}

// includes says which third-party modules fetchmount includes, naming
// the ones it is built on.
func (in Info) includes() string {
	var names []string
	for _, n := range notable {
		for _, m := range in.ThirdParty {
			if m.Path == n.path {
				names = append(names, n.name)
				break
			}
		}
	}
	other := len(in.ThirdParty) - len(names)
	modules := func(n int) string {
		if n == 1 {
			return "1 other Go module"
		}
		return fmt.Sprintf("%d other Go modules", n)
	}
	switch {
	case len(names) == 0:
		return fmt.Sprintf("%d third-party Go modules", other)
	case other == 0:
		return strings.Join(names, " and ")
	}
	return strings.Join(names, ", ") + " and " + modules(other)
}

func (in Info) profileState(p Profile) string {
	switch {
	case !p.Configured:
		return "running, not in the config"
	case p.Running:
		return "running"
	case in.DaemonsUnknown:
		return "unknown (no session bus)"
	}
	return "not running"
}

// WriteJSON writes the information as one JSON object, with its text
// form in "text".
func (in Info) WriteJSON(w io.Writer) error {
	var t strings.Builder
	if err := in.WriteText(&t); err != nil {
		return err
	}
	in.Text = t.String()
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(in)
}

// WriteLicenses writes fetchmount's license, then the third-party ones.
func WriteLicenses(w io.Writer) error {
	_, err := fmt.Fprintf(w, "fetchmount\n==========\n\n%s\n\n%s", strings.TrimSpace(fetchmount.License), ThirdParty)
	return err
}
