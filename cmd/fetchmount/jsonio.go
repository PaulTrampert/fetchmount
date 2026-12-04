package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/rclone/rclone/lib/oauthutil"

	"github.com/PaulTrampert/fetchmount/internal/remotecfg"
)

// The JSON mode of the commands that ask questions (remote add and
// reconnect, with --json) is how the app's window sets up remotes with
// rclone's own flow (PLAN.md §14, M6). The first line on stdin gives the
// settings, {"settings": {"key": "value", …}}, merged with those given as
// arguments: passwords go there, never in the arguments, which other
// processes can read. Then each line on stdout is one JSON object with a
// "type":
//
//	question  rclone asks something: name, help, default, examples
//	          ([{value, help}]), exclusive (only the examples), required,
//	          password, confirm (yes/no: answer "true" or "false"), and
//	          error (why the previous answer was refused). The answer is
//	          one line on stdin: {"answer": "..."}. End of input cancels.
//	notice    something to show, with nothing to answer: text.
//	browser   the sign-in page was opened in the browser: url, for a
//	          "waiting for the browser" view (and in case it didn't open).
//	done      the command succeeded.
//	error     it failed: message (the last line; the exit status is 1).
//
// rclone's own messages go to stderr, never stdout.

// jsonMsg is one line of output.
type jsonMsg struct {
	Type string `json:"type"`
	// question
	Name      string        `json:"name,omitempty"`
	Help      string        `json:"help,omitempty"`
	Default   string        `json:"default,omitempty"`
	Examples  []jsonExample `json:"examples,omitempty"`
	Exclusive bool          `json:"exclusive,omitempty"`
	Required  bool          `json:"required,omitempty"`
	Password  bool          `json:"password,omitempty"`
	Confirm   bool          `json:"confirm,omitempty"`
	Error     string        `json:"error,omitempty"`
	// notice
	Text string `json:"text,omitempty"`
	// browser
	URL string `json:"url,omitempty"`
	// error
	Message string `json:"message,omitempty"`
}

type jsonExample struct {
	Value string `json:"value"`
	Help  string `json:"help,omitempty"`
}

// jsonIO writes the protocol's lines and reads the answers.
type jsonIO struct {
	mu  sync.Mutex
	out io.Writer
	in  *bufio.Reader
}

// jsonOut is set while a command runs in JSON mode, so main reports a
// failure as an error line.
var jsonOut *jsonIO

// startJSON switches the command to JSON mode: protocol lines go to out,
// and anything else that would write to stdout goes to stderr. rclone's
// browser sign-in reports the page it opens.
func startJSON(out io.Writer, in io.Reader) *jsonIO {
	j := &jsonIO{out: out, in: bufio.NewReader(in)}
	if f, ok := out.(*os.File); ok && f == os.Stdout {
		os.Stdout = os.Stderr
	}
	open := oauthutil.OpenURL
	oauthutil.OpenURL = func(url string) error {
		j.send(jsonMsg{Type: "browser", URL: url})
		return open(url)
	}
	jsonOut = j
	return j
}

func (j *jsonIO) send(m jsonMsg) {
	j.mu.Lock()
	defer j.mu.Unlock()
	b, _ := json.Marshal(m)
	j.out.Write(append(b, '\n'))
}

// settings reads the first line of input: the settings, {"settings": {…}}.
func (j *jsonIO) settings() (map[string]string, error) {
	line, err := j.in.ReadString('\n')
	if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
		if errors.Is(err, io.EOF) {
			return nil, errCancelled
		}
		return nil, err
	}
	var v struct {
		Settings map[string]string `json:"settings"`
	}
	if err := json.Unmarshal([]byte(line), &v); err != nil {
		return nil, fmt.Errorf(`the first line of input must be {"settings": {…}}: %w`, err)
	}
	if v.Settings == nil {
		v.Settings = map[string]string{}
	}
	return v.Settings, nil
}

// withSettings reads the settings line and merges the settings given as
// arguments into it.
func (j *jsonIO) withSettings(args map[string]string) (map[string]string, error) {
	m, err := j.settings()
	if err != nil {
		return nil, err
	}
	for k, v := range args {
		m[k] = v
	}
	return m, nil
}

// errCancelled is returned when the other side closes its input.
var errCancelled = errors.New("cancelled")

// Ask implements remotecfg.Asker. An answer that can't be used is asked
// again, with the reason, as the terminal prompter does.
func (j *jsonIO) Ask(ctx context.Context, q remotecfg.Question) (string, error) {
	o := q.Option
	if o == nil {
		if q.Error != "" {
			j.send(jsonMsg{Type: "notice", Text: strings.TrimSpace(q.Error)})
		}
		return "", nil
	}
	m := jsonMsg{Type: "question", Name: o.Name, Help: strings.TrimSpace(o.Help), Default: fmt.Sprint(o.Default),
		Exclusive: o.Exclusive && len(o.Examples) > 0, Required: o.Required, Password: o.IsPassword,
		Confirm: q.IsConfirm(), Error: strings.TrimSpace(q.Error)}
	for _, ex := range o.Examples {
		m.Examples = append(m.Examples, jsonExample{Value: ex.Value, Help: strings.TrimSpace(ex.Help)})
	}
	for {
		j.send(m)
		line, err := j.in.ReadString('\n')
		if err != nil && (line == "" || !errors.Is(err, io.EOF)) {
			if errors.Is(err, io.EOF) {
				return "", errCancelled
			}
			return "", err
		}
		var a struct {
			Answer *string `json:"answer"`
		}
		if err := json.Unmarshal([]byte(line), &a); err != nil || a.Answer == nil {
			m.Error = `answers are lines of the form {"answer": "..."}`
			continue
		}
		ans := *a.Answer
		if ans == "" && !o.IsPassword {
			ans = m.Default
		}
		switch {
		case ans == "" && o.Required && !(o.IsPassword && m.Default != ""):
			m.Error = "An answer is required."
		case ans != "" && m.Exclusive && !isExample(o.Examples, ans):
			m.Error = fmt.Sprintf("%q isn't one of the choices.", ans)
		case ans != "" && !o.IsPassword && o.Copy().Set(ans) != nil:
			m.Error = fmt.Sprintf("Can't use %q: %v", ans, o.Copy().Set(ans))
		default:
			if o.IsPassword && ans == "" {
				ans = m.Default // keep the current (obscured) password
			}
			return ans, nil
		}
	}
}

// done ends a successful JSON-mode command.
func (j *jsonIO) done() { j.send(jsonMsg{Type: "done"}) }

// fail ends a failed one.
func (j *jsonIO) fail(err error) { j.send(jsonMsg{Type: "error", Message: err.Error()}) }
