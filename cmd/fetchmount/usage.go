package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/dbusapi"
)

// fetchmount usage (issue #130): what takes space on this device, per
// folder, from the daemon's GetUsage (one level per call).

func usageCmd(cfgPath *string) *cobra.Command {
	var profile string
	var depth int
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:   "usage [-d N] [--all] [--json] [path]",
		Short: "Show what takes space on this device, by folder",
		Long: "Show how much of path (default: the current directory if it is in a profile's folder, else\n" +
			"the profile's folder) is on this device, one row per file or folder in it, most first:\n" +
			"  LOCAL      downloaded content\n" +
			"  PINNED     the part of LOCAL that is pinned: kept on this device ('fetchmount pin')\n" +
			"  FREEABLE   the part of LOCAL that 'fetchmount free' releases without --unpin; the rest\n" +
			"             has changes not uploaded yet, is local-only, or is pinned\n" +
			"  FILES      downloaded files, of all its files\n" +
			"  LAST USED  the last time a downloaded file in it was used (-: not known)\n" +
			"The last row is path itself, followed by its full size in the cloud.\n\n" +
			"Rows with nothing on this device are left out unless --all is given. Sizes are in binary units\n" +
			"(K = KiB) and are file sizes, so du shows slightly more: it counts whole disk blocks.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if depth < 0 {
				return fmt.Errorf("-d must be 0 or more, not %d", depth)
			}
			c, p, err := daemonFor(cmd, *cfgPath, profile, first(args))
			if err != nil {
				return err
			}
			path, label, err := usagePath(p, first(args))
			if err != nil {
				return err
			}
			root, err := usageTree(cmd.Context(), c, path, depth, !all)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(root)
			}
			return printUsage(out, root, label, depth, all)
		},
	}
	cmd.Flags().IntVarP(&depth, "depth", "d", 1, "levels of folders to list (0: only the total)")
	cmd.Flags().BoolVar(&all, "all", false, "also list files and folders with nothing on this device")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the usage as JSON, a tree of the levels asked for")
	cmd.Flags().StringVar(&profile, "profile", "", "profile name (default: the one the path is in)")
	return cmd
}

// usagePath returns the absolute path to report on, and how to name it
// in the total row: the argument as given, "." for the current
// directory, or the profile's folder when the current directory isn't
// in it.
func usagePath(p *config.Profile, arg string) (path, label string, err error) {
	if arg != "" {
		path, err = filepath.Abs(arg)
		return path, arg, err
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	if rel, err := filepath.Rel(p.Local, wd); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
		return wd, ".", nil
	}
	return p.Local, p.Local, nil
}

// usageNode is one GetUsage entry, and, for a folder listed below the
// requested depth, its children. It is also the --json form.
type usageNode struct {
	Path          string `json:"path"`
	Dir           bool   `json:"dir"`
	Size          uint64 `json:"size"`
	Local         uint64 `json:"local"`
	Pinned        uint64 `json:"pinned"`
	Freeable      uint64 `json:"freeable"`
	PinnedMissing uint64 `json:"pinned_missing"`
	Files         uint32 `json:"files"`
	LocalFiles    uint32 `json:"local_files"`
	// LastAccess is Unix seconds, null when not known.
	LastAccess *int64 `json:"last_access"`
	// Children is set for the folders whose contents were asked for
	// (within -d), most local bytes first.
	Children []*usageNode `json:"children,omitempty"`
}

func newUsageNode(e dbusapi.UsageEntry) *usageNode {
	n := &usageNode{Path: e.Path, Dir: e.Dir, Size: e.Size, Local: e.Local, Pinned: e.Pinned, Freeable: e.Freeable,
		PinnedMissing: e.PinnedMissing, Files: e.Files, LocalFiles: e.LocalFiles}
	if e.LastAccess != 0 {
		t := e.LastAccess
		n.LastAccess = &t
	}
	return n
}

// usageTree asks the daemon about path, then descends into its folders
// depth levels deep, one GetUsage call per folder. Children with nothing
// local are left out if localOnly; nothing is asked about them either.
func usageTree(ctx context.Context, c *dbusapi.Client, path string, depth int, localOnly bool) (*usageNode, error) {
	cctx, cancel := context.WithTimeout(ctx, dbusapi.DefaultTimeout)
	self, kids, err := c.Usage(cctx, path, localOnly)
	cancel()
	if err != nil {
		return nil, err
	}
	n := newUsageNode(self)
	if depth == 0 || !self.Dir {
		return n, nil
	}
	n.Children = []*usageNode{}
	for _, k := range kids {
		if k.Dir && depth > 1 {
			sub, err := usageTree(ctx, c, k.Path, depth-1, localOnly)
			if err != nil {
				return nil, err
			}
			n.Children = append(n.Children, sub)
			continue
		}
		n.Children = append(n.Children, newUsageNode(k))
	}
	return n, nil
}

// printUsage writes the table: the children depth-first, each folder's
// contents indented below it, then the total row for root.
func printUsage(out io.Writer, root *usageNode, label string, depth int, all bool) error {
	rows := [][]string{{"LOCAL", "PINNED", "FREEABLE", "FILES", "LAST USED", "NAME"}}
	var walk func(n *usageNode, indent string)
	walk = func(n *usageNode, indent string) {
		for _, k := range n.Children {
			name := filepath.Base(k.Path)
			if k.Dir {
				name += "/"
			}
			rows = append(rows, usageRow(k, indent+name))
			walk(k, indent+"  ")
		}
	}
	walk(root, "")
	rows = append(rows, usageRow(root, label))
	writeColumns(out, rows)

	notes := []string{"In the cloud: " + sizeCell(root.Size) + "."}
	if root.PinnedMissing > 0 {
		notes = append(notes, "Pinned, not downloaded yet: "+sizeCell(root.PinnedMissing)+".")
	}
	if hidden := unlisted(root); !all && hidden > 0 {
		notes = append(notes, fmt.Sprintf("Not listed: %s cloud-only %s (--all lists them).",
			thousands(uint64(hidden)), plural(int(hidden), "file", "files")))
	}
	_, err := fmt.Fprintln(out, strings.Join(notes, " "))
	return err
}

// unlisted counts the files in the rows left out below n, at every level
// listed. Only children with nothing local are left out, so in each
// folder listed they hold the files its listed children don't account for.
func unlisted(n *usageNode) uint64 {
	if n.Children == nil {
		return 0
	}
	var listed, hidden uint64
	for _, k := range n.Children {
		listed += uint64(k.Files)
		hidden += unlisted(k)
	}
	return hidden + uint64(n.Files) - listed
}

func usageRow(n *usageNode, name string) []string {
	last := "-"
	if n.LastAccess != nil {
		last = time.Unix(*n.LastAccess, 0).Format("2006-01-02 15:04")
	}
	return []string{sizeCell(n.Local), sizeCell(n.Pinned), sizeCell(n.Freeable),
		thousands(uint64(n.LocalFiles)) + "/" + thousands(uint64(n.Files)), last, name}
}

// sizeCell formats a size as the config writes one ("1.5G"), and zero
// as "0".
func sizeCell(b uint64) string {
	if b == 0 {
		return "0"
	}
	return config.Size(b).String()
}

// thousands formats n with commas between groups of three digits.
func thousands(n uint64) string {
	s := strconv.FormatUint(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// writeColumns writes rows as columns two spaces apart: the sizes and
// file counts right-aligned, as du and ls -l do, the last used time
// left-aligned, and the name last, as it is (it carries the indent).
func writeColumns(out io.Writer, rows [][]string) {
	width := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			width[i] = max(width[i], len(c))
		}
	}
	last := len(width) - 1
	for _, r := range rows {
		var b strings.Builder
		for i, c := range r {
			switch {
			case i == last:
				b.WriteString(c)
			case i == last-1:
				b.WriteString(c + strings.Repeat(" ", width[i]-len(c)) + "  ")
			default:
				b.WriteString(strings.Repeat(" ", width[i]-len(c)) + c + "  ")
			}
		}
		fmt.Fprintln(out, b.String())
	}
}
