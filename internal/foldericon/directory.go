package foldericon

import (
	"bytes"
	"strings"
)

// The root's .directory (issue #64) is how KDE gives a folder its own
// icon: Icon= in its [Desktop Entry] group. fetchmount writes it, and a
// comment line records the name it set, so that an icon the user chose
// instead is never replaced. (KConfig drops comments when it saves the
// file, and a user's icon then has no marker: still not ours.)
const (
	group  = "[Desktop Entry]"
	marker = "# fetchmount-icon="
	note   = "# The folder icon set by fetchmount for its remote. Set your own and it is kept."
)

// Directory returns the content of a .directory whose current content is
// old (nil if there is none) with its icon set to name: changed only if
// the icon is unset or still the one fetchmount set, unless force. An
// empty name takes fetchmount's icon away. It reports whether the file
// needs writing; a nil result with true means removing it, since nothing
// else is left in it. The rest of the file is kept as it is.
func Directory(old []byte, name string, force bool) ([]byte, bool) {
	lines := strings.Split(string(old), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	icon, ours, hasIcon := "", "", false
	in := false
	for _, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(t, marker):
			ours = strings.TrimSpace(strings.TrimPrefix(t, marker))
		case strings.HasPrefix(t, "["):
			in = t == group
		case in:
			if k, v, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "Icon" {
				icon, hasIcon = strings.TrimSpace(v), true
			}
		}
	}
	if icon != "" && icon != ours && !force {
		return old, false
	}

	// Drop the marker, the note and Icon; put ours back at the top of the
	// group (made if there is none).
	var out []string
	in = false
	placed := false
	add := func() {
		if name != "" {
			out = append(out, withIcon(name)...)
		}
		placed = true
	}
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, marker) || t == note {
			continue
		}
		if strings.HasPrefix(t, "[") {
			in = t == group
			out = append(out, l)
			if in && !placed {
				add()
			}
			continue
		}
		if in && hasIcon {
			if k, _, ok := strings.Cut(t, "="); ok && strings.TrimSpace(k) == "Icon" {
				continue
			}
		}
		out = append(out, l)
	}
	if !placed && name != "" {
		out = append([]string{group}, append(withIcon(name), out...)...)
		if len(out) > 4 {
			// Keep the other groups apart from ours.
			out = append(out[:4], append([]string{""}, out[4:]...)...)
		}
	}
	if empty(out) {
		if old == nil {
			return nil, false
		}
		return nil, true
	}
	data := []byte(strings.Join(out, "\n") + "\n")
	return data, !bytes.Equal(data, old)
}

func withIcon(name string) []string { return []string{note, marker + name, "Icon=" + name} }

// empty reports whether lines hold nothing but blank lines, comments and
// empty groups.
func empty(lines []string) bool {
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t != "" && !strings.HasPrefix(t, "#") && !strings.HasPrefix(t, "[") {
			return false
		}
	}
	return true
}
