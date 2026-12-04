package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/spf13/cobra"

	"github.com/PaulTrampert/fetchmount/internal/config"
	"github.com/PaulTrampert/fetchmount/internal/remote"
	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
	"github.com/PaulTrampert/fetchmount/internal/store"
)

// remoteFlags are the paths every remote command needs: the profiles
// (to see which remotes are in use) and the remotes file.
type remoteFlags struct {
	cfgPath, rcloneCfg *string
}

// use opens the remotes file. Commands that change it create it first.
func (f remoteFlags) use(create bool) (string, error) {
	p, err := remotecfg.DefaultPath(*f.rcloneCfg)
	if err != nil {
		return "", err
	}
	return p, remotecfg.Use(p, create)
}

// usedBy returns the profiles whose remote is name.
func (f remoteFlags) usedBy(name string) []string {
	cfg, err := config.Load(*f.cfgPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range cfg.Profiles {
		if remotecfg.NameOf(p.Remote) == name {
			out = append(out, p.Name)
		}
	}
	sort.Strings(out)
	return out
}

func remoteCmd(f remoteFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "remote",
		Short: "Set up the remotes that profiles sync with",
		Long: "Set up rclone remotes, with rclone's own set-up questions (no rclone program needed).\n\n" +
			"fetchmount keeps its remotes in its own file, in rclone's format: $" + remotecfg.EnvPath +
			", or\n~/.config/fetchmount/remotes.conf (--rclone-config overrides both). Remotes set up\n" +
			"with rclone can be copied over with 'fetchmount remote import'.",
	}
	cmd.AddCommand(remoteListCmd(f), remoteShowCmd(f), remoteAddCmd(f), remoteEditCmd(f), remoteReconnectCmd(f),
		remoteRenameCmd(f), remoteDeleteCmd(f), remoteImportCmd(f), remoteAuthorizeCmd(), remoteTypesCmd(), remoteLsCmd(f))
	return cmd
}

func remoteListCmd(f remoteFlags) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the remotes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := f.use(false)
			if err != nil {
				return err
			}
			rs := remotecfg.List()
			out := cmd.OutOrStdout()
			if asJSON {
				type remote struct {
					Name   string   `json:"name"`
					Type   string   `json:"type"`
					UsedBy []string `json:"used_by"`
				}
				list := []remote{}
				for _, r := range rs {
					list = append(list, remote{Name: r.Name, Type: r.Type, UsedBy: append([]string{}, f.usedBy(r.Name)...)})
				}
				return json.NewEncoder(out).Encode(list)
			}
			if len(rs) == 0 {
				fmt.Fprintf(out, "No remotes in %s. Add one with 'fetchmount remote add'.\n", path)
				return nil
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tTYPE\tUSED BY")
			for _, r := range rs {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, r.Type, strings.Join(f.usedBy(r.Name), ", "))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the remotes as JSON")
	return cmd
}

func remoteShowCmd(f remoteFlags) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "show <name>",
		Short: "Show a remote's settings (passwords and tokens hidden)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			typ, settings, err := remotecfg.Show(args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				// Secrets are listed by key only: whether one is set.
				v := struct {
					Name     string            `json:"name"`
					Type     string            `json:"type"`
					Settings map[string]string `json:"settings"`
					Secrets  []string          `json:"secrets"`
					UsedBy   []string          `json:"used_by"`
				}{Name: args[0], Type: typ, Settings: map[string]string{}, Secrets: []string{}, UsedBy: f.usedBy(args[0])}
				for _, s := range settings {
					if s.Secret {
						v.Secrets = append(v.Secrets, s.Key)
					} else if s.Key != "type" {
						v.Settings[s.Key] = s.Value
					}
				}
				return json.NewEncoder(out).Encode(v)
			}
			fmt.Fprintf(out, "[%s]\n", args[0])
			for _, s := range settings {
				fmt.Fprintf(out, "%s = %s\n", s.Key, s.Value)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the settings as JSON (secrets by key only)")
	return cmd
}

// parseSettings turns key=value arguments into a map.
func parseSettings(args []string) (map[string]string, error) {
	m := map[string]string{}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%q: settings are given as key=value", a)
		}
		m[strings.TrimSpace(k)] = v
	}
	return m, nil
}

func remoteAddCmd(f remoteFlags) *cobra.Command {
	var all, asJSON bool
	cmd := &cobra.Command{
		Use:   "add [<name> [<type> [key=value...]]]",
		Short: "Add a remote",
		Long: "Add a remote, asking rclone's questions for its type.\n\n" +
			"With no type, every question is asked (as 'rclone config' does). With a type and settings,\n" +
			"only what the settings don't answer is asked: for an OAuth service such as onedrive or\n" +
			"drive, the sign-in, in a web browser. On a machine without a browser, answer no to the\n" +
			"browser question and run 'fetchmount remote authorize' on one that has one.\n\n" +
			"Google Drive needs an OAuth client ID of your own (client_id and client_secret).\n\n" +
			"Examples:\n" +
			"  fetchmount remote add\n" +
			"  fetchmount remote add nas sftp host=nas.lan user=me key_file=~/.ssh/id_ed25519\n" +
			"  fetchmount remote add od onedrive\n" +
			"  fetchmount remote add gd drive client_id=ID client_secret=SECRET\n\n" +
			"'fetchmount remote types TYPE' lists a type's settings. Passwords are given in plain text.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(true); err != nil {
				return err
			}
			if asJSON {
				if len(args) < 2 {
					return errors.New("--json needs the name and type of the remote")
				}
				settings, err := parseSettings(args[2:])
				if err != nil {
					return err
				}
				j := startJSON(cmd.OutOrStdout(), cmd.InOrStdin())
				if settings, err = j.withSettings(settings); err != nil {
					return err
				}
				if err := addRemote(cmd, j, args[0], args[1], settings, all); err != nil {
					return err
				}
				j.done()
				return nil
			}
			p := newPrompter(cmd.InOrStdin(), cmd.OutOrStdout())
			var name, typ string
			if len(args) > 0 {
				name = args[0]
				if err := remotecfg.CheckName(name); err != nil {
					return err
				}
			} else {
				var err error
				if name, err = askName(p); err != nil {
					return err
				}
			}
			if len(args) > 1 {
				typ = args[1]
			} else {
				var err error
				if typ, err = askType(cmd, p); err != nil {
					return err
				}
				all = true
			}
			settings, err := parseSettings(args[min(len(args), 2):])
			if err != nil {
				return err
			}
			if err := addRemote(cmd, p, name, typ, settings, all); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "\nRemote %q added. Use it in a profile with: fetchmount init <profile> --local DIR --remote %s:PATH\n", name, name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "ask every question, as with no settings given")
	cmd.Flags().BoolVar(&asJSON, "json", false, "ask the questions as JSON lines on stdout, answers on stdin (for programs)")
	return cmd
}

// addRemote creates a remote, removing it again if the user gives up
// half way (Ctrl-C included).
func addRemote(cmd *cobra.Command, p remotecfg.Asker, name, typ string, settings map[string]string, all bool) error {
	stop := onInterrupt(func() { _ = remotecfg.Delete(name) })
	defer stop()
	return remotecfg.Create(cmd.Context(), name, typ, settings, all, p)
}

func askName(p *prompter) (string, error) {
	for {
		name, err := p.line("Name for the new remote> ")
		if err != nil {
			return "", err
		}
		if name == "" {
			continue
		}
		if err := remotecfg.CheckName(name); err != nil {
			fmt.Fprintln(p.out, err)
			continue
		}
		return name, nil
	}
}

func askType(cmd *cobra.Command, p *prompter) (string, error) {
	bs := remotecfg.Backends()
	fmt.Fprintln(p.out, "\nType of remote:")
	for i, b := range bs {
		fmt.Fprintf(p.out, "%3d) %-22s %s\n", i+1, b.Name, shorten(b.Description, 56))
	}
	for {
		a, err := p.line("Choose a number or a type> ")
		if err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= len(bs) {
			return bs[n-1].Name, nil
		}
		for _, b := range bs {
			if b.Name == a {
				return a, nil
			}
		}
		if a != "" {
			fmt.Fprintf(p.out, "%q isn't a remote type.\n", a)
		}
	}
}

// shorten cuts s to n characters at most, at a word boundary.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if i := strings.LastIndex(s[:n-1], " "); i > 0 {
		n = i + 1
	}
	return strings.TrimRight(s[:n-1], " ,") + "…"
}

func remoteEditCmd(f remoteFlags) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "edit <name> [key=value...]",
		Short: "Change a remote's settings",
		Long: "With settings, change just those (an empty value removes one; passwords in plain text).\n" +
			"Without, ask every question again, with the current values as the defaults.\n\n" +
			"Running profiles that use the remote are offered a restart, to use the new settings at once.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			if asJSON {
				// Only the settings given change; nothing is asked.
				settings, err := parseSettings(args[1:])
				if err != nil {
					return err
				}
				j := startJSON(cmd.OutOrStdout(), cmd.InOrStdin())
				if settings, err = j.withSettings(settings); err != nil {
					return err
				}
				if err := remotecfg.Set(args[0], settings); err != nil {
					return err
				}
				j.done()
				return nil
			}
			if len(args) > 1 {
				settings, err := parseSettings(args[1:])
				if err != nil {
					return err
				}
				if err := remotecfg.Set(args[0], settings); err != nil {
					return err
				}
			} else {
				p := newPrompter(cmd.InOrStdin(), cmd.OutOrStdout())
				stop := onInterrupt(func() {})
				defer stop()
				if err := remotecfg.Edit(cmd.Context(), args[0], p); err != nil {
					return err
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Remote %q updated.\n", args[0])
			offerRestart(cmd, f, args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, `read the settings to change as {"settings": {…}} on stdin; answer in JSON (for programs)`)
	return cmd
}

func remoteReconnectCmd(f remoteFlags) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "reconnect <name> [key=value...]",
		Short: "Sign in to a remote again",
		Long: "Run a remote's own set-up steps again: for an OAuth service, a new sign-in (when its token\n" +
			"was revoked or has expired). Settings given answer its questions (config_is_local=true).",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			answers, err := parseSettings(args[1:])
			if err != nil {
				return err
			}
			if asJSON {
				j := startJSON(cmd.OutOrStdout(), cmd.InOrStdin())
				if answers, err = j.withSettings(answers); err != nil {
					return err
				}
				if err := remotecfg.Reconnect(cmd.Context(), args[0], answers, j); err != nil {
					return err
				}
				j.done()
				return nil
			}
			p := newPrompter(cmd.InOrStdin(), cmd.OutOrStdout())
			stop := onInterrupt(func() {})
			defer stop()
			if err := remotecfg.Reconnect(cmd.Context(), args[0], answers, p); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Remote %q reconnected.\n", args[0])
			offerRestart(cmd, f, args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "ask the questions as JSON lines on stdout, answers on stdin (for programs)")
	return cmd
}

func refuseIfUsed(f remoteFlags, name, what string) error {
	if ps := f.usedBy(name); len(ps) > 0 {
		return fmt.Errorf("can't %s remote %q: profile %s uses it (remove the profile first with 'fetchmount profile remove')",
			what, name, strings.Join(ps, ", "))
	}
	return nil
}

func remoteRenameCmd(f remoteFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename a remote",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			if err := refuseIfUsed(f, args[0], "rename"); err != nil {
				return err
			}
			if err := remotecfg.Rename(args[0], args[1]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Remote %q renamed to %q.\n", args[0], args[1])
			return nil
		},
	}
}

func remoteDeleteCmd(f remoteFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a remote (its settings only: nothing on the remote is touched)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			if err := refuseIfUsed(f, args[0], "delete"); err != nil {
				return err
			}
			if err := remotecfg.Delete(args[0]); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Remote %q deleted.\n", args[0])
			return nil
		},
	}
}

func remoteImportCmd(f remoteFlags) *cobra.Command {
	var from string
	var replace bool
	cmd := &cobra.Command{
		Use:   "import [name...]",
		Short: "Copy remotes from an rclone config file",
		Long: "Copy remotes (all of them, or those named) from an rclone config file: by default\n" +
			"rclone's own ($RCLONE_CONFIG, or ~/.config/rclone/rclone.conf). An encrypted file\n" +
			"asks for its password ($RCLONE_CONFIG_PASS is used if set).\n\n" +
			"The copy is independent: rclone and fetchmount each keep their own settings and tokens.\n" +
			"A few services (Box, for one) cancel the old token when one copy renews it; if the\n" +
			"other copy then fails to connect, sign it in again ('fetchmount remote reconnect').",
		RunE: func(cmd *cobra.Command, args []string) error {
			if from == "" {
				var err error
				if from, err = remotecfg.RcloneDefaultPath(); err != nil {
					return err
				}
			}
			path, err := f.use(true)
			if err != nil {
				return err
			}
			copied, skipped, err := remotecfg.Import(from, args, replace)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			for _, n := range copied {
				fmt.Fprintf(out, "Imported %s.\n", n)
			}
			for _, n := range skipped {
				fmt.Fprintf(out, "Skipped %s: fetchmount already has a remote called that (--replace replaces it).\n", n)
			}
			if len(copied) == 0 && len(skipped) == 0 {
				fmt.Fprintf(out, "No remotes in %s.\n", from)
			} else if len(copied) > 0 {
				fmt.Fprintf(out, "Saved in %s.\n", path)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "rclone config file to copy from (default: rclone's own)")
	cmd.Flags().BoolVar(&replace, "replace", false, "replace remotes fetchmount already has with the same name")
	return cmd
}

func remoteAuthorizeCmd() *cobra.Command {
	var noBrowser bool
	cmd := &cobra.Command{
		Use:   "authorize <type> [<blob> | <client-id> <client-secret>]",
		Short: "Sign in on this machine for a remote being set up on another",
		Long: "For setting up an OAuth remote on a machine without a web browser: answer no to the\n" +
			"browser question there, run the command it shows here, on a machine with a browser,\n" +
			"and paste the result back. Works like 'rclone authorize'; its result can be pasted\n" +
			"into rclone too.",
		Args: cobra.RangeArgs(1, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			// No config file is read or written: the result is printed.
			return remotecfg.Authorize(cmd.Context(), args, noBrowser)
		},
	}
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "don't open the browser: print the address to open")
	return cmd
}

func remoteTypesCmd() *cobra.Command {
	var advanced bool
	cmd := &cobra.Command{
		Use:   "types [type]",
		Short: "List the types of remote, or the settings of one",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			if len(args) == 0 {
				for _, b := range remotecfg.Backends() {
					fmt.Fprintf(tw, "%s\t%s\n", b.Name, b.Description)
				}
				return tw.Flush()
			}
			ri, err := fs.Find(args[0])
			if err != nil {
				return fmt.Errorf("unknown remote type %q", args[0])
			}
			fmt.Fprintf(out, "%s: %s\n\n", ri.Name, ri.Description)
			fmt.Fprintln(tw, "SETTING\tDEFAULT\tDESCRIPTION")
			hidden := 0
			for _, o := range ri.Options {
				if o.Hide&fs.OptionHideConfigurator != 0 {
					continue
				}
				if o.Advanced && !advanced {
					hidden++
					continue
				}
				help, _, _ := strings.Cut(strings.TrimSpace(o.Help), "\n")
				def := fmt.Sprint(o.Default)
				if o.Default == nil {
					def = ""
				}
				if o.Required && def == "" {
					def = "(required)"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", o.Name, def, help)
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			if hidden > 0 {
				fmt.Fprintf(out, "\n%d advanced settings not shown (--advanced shows them).\n", hidden)
			}
			fmt.Fprintf(out, "More: https://rclone.org/%s/\n", ri.Name)
			return nil
		},
	}
	cmd.Flags().BoolVar(&advanced, "advanced", false, "include advanced settings")
	return cmd
}

func remoteLsCmd(f remoteFlags) *cobra.Command {
	var asJSON, dirsOnly bool
	cmd := &cobra.Command{
		Use:   "ls <remote:path>",
		Short: "List a folder on a remote",
		Long:  "List a folder on a remote, to find the path for a profile ('fetchmount init --remote').",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := f.use(false); err != nil {
				return err
			}
			if name := remotecfg.NameOf(args[0]); name != "" && !remotecfg.Defined(name) {
				return fmt.Errorf("no remote %q in %s", name, remotecfg.Path())
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			r, err := remote.New(ctx, args[0])
			if err != nil {
				return err
			}
			es, err := r.List(ctx, "")
			if err != nil {
				return fmt.Errorf("listing %s: %w", args[0], err)
			}
			type entry struct {
				Name  string `json:"name"`
				Dir   bool   `json:"dir"`
				Size  int64  `json:"size"`
				MTime int64  `json:"mtime"`
			}
			list := []entry{}
			for _, e := range es {
				if dirsOnly && e.Kind != store.KindDir {
					continue
				}
				list = append(list, entry{Name: e.Name, Dir: e.Kind == store.KindDir, Size: e.Size, MTime: e.MTime.Unix()})
			}
			sort.Slice(list, func(i, j int) bool {
				if list[i].Dir != list[j].Dir {
					return list[i].Dir
				}
				return strings.ToLower(list[i].Name) < strings.ToLower(list[j].Name)
			})
			out := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(out).Encode(list)
			}
			for _, e := range list {
				if e.Dir {
					fmt.Fprintf(out, "%s/\n", e.Name)
				} else {
					fmt.Fprintln(out, e.Name)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the entries as JSON")
	cmd.Flags().BoolVar(&dirsOnly, "dirs", false, "list folders only")
	return cmd
}
