package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/rclone/rclone/fs"
	"golang.org/x/term"

	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
)

// prompter asks rclone's set-up questions on the terminal, the way
// `rclone config` does: numbered choices, yes/no questions, and passwords
// typed without echo (twice). Without a terminal it reads answers line by
// line, so it can be scripted.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
	// tty is the terminal input, if there is one (for passwords).
	tty *os.File
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	p := &prompter{in: bufio.NewReader(in), out: out}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		p.tty = f
	}
	return p
}

// errNoInput is returned when input ends before a question is answered.
var errNoInput = errors.New("no more input")

func (p *prompter) line(prompt string) (string, error) {
	fmt.Fprint(p.out, prompt)
	s, err := p.in.ReadString('\n')
	if err == io.EOF && s != "" {
		err = nil
	}
	if err == io.EOF {
		fmt.Fprintln(p.out)
		return "", errNoInput
	}
	return strings.TrimSpace(s), err
}

func (p *prompter) secret(prompt string) (string, error) {
	if p.tty == nil {
		return p.line(prompt)
	}
	fmt.Fprint(p.out, prompt)
	b, err := term.ReadPassword(int(p.tty.Fd()))
	fmt.Fprintln(p.out)
	return string(b), err
}

// confirm asks a yes/no question of our own.
func (p *prompter) confirm(question string, def bool) (bool, error) {
	hint := "Y/n"
	if !def {
		hint = "y/N"
	}
	for {
		prompt := hint + "> "
		if question != "" {
			prompt = fmt.Sprintf("%s [%s] ", question, hint)
		}
		a, err := p.line(prompt)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(a) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
	}
}

// Ask implements remotecfg.Asker.
func (p *prompter) Ask(ctx context.Context, q remotecfg.Question) (string, error) {
	if q.Error != "" {
		fmt.Fprintf(p.out, "\n%s\n", strings.TrimSpace(q.Error))
	}
	o := q.Option
	if o == nil {
		return "", nil
	}
	fmt.Fprintln(p.out)
	// Answers to set-up questions are named config_*: the name means
	// nothing to the user.
	if !strings.HasPrefix(o.Name, "config_") {
		fmt.Fprintf(p.out, "Option %s.\n", o.Name)
	}
	if help := strings.TrimSpace(o.Help); help != "" {
		fmt.Fprintln(p.out, help)
	}
	def := fmt.Sprint(o.Default)
	a, err := p.answer(q, def)
	if errors.Is(err, errNoInput) {
		return "", fmt.Errorf("no answer for %q: input ended (it can be given as %s=VALUE)", o.Name, o.Name)
	}
	return a, err
}

func (p *prompter) answer(q remotecfg.Question, def string) (string, error) {
	o := q.Option
	switch {
	case q.IsConfirm():
		yes, err := p.confirm("", def == "true")
		return strconv.FormatBool(yes), err
	case o.IsPassword:
		return p.password(def, o.Required)
	}
	if len(o.Examples) > 0 {
		for i, ex := range o.Examples {
			help := strings.ReplaceAll(strings.TrimSpace(ex.Help), "\n", "\n       ")
			if help == "" || help == ex.Value {
				fmt.Fprintf(p.out, "%3d) %s\n", i+1, ex.Value)
			} else {
				fmt.Fprintf(p.out, "%3d) %s\n       %s\n", i+1, ex.Value, help)
			}
		}
	}
	prompt := "Enter a value"
	if _, isBool := o.Default.(bool); isBool {
		prompt = "Enter true or false"
	}
	switch {
	case len(o.Examples) > 0 && o.Exclusive:
		prompt = "Choose a number"
	case len(o.Examples) > 0:
		prompt = "Choose a number, or enter a value"
	}
	switch {
	case def != "":
		prompt += fmt.Sprintf(" (default: %s)", def)
	case o.Required:
		prompt += " (required)"
	default:
		prompt += " (Enter for none)"
	}
	for {
		a, err := p.line(prompt + "> ")
		if err != nil {
			return "", err
		}
		if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= len(o.Examples) {
			return o.Examples[n-1].Value, nil
		}
		if a == "" {
			a = def
		}
		if a == "" && o.Required {
			continue
		}
		if a != "" && o.Exclusive && len(o.Examples) > 0 && !isExample(o.Examples, a) {
			fmt.Fprintf(p.out, "%q isn't one of the choices.\n", a)
			continue
		}
		if a != "" {
			if err := o.Copy().Set(a); err != nil {
				fmt.Fprintf(p.out, "Can't use %q: %v\n", a, err)
				continue
			}
		}
		return a, nil
	}
}

func isExample(exs fs.OptionExamples, v string) bool {
	for _, ex := range exs {
		if ex.Value == v {
			return true
		}
	}
	return false
}

// password asks for a password twice. def is the current (obscured)
// value while editing: Enter keeps it.
func (p *prompter) password(def string, required bool) (string, error) {
	switch {
	case def != "":
		fmt.Fprintln(p.out, "A password is set. Type a new one, or press Enter to keep it.")
	case !required:
		fmt.Fprintln(p.out, "Type the password, or press Enter for none.")
	}
	for {
		a, err := p.secret("password> ")
		if err != nil {
			return "", err
		}
		if a == "" {
			if def == "" && required {
				continue
			}
			return def, nil
		}
		again, err := p.secret("again> ")
		if err != nil {
			return "", err
		}
		if a == again {
			return a, nil
		}
		fmt.Fprintln(p.out, "The passwords don't match.")
	}
}

// onInterrupt runs cleanup and exits if the user presses Ctrl-C (or the
// command is terminated) before stop is called. Reads from the terminal
// can't be cancelled, so waiting for them to notice a cancelled context
// isn't an option. The terminal's settings (echo, which a password prompt
// turns off) are put back first.
func onInterrupt(cleanup func()) (stop func()) {
	var saved *term.State
	if term.IsTerminal(int(os.Stdin.Fd())) {
		saved, _ = term.GetState(int(os.Stdin.Fd()))
	}
	ch := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-ch:
			if saved != nil {
				_ = term.Restore(int(os.Stdin.Fd()), saved)
			}
			fmt.Fprintln(os.Stderr, "\nInterrupted.")
			cleanup()
			os.Exit(130)
		case <-done:
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
