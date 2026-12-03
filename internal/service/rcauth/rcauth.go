// Package rcauth gives a service extension (package service) an HTTP client
// authorised with the OAuth token rclone keeps for the remote, for the API
// calls rclone doesn't make (change feeds, conditional uploads, …).
//
// rclone stays the only one that signs in and refreshes the token
// (PLAN.md M7b): the client reads the token from the remote's config
// section, which rclone writes whenever it refreshes it. When the token
// has expired, the client makes rclone call the service (About, or a
// listing of the root), so rclone refreshes and saves it, and reads it
// again. So only one refresh token is ever in use, and the services'
// client IDs and secrets aren't needed here.
package rcauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config/configmap"
	"github.com/rclone/rclone/fs/fshttp"
	"github.com/rclone/rclone/lib/oauthutil"
	"golang.org/x/oauth2"
)

// Config returns the config map of f's remote (backend is the rclone
// backend's name, e.g. "onedrive"), for reading its settings.
func Config(f fs.Fs, backend string) (configmap.Mapper, error) {
	ri, err := fs.Find(backend)
	if err != nil {
		return nil, err
	}
	return fs.ConfigMap(ri.Prefix, ri.Options, configName(f), nil), nil
}

// configName is f's remote's section in the config file: rclone adds
// "{…}" to the name of a remote opened with overrides.
func configName(f fs.Fs) string {
	name := f.Name()
	if i := strings.IndexByte(name, '{'); i >= 0 {
		name = name[:i]
	}
	return name
}

// Client returns an HTTP client for f's service, authorised with rclone's
// token for f's remote (see the package comment). Callers that get a 401
// should call Invalidate and try once more.
func Client(ctx context.Context, f fs.Fs, backend string) (*http.Client, *Source, error) {
	m, err := Config(f, backend)
	if err != nil {
		return nil, nil, err
	}
	src := &Source{name: configName(f), m: m, refresh: refresher(f)}
	base := fshttp.NewClient(ctx)
	return &http.Client{
		Transport: &oauth2.Transport{Source: src, Base: base.Transport},
		Timeout:   base.Timeout,
	}, src, nil
}

// refresher makes rclone call f's service, which refreshes rclone's
// token if it has expired.
func refresher(f fs.Fs) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		if about := f.Features().About; about != nil {
			_, err := about(ctx)
			return err
		}
		_, err := f.List(ctx, "")
		return err
	}
}

// Source is an oauth2.TokenSource reading rclone's token.
type Source struct {
	name    string
	m       configmap.Mapper
	refresh func(ctx context.Context) error

	mu      sync.Mutex
	invalid string // an access token the service refused
}

// RefreshTimeout bounds the call that makes rclone refresh the token.
var RefreshTimeout = time.Minute

// Token implements oauth2.TokenSource.
func (s *Source) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := oauthutil.GetToken(s.name, s.m)
	if err == nil && t.Valid() && t.AccessToken != s.invalid {
		return t, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), RefreshTimeout)
	defer cancel()
	rerr := s.refresh(ctx)
	t, err = oauthutil.GetToken(s.name, s.m)
	if err == nil && t.Valid() && t.AccessToken != s.invalid {
		return t, nil
	}
	if rerr != nil {
		return nil, fmt.Errorf("refreshing the sign-in through rclone: %w", rerr)
	}
	if err != nil {
		return nil, err
	}
	return nil, errors.New("the sign-in has expired, and rclone didn't renew it")
}

// Invalidate records that the service refused the current access token
// (a 401), so the next request makes rclone refresh it.
func (s *Source) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, err := oauthutil.GetToken(s.name, s.m); err == nil {
		s.invalid = t.AccessToken
	}
}
