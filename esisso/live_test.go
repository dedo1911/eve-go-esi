//go:build live

package esisso

import (
	"context"
	"errors"
	"testing"
)

func TestLiveSSO(t *testing.T) {
	c := New(Config{ClientID: "eve-go-esi-tests"})
	keys, err := c.fetchKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for kid, k := range keys {
		t.Logf("key %s: %s", kid, k.alg)
	}
	// The SSO answers an unknown client with a web page. That must not read as a
	// revoked token.
	var e *Error
	if _, err := c.Refresh(context.Background(), "nope"); !errors.As(err, &e) || IsRevoked(err) {
		t.Errorf("made-up client: %v", err)
	}
}
