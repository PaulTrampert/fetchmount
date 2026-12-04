package main

import (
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
	for _, bad := range []string{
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
