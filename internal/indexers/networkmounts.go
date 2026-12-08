package indexers

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// KIO's file worker works out a file's MIME type when it answers a stat.
// On a local filesystem it reads the content when the name doesn't settle
// the type (no extension, or one with no rule), which downloads a
// cloud-only file in full. It goes by the name alone on a path that
// KNetworkMounts (KCoreAddons) lists as slow, and before KIO 6.32 a FUSE
// mount counts as local otherwise (issue #127). KNetworkMounts reads its
// list from network_mounts in the user's config directory, a QSettings INI
// file, whatever its EnableOptimizations switch says.
const (
	networkMountsFile = "network_mounts"
	// nfsPaths is the list KIO's "slow path" test reads, with the paths of
	// the other kinds (SMB, symlinks to them); NFS is the plain one.
	nfsPaths = "NfsPaths"
)

// ConfigHome returns $XDG_CONFIG_HOME, or ~/.config (a variable for tests).
var ConfigHome = func() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config")
}

// lockWait bounds the wait for another writer's lock on network_mounts;
// lockStale is when QSettings itself takes a lock over (QLockFile's
// default stale time).
var (
	lockWait  = 10 * time.Second
	lockStale = 30 * time.Second
)

// markSlow lists dir in KNetworkMounts' NfsPaths, so KIO matches the MIME
// types of its files by name. It reports whether it added the entry. The
// file's other keys and entries are kept as they are. Programs that are
// already running read the file only when they start.
func markSlow(dir string) (bool, error) {
	if !filepath.IsAbs(dir) {
		return false, fmt.Errorf("not an absolute path: %q", dir)
	}
	// KNetworkMounts matches by prefix, on paths with a trailing slash.
	entry := strings.TrimSuffix(filepath.Clean(dir), "/") + "/"
	value, err := iniEscape(entry)
	if err != nil {
		return false, err
	}
	file := filepath.Join(ConfigHome(), networkMountsFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return false, err
	}
	unlock, err := lockQSettings(file)
	if err != nil {
		return false, err
	}
	defer unlock()

	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	updated, err := addToList(old, nfsPaths, entry, value)
	if err != nil || updated == nil {
		return false, err
	}
	return true, writeReplacing(file, updated)
}

// addToList returns the INI file content with entry added to the [General]
// list key, or nil if it is already there. value is entry, escaped. Only
// that key's line changes (or is added).
func addToList(content []byte, key, entry, value string) ([]byte, error) {
	lines := strings.SplitAfter(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	general := true // keys before any section belong to [General]
	header, found := -1, -1
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if i == 0 {
			t = strings.TrimPrefix(t, "\ufeff")
		}
		switch {
		case strings.HasPrefix(t, "["):
			general = t == "[General]"
			if general && header < 0 {
				header = i
			}
		case !general, t == "", t[0] == ';', t[0] == '#':
		default:
			if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == key {
				found = i // QSettings keeps the last one
			}
		}
	}
	line := key + "=" + value
	if found < 0 {
		if header < 0 {
			// QSettings writes [General] first.
			pre := "[General]\n" + line + "\n"
			if len(lines) > 0 {
				pre += "\n"
			}
			return []byte(pre + strings.Join(lines, "")), nil
		}
		lines = append(lines[:header+1], append([]string{line + "\n"}, lines[header+1:]...)...)
		return []byte(strings.Join(lines, "")), nil
	}

	l := lines[found]
	body := strings.TrimRight(l, "\r\n")
	eol := l[len(body):]
	eq := strings.Index(body, "=") + 1
	prefix := body[:eq] + body[eq:][:len(body[eq:])-len(strings.TrimLeft(body[eq:], " \t"))]
	raw := strings.TrimSpace(body[eq:])
	if strings.HasSuffix(raw, `\`) {
		// A continued line: never written by QSettings.
		return nil, fmt.Errorf("%s continues on the next line; not changing it", key)
	}
	var list []string
	switch {
	case raw == "" || raw == "@Invalid()":
		raw = ""
	case strings.HasPrefix(raw, "@") && !strings.HasPrefix(raw, "@@"):
		return nil, fmt.Errorf("%s is not a list of paths: %q", key, raw)
	default:
		list = iniUnescapeList(raw)
	}
	for _, e := range list {
		if e == entry {
			return nil, nil
		}
	}
	if raw != "" {
		raw += ", "
	}
	if eol == "" {
		eol = "\n"
	}
	lines[found] = prefix + raw + value + eol
	return []byte(strings.Join(lines, "")), nil
}

// iniEscape writes s as QSettings writes a string value in an INI file
// (QSettingsPrivate::iniEscapedString), for an absolute path (a leading
// @ would need doubling). Control characters, which no mount path has a
// reason to contain, are refused rather than escaped.
func iniEscape(s string) (string, error) {
	var b strings.Builder
	quote := strings.HasPrefix(s, " ") || strings.HasSuffix(s, " ")
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			return "", fmt.Errorf("control character in %q", s)
		case r == ';' || r == ',' || r == '=':
			quote = true
		case r == '"' || r == '\\':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	if quote {
		return `"` + b.String() + `"`, nil
	}
	return b.String(), nil
}

// iniUnescapeList reads a value as QSettings reads a string list in an INI
// file (QSettingsPrivate::iniUnescapedStringList): comma-separated,
// surrounding spaces dropped unless quoted, backslash escapes. A value
// with no comma is a list of one.
func iniUnescapeList(raw string) []string {
	var (
		list   []string
		cur    []byte
		inQ    bool
		quoted bool // the current element had quotes: keep its spaces
		keep   int  // trailing spaces before this are kept (escaped)
	)
	chop := func() {
		if !quoted {
			for len(cur) > keep && cur[len(cur)-1] == ' ' {
				cur = cur[:len(cur)-1]
			}
		}
	}
	skipSpaces := func(i int) int {
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		return i
	}
	i := skipSpaces(0)
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == '\\':
			i++
			if i >= len(raw) {
				break
			}
			e := raw[i]
			i++
			switch e {
			case 'a':
				cur = append(cur, '\a')
			case 'b':
				cur = append(cur, '\b')
			case 'f':
				cur = append(cur, '\f')
			case 'n':
				cur = append(cur, '\n')
			case 'r':
				cur = append(cur, '\r')
			case 't':
				cur = append(cur, '\t')
			case 'v':
				cur = append(cur, '\v')
			case '"', '?', '\'', '\\':
				cur = append(cur, e)
			case 'x':
				j := i
				for j < len(raw) && strings.IndexByte("0123456789abcdefABCDEF", raw[j]) >= 0 {
					j++
				}
				if v, err := strconv.ParseUint(raw[i:j], 16, 32); err == nil {
					cur = append(cur, string(escapedRune(v))...)
				}
				i = j
			case '0', '1', '2', '3', '4', '5', '6', '7':
				j := i
				for j < len(raw) && raw[j] >= '0' && raw[j] <= '7' {
					j++
				}
				v, _ := strconv.ParseUint(raw[i-1:j], 8, 32)
				cur = append(cur, string(escapedRune(v))...)
				i = j
			}
			keep = len(cur)
		case c == '"':
			i++
			quoted = true
			inQ = !inQ
			if !inQ {
				i = skipSpaces(i)
			}
		case c == ',' && !inQ:
			chop()
			list = append(list, string(cur))
			cur, quoted, keep = nil, false, 0
			i = skipSpaces(i + 1)
		default:
			cur = append(cur, c)
			i++
		}
	}
	chop()
	list = append(list, string(cur))
	for k, e := range list {
		// QSettings doubles a leading @ in a plain string.
		if strings.HasPrefix(e, "@@") {
			list[k] = e[1:]
		}
	}
	return list
}

// lockQSettings takes the lock QSettings takes before it writes file
// (QLockFile on file.lock), so that neither another daemon nor a KDE
// program writing the file at the same time loses our change, or we
// theirs. It waits up to lockWait, and takes over a lock whose owner is
// gone or that is older than lockStale, as QLockFile does.
func lockQSettings(file string) (func(), error) {
	lock := file + ".lock"
	host, _ := os.Hostname()
	content := fmt.Sprintf("%d\nfetchmountd\n%s\n", os.Getpid(), host)
	deadline := time.Now().Add(lockWait)
	for {
		f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			_, err = f.WriteString(content)
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				os.Remove(lock)
				return nil, err
			}
			return func() { os.Remove(lock) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if lockIsStale(lock, host) {
			os.Remove(lock)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s is held by another program", lock)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockIsStale reports whether the QLockFile at lock belongs to a process
// on this host that has exited, or is older than lockStale.
func lockIsStale(lock, host string) bool {
	st, err := os.Stat(lock)
	if err != nil {
		return false // gone: the next try creates it
	}
	if time.Since(st.ModTime()) > lockStale {
		return true
	}
	data, err := os.ReadFile(lock)
	if err != nil {
		return false
	}
	f := strings.Split(string(data), "\n")
	if len(f) < 3 || f[2] != host {
		return false
	}
	pid, err := strconv.Atoi(f[0])
	if err != nil || pid <= 0 {
		return false
	}
	_, err = os.Stat(fmt.Sprintf("/proc/%d", pid))
	return errors.Is(err, os.ErrNotExist)
}

// writeReplacing writes data to file through a temporary file and a
// rename, as QSettings does, so a reader never sees half a file. An
// existing file keeps its permissions.
func writeReplacing(file string, data []byte) error {
	mode := os.FileMode(0o644)
	if st, err := os.Stat(file); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "."+filepath.Base(file)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// escapedRune is the character a \x or octal escape stands for. A value
// past Unicode's range (only a malformed file has one) becomes U+FFFD
// rather than wrapping around when converted to a rune.
func escapedRune(v uint64) rune {
	if v > unicode.MaxRune {
		return unicode.ReplacementChar
	}
	return rune(v)
}
