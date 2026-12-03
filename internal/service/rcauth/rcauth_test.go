package rcauth

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/config/configmap"
	"golang.org/x/oauth2"
)

func setToken(t *testing.T, m configmap.Simple, access string, expiry time.Time) {
	t.Helper()
	b, err := json.Marshal(&oauth2.Token{AccessToken: access, TokenType: "Bearer", Expiry: expiry})
	if err != nil {
		t.Fatal(err)
	}
	m.Set("token", string(b))
}

func TestSource(t *testing.T) {
	m := configmap.Simple{}
	setToken(t, m, "one", time.Now().Add(time.Hour))
	refreshes := 0
	var refresh func(context.Context) error = func(context.Context) error {
		refreshes++
		setToken(t, m, "two", time.Now().Add(time.Hour))
		return nil
	}
	s := &Source{name: "r", m: m, refresh: func(ctx context.Context) error { return refresh(ctx) }}

	tok, err := s.Token()
	if err != nil || tok.AccessToken != "one" || refreshes != 0 {
		t.Fatalf("valid token: %v, %v, %d refreshes", tok, err, refreshes)
	}

	// Expired: rclone is made to refresh it, and the new one is read.
	setToken(t, m, "one", time.Now().Add(-time.Minute))
	if tok, err = s.Token(); err != nil || tok.AccessToken != "two" || refreshes != 1 {
		t.Fatalf("expired token: %v, %v, %d refreshes", tok, err, refreshes)
	}

	// Refused by the service: the same.
	s.Invalidate()
	refresh = func(context.Context) error {
		refreshes++
		setToken(t, m, "three", time.Now().Add(time.Hour))
		return nil
	}
	if tok, err = s.Token(); err != nil || tok.AccessToken != "three" {
		t.Fatalf("refused token: %v, %v", tok, err)
	}

	// rclone can't refresh it: its error is reported.
	setToken(t, m, "three", time.Now().Add(-time.Minute))
	refresh = func(context.Context) error { return errors.New("invalid_grant") }
	if _, err = s.Token(); err == nil {
		t.Fatal("no error when rclone couldn't refresh")
	}
}
