// Package config loads and validates fetchmount profile configuration
// (~/.config/fetchmount/config.toml, PLAN.md §6).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/PaulTrampert/fetchmount/internal/nohydrate"
	"github.com/PaulTrampert/fetchmount/internal/service"
)

// Defaults for optional profile settings.
const (
	DefaultPollInterval   = 5 * time.Minute
	DefaultFullReconcile  = 24 * time.Hour
	DefaultHydrateTimeout = 30 * time.Second
	DefaultProbeTimeout   = 10 * time.Second
	DefaultUploadDelay    = 3 * time.Second
	DefaultWalkWorkers    = 8
	// DefaultRemoteOpsLimited is how many operations may run at once on
	// an SFTP or FTP remote unless the profile says otherwise (issue #109).
	// Both open a connection per operation in flight, and their servers
	// cap connections: sshd's default MaxStartups starts dropping
	// unauthenticated ones at 10. 6 leaves room for the connections rclone
	// opens inside one operation, and for the connectivity probe, which
	// isn't limited. Other backends aren't limited by default.
	DefaultRemoteOpsLimited = 6
	// DefaultKeepRecent: files opened more recently are never freed to
	// make room (PLAN.md §8.8).
	DefaultKeepRecent = 10 * time.Minute
)

// Duration is a time.Duration that decodes from TOML strings such as "5m".
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("negative duration %q", b)
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Size is a number of bytes that decodes from TOML strings such as
// "10G" or "500 MiB", or from a plain integer. Units are binary (K = KiB
// = 1024 bytes), with or without "iB" or "B", as du and rclone use them.
type Size int64

var sizeRE = regexp.MustCompile(`^\s*([0-9]+(?:\.[0-9]+)?)\s*([kKmMgGtT]?)(?:i?[bB])?\s*$`)

// ParseSize parses a size such as "10G", "1.5 GiB" or "4096".
func ParseSize(s string) (Size, error) {
	m := sizeRE.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid size %q (use e.g. \"500M\" or \"10G\")", s)
	}
	var v float64
	fmt.Sscan(m[1], &v)
	shift := strings.Index("KMGT", strings.ToUpper(m[2])) + 1
	if m[2] == "" {
		shift = 0
	}
	return Size(v * float64(int64(1)<<(10*shift))), nil
}

// UnmarshalText implements encoding.TextUnmarshaler.
func (z *Size) UnmarshalText(b []byte) error {
	v, err := ParseSize(string(b))
	if err == nil {
		*z = v
	}
	return err
}

// UnmarshalTOML accepts a plain integer as well as a string.
func (z *Size) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case int64:
		if x < 0 {
			return fmt.Errorf("negative size %d", x)
		}
		*z = Size(x)
		return nil
	case string:
		return z.UnmarshalText([]byte(x))
	}
	return fmt.Errorf("invalid size %v", v)
}

// String formats z briefly in binary units ("1.5G").
func (z Size) String() string {
	v, units := float64(z), "BKMGT"
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%dB", int64(z))
	}
	return strings.TrimSuffix(strings.TrimSuffix(fmt.Sprintf("%.1f", v), "0"), ".") + units[i:i+1]
}

// Cache limits how much downloaded content a profile keeps (PLAN.md
// §8.8). Zero values mean no limit.
type Cache struct {
	// MaxSize is the most downloaded content to keep.
	MaxSize Size `toml:"max_size"`
	// MinFree is the free space to keep on the local disk.
	MinFree Size `toml:"min_free"`
	// KeepRecent: files opened more recently than this are never freed
	// to make room.
	KeepRecent Duration `toml:"keep_recent"`
}

// Profile is one local↔remote pair.
type Profile struct {
	// Name is the profile's key in the [profiles] table (not in the file).
	Name string `toml:"-"`
	// Local is the absolute path of the local target directory.
	Local string `toml:"local"`
	// Remote is an rclone remote spec, e.g. "onedrive:Documents".
	Remote string `toml:"remote"`
	// PollInterval is how often remotes without change notifications are polled.
	PollInterval Duration `toml:"poll_interval"`
	// FullReconcileInterval is how often remotes with change notifications,
	// or polled by folder ETag (Nextcloud, ownCloud), are listed in full
	// anyway, to catch missed changes ("0": never).
	FullReconcileInterval Duration `toml:"full_reconcile_interval"`
	// HydrateTimeout aborts a download that makes no progress for this long.
	HydrateTimeout Duration `toml:"hydrate_timeout"`
	// ProbeTimeout is how long the connectivity monitor waits for the remote
	// to answer a probe before declaring it offline.
	ProbeTimeout Duration `toml:"probe_timeout"`
	// UploadDelay is the debounce: how long after the last change to a file
	// its upload (or a delete) waits.
	UploadDelay Duration `toml:"upload_delay"`
	// Ignore lists extra glob patterns (matched against file names) for
	// local-only files, on top of the built-in editor temporaries.
	Ignore []string `toml:"ignore"`
	// WalkWorkers is the number of concurrent directory listings in the first walk.
	WalkWorkers int `toml:"walk_workers"`
	// MaxRemoteOps is how many operations (listings, downloads, uploads,
	// …) may run on the remote at once; the walk's workers count against
	// it. 0 means no limit, and unset (nil) the backend's default
	// (RemoteOps).
	MaxRemoteOps *int `toml:"max_remote_ops"`
	// NoHydrate lists extra patterns for programs that may not download
	// cloud-only files, on top of the built-in indexers and thumbnailers
	// (package nohydrate describes the syntax).
	NoHydrate []string `toml:"no_hydrate"`
	// Cache limits the space downloaded files take (cache.max_size,
	// cache.min_free).
	Cache Cache `toml:"cache"`
	// Services holds the settings that service extensions read
	// (service.Keys, e.g. gdocs_mode), as text.
	Services map[string]string `toml:"-"`
}

// RemoteOps is how many operations may run on the remote at once, 0 for
// no limit: the profile's max_remote_ops, or the default for backend (an
// rclone backend type, such as "sftp"), which config can't look up itself.
func (p *Profile) RemoteOps(backend string) int {
	if p.MaxRemoteOps != nil {
		return *p.MaxRemoteOps
	}
	switch backend {
	case "sftp", "ftp":
		return DefaultRemoteOpsLimited
	}
	return 0
}

// Setting returns the service setting key (see Services).
func (p *Profile) Setting(key string) (string, bool) {
	v, ok := p.Services[key]
	return v, ok
}

// Config is the whole config file.
type Config struct {
	Profiles map[string]*Profile `toml:"profiles"`
	// Unknown lists keys present in the file that this version doesn't use.
	Unknown []string `toml:"-"`
}

var profileNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// DefaultPath returns $XDG_CONFIG_HOME/fetchmount/config.toml.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "fetchmount", "config.toml"), nil
}

// StateDir returns $XDG_STATE_HOME/fetchmount/<profile> (default ~/.local/state).
func StateDir(profile string) (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "fetchmount", profile), nil
}

// Load reads and validates the config file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

// Parse decodes and validates config file contents.
func Parse(data []byte) (*Config, error) {
	var c Config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.Profiles == nil {
		c.Profiles = map[string]*Profile{}
	}
	serviceKeys := service.Keys()
	var raw map[string]any
	for _, k := range md.Undecoded() {
		if len(k) == 3 && k[0] == "profiles" && slices.Contains(serviceKeys, k[2]) && c.Profiles[k[1]] != nil {
			if raw == nil {
				if _, err := toml.Decode(string(data), &raw); err != nil {
					return nil, fmt.Errorf("config: %w", err)
				}
			}
			v, ok := raw["profiles"].(map[string]any)[k[1]].(map[string]any)[k[2]].(string)
			if !ok {
				return nil, fmt.Errorf("config: profile %q: %s must be a string", k[1], k[2])
			}
			p := c.Profiles[k[1]]
			if p.Services == nil {
				p.Services = map[string]string{}
			}
			p.Services[k[2]] = v
			continue
		}
		c.Unknown = append(c.Unknown, k.String())
	}
	for name, p := range c.Profiles {
		if p == nil {
			return nil, fmt.Errorf("config: profile %q is empty", name)
		}
		p.Name = name
		if !md.IsDefined("profiles", name, "full_reconcile_interval") {
			p.FullReconcileInterval.Duration = DefaultFullReconcile
		}
		if err := p.normalize(); err != nil {
			return nil, err
		}
	}
	if err := c.checkOverlaps(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Profile returns the named profile.
func (c *Config) Profile(name string) (*Profile, error) {
	p, ok := c.Profiles[name]
	if !ok {
		return nil, fmt.Errorf("config: no profile %q", name)
	}
	return p, nil
}

// normalize fills defaults and validates one profile.
func (p *Profile) normalize() error {
	if !profileNameRE.MatchString(p.Name) {
		return fmt.Errorf("config: invalid profile name %q", p.Name)
	}
	if p.Local == "" {
		return fmt.Errorf("config: profile %q: local is required", p.Name)
	}
	local, err := ExpandPath(p.Local)
	if err != nil {
		return fmt.Errorf("config: profile %q: %w", p.Name, err)
	}
	p.Local = local
	if err := service.Check(p.Setting); err != nil {
		return fmt.Errorf("config: profile %q: %w", p.Name, err)
	}
	if !strings.Contains(p.Remote, ":") {
		return fmt.Errorf("config: profile %q: remote %q must be an rclone remote such as \"name:path\"", p.Name, p.Remote)
	}
	if p.PollInterval.Duration == 0 {
		p.PollInterval.Duration = DefaultPollInterval
	}
	if p.HydrateTimeout.Duration == 0 {
		p.HydrateTimeout.Duration = DefaultHydrateTimeout
	}
	if p.ProbeTimeout.Duration == 0 {
		p.ProbeTimeout.Duration = DefaultProbeTimeout
	}
	if p.UploadDelay.Duration == 0 {
		p.UploadDelay.Duration = DefaultUploadDelay
	}
	for _, g := range p.Ignore {
		if _, err := path.Match(g, ""); err != nil {
			return fmt.Errorf("config: profile %q: ignore pattern %q: %w", p.Name, g, err)
		}
	}
	if _, err := nohydrate.New(p.NoHydrate); err != nil {
		return fmt.Errorf("config: profile %q: no_hydrate: %w", p.Name, err)
	}
	if p.WalkWorkers <= 0 {
		p.WalkWorkers = DefaultWalkWorkers
	}
	if p.MaxRemoteOps != nil && *p.MaxRemoteOps < 0 {
		return fmt.Errorf("config: profile %q: max_remote_ops can't be negative (0: no limit)", p.Name)
	}
	if p.Cache.KeepRecent.Duration == 0 {
		p.Cache.KeepRecent.Duration = DefaultKeepRecent
	}
	return nil
}

// checkOverlaps refuses nested or identical local targets (PLAN.md §15.7).
func (c *Config) checkOverlaps() error {
	names := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, a := range names {
		for _, b := range names[i+1:] {
			pa, pb := c.Profiles[a].Local, c.Profiles[b].Local
			if within(pa, pb) || within(pb, pa) {
				return fmt.Errorf("config: profiles %q and %q have overlapping local targets (%s, %s)", a, b, pa, pb)
			}
		}
	}
	return nil
}

// within reports whether path is dir or inside dir.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// ExpandPath expands a leading ~ and makes the path absolute and clean.
func ExpandPath(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be absolute or start with ~/", p)
	}
	return filepath.Clean(p), nil
}

// AddProfile appends a new profile to the config file at path, creating the
// file if needed. Existing content (including comments) is left untouched.
// The resulting file is validated before it is written.
func AddProfile(path string, p Profile) error {
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var block bytes.Buffer
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		block.WriteByte('\n')
	}
	if len(old) > 0 {
		block.WriteByte('\n')
	}
	fmt.Fprintf(&block, "[profiles.%s]\n", p.Name)
	fmt.Fprintf(&block, "local  = %s\n", quote(p.Local))
	fmt.Fprintf(&block, "remote = %s\n", quote(p.Remote))
	data := append(append([]byte{}, old...), block.Bytes()...)

	c, err := Parse(data)
	if err != nil {
		return err
	}
	// Parse merges duplicate tables into an error, but double-check.
	if _, ok := c.Profiles[p.Name]; !ok {
		return fmt.Errorf("config: profile %q was not added", p.Name)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func quote(s string) string {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(map[string]string{"v": s}); err != nil {
		panic(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(b.String(), "v = "))
}

// ProfileFor returns the profile whose local directory contains the
// absolute path p.
func (c *Config) ProfileFor(p string) (*Profile, error) {
	p = filepath.Clean(p)
	for _, prof := range c.Profiles {
		if within(p, prof.Local) {
			return prof, nil
		}
	}
	return nil, fmt.Errorf("%s is not in any fetchmount profile's directory", p)
}

// RemoveProfile removes a profile's table from the config file at path.
// Everything else (other profiles, comments) is left as it is. A profile
// written in some other form than its own [profiles.NAME] table (as
// AddProfile writes it) is refused: the file has to be edited by hand.
func RemoveProfile(path, name string) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	before, err := Parse(old)
	if err != nil {
		return err
	}
	if _, err := before.Profile(name); err != nil {
		return err
	}
	var out []string
	in := false
	for _, line := range strings.SplitAfter(string(old), "\n") {
		if key, ok := tableKey(line); ok {
			was := in
			in = key == "profiles."+name || strings.HasPrefix(key, "profiles."+name+".")
			// Comments right above the table are about it.
			for in && !was && len(out) > 0 && strings.HasPrefix(strings.TrimSpace(out[len(out)-1]), "#") {
				out = out[:len(out)-1]
			}
		}
		if !in {
			out = append(out, line)
		}
	}
	data := []byte(strings.Join(out, ""))
	after, err := Parse(data)
	if err != nil {
		return fmt.Errorf("config: removing profile %q would break %s (%v): edit it by hand", name, path, err)
	}
	if _, ok := after.Profiles[name]; ok || len(after.Profiles) != len(before.Profiles)-1 {
		return fmt.Errorf("config: profile %q isn't a [profiles.%s] table of its own in %s: edit it by hand", name, name, path)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// tableKey returns the key of a [table] header line, without spaces or
// quotes ([ profiles."a" ] gives profiles.a).
func tableKey(line string) (string, bool) {
	l := strings.TrimSpace(line)
	if !strings.HasPrefix(l, "[") || strings.HasPrefix(l, "[[") {
		return "", false
	}
	end := strings.Index(l, "]")
	if end < 0 {
		return "", false
	}
	k := strings.NewReplacer(" ", "", "\t", "", `"`, "", "'", "").Replace(l[1:end])
	return k, true
}
