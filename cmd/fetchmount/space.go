package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/node"
)

// Space management (PLAN.md §8.8): pin, unpin, free.

func pinCmd(cfgPath *string, pinned bool) *cobra.Command {
	use, short, long := "pin <path>...", "Pin files: download them and keep them on this device",
		"Pin files (folders: everything in them), to keep them on this device. Cloud-only files are\n"+
			"downloaded in the background, and files added on the remote later as they arrive.\n"+
			"Pinned files are never freed to make room (cache.max_size). Undo with 'fetchmount unpin'."
	if !pinned {
		use, short, long = "unpin <path>...", "Unpin files, so they can be freed to make room",
			"Unpin files (folders: everything in them), so they can be freed to make room. Downloaded\n"+
				"files stay downloaded until freed ('fetchmount free') or the size limit makes room."
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, "", args[0])
			if err != nil {
				return err
			}
			paths, err := absPaths(args)
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			if err := c.Pin(ctx, paths, pinned); err != nil {
				return err
			}
			if pinned {
				fmt.Fprintln(cmd.OutOrStdout(), "Pinned. Cloud-only files are downloading in the background ('fetchmount status' shows them).")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Unpinned.")
			}
			return nil
		},
	}
}

// keptReasons explains each node.Kept* reason.
var keptReasons = map[string]string{
	node.KeptChanged:   "has changes not uploaded yet",
	node.KeptOpen:      "is open in a program",
	node.KeptPinned:    "is pinned (free it with --unpin)",
	node.KeptLocalOnly: "is local-only (never synced, so this is its only copy)",
}

func freeCmd(cfgPath *string) *cobra.Command {
	var unpin bool
	cmd := &cobra.Command{
		Use:   "free [--unpin] <path>...",
		Short: "Free up space: make downloaded files cloud-only",
		Long: "Make downloaded files (folders: everything in them) cloud-only again. The remote is not\n" +
			"touched: each file downloads again when it is next opened. Files with changes not uploaded\n" +
			"yet and open files are kept, and so are pinned ones unless --unpin is given.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, _, err := daemonFor(cmd, *cfgPath, "", args[0])
			if err != nil {
				return err
			}
			paths, err := absPaths(args)
			if err != nil {
				return err
			}
			ctx, cancel := ctxFor(cmd)
			defer cancel()
			bytes, kept, err := c.Free(ctx, paths, unpin)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Freed %s.\n", humanBytes(int64(bytes)))
			if len(kept) == 0 {
				return nil
			}
			for _, k := range kept {
				why := keptReasons[k.Reason]
				if why == "" {
					why = k.Reason
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "Kept %s: it %s.\n", k.Path, why)
			}
			return fmt.Errorf("%d %s kept on this device", len(kept), plural(len(kept), "file was", "files were"))
		},
	}
	cmd.Flags().BoolVar(&unpin, "unpin", false, "also free pinned files (they are unpinned)")
	return cmd
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// humanBytes formats a byte count briefly ("1.5 GiB").
func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d %s", b, plural(int(b), "byte", "bytes"))
	}
	v, i := float64(b), -1
	for v >= unit && i < 4 {
		v /= unit
		i++
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0") + " " + string("KMGTP"[i]) + "iB"
}
