package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinkURL(t *testing.T) {
	ok := "[fetchmount Link]\nName=Plan\nURL=https://docs.google.com/document/d/X/edit\nRemoteId=X\n"
	if u, err := linkURL(strings.NewReader(ok)); err != nil || u != "https://docs.google.com/document/d/X/edit" {
		t.Errorf("linkURL = %q, %v", u, err)
	}
	// Made before the rename to fetchmount: still opens.
	old := strings.Replace(ok, "[fetchmount Link]", "[CloudFS Link]", 1)
	if u, err := linkURL(strings.NewReader(old)); err != nil || u != "https://docs.google.com/document/d/X/edit" {
		t.Errorf("old header: linkURL = %q, %v", u, err)
	}
	// A locked folder's link has no address: the daemon is asked.
	if u, err := linkURL(strings.NewReader("[fetchmount Link]\nName=Vault\nOpen=online\n")); !errors.Is(err, errAskDaemon) {
		t.Errorf("a locked folder's link: %q, %v", u, err)
	}
	for _, bad := range []string{
		"[Desktop Entry]\nOpen=online\n",
		"[Desktop Entry]\nURL=https://example.com/\n",
		"[fetchmount Link]\nName=x\n",
		"[fetchmount Link]\nURL=file:///etc/passwd\n",
		"[fetchmount Link]\nURL=javascript:alert(1)\n",
		"",
	} {
		if u, err := linkURL(strings.NewReader(bad)); err == nil {
			t.Errorf("%q gave %q", bad, u)
		}
	}
}

// A copy of a locked folder's link stands for nothing: the daemon isn't
// asked about it.
func TestOpenLinkCopy(t *testing.T) {
	p := filepath.Join(t.TempDir(), "Vault.glink")
	if err := os.WriteFile(p, []byte("[fetchmount Link]\nName=Vault\nOpen=online\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	cfg := ""
	c := openLinkCmd(&cfg)
	c.SetArgs([]string{"--print", p})
	c.SilenceErrors, c.SilenceUsage = true, true
	if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "copy") {
		t.Errorf("opened a copy: %v", err)
	}
}
