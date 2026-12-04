package units

import "testing"

func TestSummary(t *testing.T) {
	for _, c := range []struct {
		st      State
		want    string
		failing bool
	}{
		{State{Active: "active", Sub: "running"}, "running", false},
		{State{Active: "inactive", Sub: "dead", Result: "success"}, "stopped", false},
		{State{Active: "failed", Sub: "failed", Result: "exit-code"}, "failed (exit-code)", true},
		{State{Active: "activating", Sub: "auto-restart", Result: "exit-code"}, "restarting (exit-code)", true},
		{State{Active: "activating", Sub: "start"}, "starting", false},
	} {
		if got := c.st.Summary(); got != c.want || c.st.Failing() != c.failing {
			t.Errorf("%+v: %q failing=%v, want %q %v", c.st, got, c.st.Failing(), c.want, c.failing)
		}
	}
}

func TestJobError(t *testing.T) {
	e := &JobError{Unit: "fetchmountd@p.service", What: "start", Result: "timeout"}
	if e.Error() != "start of fetchmountd@p.service timed out" {
		t.Error(e.Error())
	}
	e.Result = "skipped"
	if e.Error() != "start of fetchmountd@p.service ended with skipped" {
		t.Error(e.Error())
	}
}
