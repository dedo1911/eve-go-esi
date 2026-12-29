package esisso

import (
	"context"
	"fmt"
	"time"
)

// An access token is replaced this long before it expires, so that it doesn't
// run out on its way to ESI.
const refreshEarly = time.Minute

// Source hands out access tokens for one character and refreshes them when they
// are about to expire. Keep one per character for as long as you need it: a new
// one starts with a refresh. It is safe for concurrent use.
type Source struct {
	client *Client
	save   func(ctx context.Context, refreshToken string) error
	// lock is a mutex that a context can interrupt.
	lock    chan struct{}
	refresh string
	unsaved bool
	token   *Token
}

// Source returns a Source that starts from a stored refresh token.
//
// The SSO may replace the refresh token when it is used, and the old one can
// then stop working. save is called with the new one and has to store it. If it
// fails, Token returns the error, and the next call to Token tries again to
// save. save may be nil if losing the login is acceptable.
func (c *Client) Source(refreshToken string, save func(ctx context.Context, refreshToken string) error) *Source {
	return &Source{client: c, save: save, lock: make(chan struct{}, 1), refresh: refreshToken}
}

// Token returns an access token that is good for at least a minute. When it
// fails, [IsRevoked] tells whether the player has to log in again.
func (s *Source) Token(ctx context.Context) (string, error) {
	t, err := s.Current(ctx)
	if err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

// Current is Token with the character and the expiry.
func (s *Source) Current(ctx context.Context) (*Token, error) {
	select {
	case s.lock <- struct{}{}:
		defer func() { <-s.lock }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Once the request is out, the old refresh token may be spent. Hanging up
	// would lose its replacement, so from here on the caller can't cancel. The
	// http.Client's timeout still applies.
	ctx = context.WithoutCancel(ctx)
	if s.token == nil || s.client.now().Add(refreshEarly).After(s.token.Expires) {
		t, err := s.client.Refresh(ctx, s.refresh)
		if err != nil {
			return nil, err
		}
		s.unsaved = s.unsaved || t.RefreshToken != s.refresh
		s.refresh, s.token = t.RefreshToken, t
	}
	if s.unsaved && s.save != nil {
		if err := s.save(ctx, s.refresh); err != nil {
			return nil, fmt.Errorf("esisso: save the new refresh token: %w", err)
		}
	}
	s.unsaved = false
	t := *s.token
	return &t, nil
}
