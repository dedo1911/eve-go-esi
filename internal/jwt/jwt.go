// Package jwt reads the parts of an EVE SSO access token the other packages
// need. It does not verify signatures.
package jwt

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Strings is a claim that is a string when it has one value and a list
// otherwise.
type Strings []string

func (s *Strings) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*s = Strings{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(s))
}

type Header struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
}

type Claims struct {
	Sub   string  `json:"sub"`
	Scp   Strings `json:"scp"`
	Aud   Strings `json:"aud"`
	Iss   string  `json:"iss"`
	Name  string  `json:"name"`
	Owner string  `json:"owner"`
	Exp   float64 `json:"exp"`
}

var errMalformed = errors.New("malformed token")

// Token is a decoded token. Signed is the text Signature covers.
type Token struct {
	Header    Header
	Claims    Claims
	Signed    string
	Signature []byte
}

func Decode(raw string) (*Token, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errMalformed
	}
	t := &Token{Signed: parts[0] + "." + parts[1]}
	for i, dst := range []any{&t.Header, &t.Claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, dst) != nil {
			return nil, errMalformed
		}
	}
	var err error
	if t.Signature, err = base64.RawURLEncoding.DecodeString(parts[2]); err != nil {
		return nil, errMalformed
	}
	return t, nil
}

// FromHeader reads whose token an Authorization header carries. Unlike the
// token, which changes every 20 minutes, subject and scopes survive a refresh.
func FromHeader(authorization string) (subject string, scopes []string, ok bool) {
	raw, found := strings.CutPrefix(authorization, "Bearer ")
	if !found {
		return "", nil, false
	}
	t, err := Decode(raw)
	if err != nil || t.Claims.Sub == "" {
		return "", nil, false
	}
	scopes = slices.Clone(t.Claims.Scp)
	slices.Sort(scopes)
	return t.Claims.Sub, scopes, true
}
