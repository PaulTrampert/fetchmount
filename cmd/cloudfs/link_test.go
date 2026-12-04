package main

import (
	"strings"
	"testing"
)

func TestLinkURL(t *testing.T) {
	ok := "[CloudFS Link]\nName=Plan\nURL=https://docs.google.com/document/d/X/edit\nRemoteId=X\n"
	if u, err := linkURL(strings.NewReader(ok)); err != nil || u != "https://docs.google.com/document/d/X/edit" {
		t.Errorf("linkURL = %q, %v", u, err)
	}
	for _, bad := range []string{
		"[Desktop Entry]\nURL=https://example.com/\n",
		"[CloudFS Link]\nName=x\n",
		"[CloudFS Link]\nURL=file:///etc/passwd\n",
		"[CloudFS Link]\nURL=javascript:alert(1)\n",
		"",
	} {
		if u, err := linkURL(strings.NewReader(bad)); err == nil {
			t.Errorf("%q gave %q", bad, u)
		}
	}
}
