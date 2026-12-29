package esisso

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/dedo1911/eve-go-esi/internal/jwt"
)

const (
	keysMaxAge = time.Hour
	// An unknown key ID makes us look for new keys, but no more often than this:
	// anyone can send a token with a made-up one.
	keysMinAge = time.Minute
)

// Verify checks an access token you didn't get from [Client.Exchange] or
// [Client.Refresh]: that the SSO signed it, for this application, and that it
// has not expired. A bad token gives [ErrInvalidToken]; any other error means
// that the SSO's keys could not be read.
func (c *Client) Verify(ctx context.Context, accessToken string) (Character, error) {
	t, err := jwt.Decode(accessToken)
	if err != nil {
		return Character{}, invalid("%v", err)
	}
	k, err := c.key(ctx, t.Header.Kid)
	if err != nil {
		return Character{}, err
	}
	// The key says which algorithm it is for. The token doesn't get to choose.
	if k == nil || k.alg != t.Header.Alg || !k.verify(t) {
		return Character{}, invalid("bad signature")
	}
	return c.check(t)
}

type keySet struct {
	mu   sync.Mutex
	keys map[string]*key
	at   time.Time
}

type key struct {
	alg    string
	public crypto.PublicKey
}

func (k *key) verify(t *jwt.Token) bool {
	sum := sha256.Sum256([]byte(t.Signed))
	switch pub := k.public.(type) {
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], t.Signature) == nil
	case *ecdsa.PublicKey:
		if len(t.Signature) != 64 {
			return false
		}
		r, s := new(big.Int).SetBytes(t.Signature[:32]), new(big.Int).SetBytes(t.Signature[32:])
		return ecdsa.Verify(pub, sum[:], r, s)
	}
	return false
}

// key returns nil when the SSO has no such key.
func (c *Client) key(ctx context.Context, kid string) (*key, error) {
	s := &c.keys
	s.mu.Lock()
	defer s.mu.Unlock()
	age := c.now().Sub(s.at)
	k := s.keys[kid]
	if s.keys != nil && (k != nil && age < keysMaxAge || k == nil && age < keysMinAge) {
		return k, nil
	}
	keys, err := c.fetchKeys(ctx)
	if err != nil {
		if k != nil {
			// The SSO rarely changes its keys. Better an old one than none.
			// Ask again in a while, not on every call.
			s.at = c.now().Add(keysMinAge - keysMaxAge)
			return k, nil
		}
		return nil, err
	}
	s.keys, s.at = keys, c.now()
	return keys[kid], nil
}

func (c *Client) fetchKeys(ctx context.Context) (map[string]*key, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.Endpoints.Keys, nil)
	if err != nil {
		return nil, fmt.Errorf("esisso: %w", err)
	}
	raw, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var body struct {
		Keys []struct{ Alg, Kid, Kty, Crv, N, E, X, Y string }
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("esisso: decode keys: %w", err)
	}
	num := func(s string) *big.Int {
		b, _ := base64.RawURLEncoding.DecodeString(s)
		return new(big.Int).SetBytes(b)
	}
	keys := map[string]*key{}
	for _, k := range body.Keys {
		switch {
		case k.Kty == "RSA" && k.Alg == "RS256":
			n, e := num(k.N), num(k.E)
			if n.BitLen() < 2048 || !e.IsInt64() || e.Int64() < 3 || e.Int64() > 1<<31-1 {
				continue
			}
			keys[k.Kid] = &key{k.Alg, &rsa.PublicKey{N: n, E: int(e.Int64())}}
		case k.Kty == "EC" && k.Alg == "ES256" && k.Crv == "P-256":
			pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: num(k.X), Y: num(k.Y)}
			if _, err := pub.ECDH(); err != nil { // not on the curve
				continue
			}
			keys[k.Kid] = &key{k.Alg, pub}
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("esisso: no usable keys at %s", c.cfg.Endpoints.Keys)
	}
	return keys, nil
}
