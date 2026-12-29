# eve-go-esi

A Go client for [ESI](https://developers.eveonline.com/docs/services/esi/overview/), the public API of EVE Online. The code is generated from ESI's OpenAPI document by a small generator that lives in this repository, so when ESI changes, one command brings the client up to date.

- One method per route, 208 of them for compatibility date 2026-11-19, with typed parameters, bodies and responses.
- Every request sends the `X-Compatibility-Date` the types were generated from.
- Optional packages for [login](#log-characters-in), [rate limits](#stay-inside-the-limits) and [caching](#cache-responses). Each works without the others.
- No dependencies outside the standard library.

The API can still change between v0 releases.

## Install

```sh
go get github.com/dedo1911/eve-go-esi
```

It needs Go 1.24 or later. The package is called `esi`.

## Use

```go
package main

import (
	"context"
	"fmt"
	"log"

	esi "github.com/dedo1911/eve-go-esi"
)

func main() {
	ctx := context.Background()
	client := esi.NewClient("my-app/1.0 (me@example.com)")

	names, _, err := client.PostUniverseNames(ctx, []int64{30000142, 587})
	if err != nil {
		log.Fatal(err)
	}
	for _, n := range names {
		fmt.Println(n.ID, n.Name)
	}
}
```

A method is named after the `operationId` in ESI's spec, so `GET /markets/{region_id}/orders` is `GetMarketsRegionIDOrders`. Its doc comment lists the scopes, in-game roles, cache time and rate limit group that ESI declares for the route.

Arguments come in this order: path parameters, request body, query parameters, options. Query parameters are fields of a struct, and a field left at its zero value isn't sent unless ESI requires it. In responses and request bodies, optional fields are pointers; `esi.Ptr` helps to fill them in.

### Authenticated routes

Pass an SSO access token with the call:

```go
assets, _, err := client.GetCharactersCharacterIDAssets(ctx, characterID,
	esi.GetCharactersCharacterIDAssetsParams{}, esi.WithToken(accessToken))
```

[esisso](#log-characters-in) gets you the token.

### Paged routes

`AllPages` reads all the pages of a route that uses `X-Pages`, here ten at a time:

```go
orders, err := esi.AllPages(ctx, 10, func(ctx context.Context, page int32) ([]esi.MarketsRegionIDOrdersGetItem, *esi.Response, error) {
	return client.GetMarketsRegionIDOrders(ctx, 10000002, esi.GetMarketsRegionIDOrdersParams{Page: page})
})
```

ESI rebuilds all the pages of a list at once. If that happens halfway through a read, entries can be missing or appear twice. `AllPages` notices because the pages have different `Last-Modified` times, and reads the list again. If it happens a second time it returns `ErrMixedSnapshots`.

Routes with cursors (`before` and `after`) have no helper: pass the cursor from the last response to the next call.

### Errors and retries

A failure status comes back as `*esi.Error`, with the status code and ESI's message:

```go
var apiErr *esi.Error
if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
	// this character lacks the in-game role
}
```

`esi.WithRetries(2)` makes the client repeat a GET that failed with a 500, 502, 503 or 504, or got no response. It is off by default, because ESI counts errors per IP and blocks the ones that cause too many.

Each call also returns a `*esi.Response` with the headers that matter: `Pages`, `ETag`, `LastModified`, `Expires`, `RetryAfter` and what is left of the limits.

## Log characters in

`esisso` does the EVE SSO login, with PKCE, and keeps access tokens fresh.

```go
sso := esisso.New(esisso.Config{
	ClientID:     os.Getenv("EVE_CLIENT_ID"),
	ClientSecret: os.Getenv("EVE_CLIENT_SECRET"), // leave empty in a desktop app
	RedirectURL:  "https://example.com/callback",
})

// Send the player to the login. Keep state and verifier in their session.
state, verifier := esisso.Random(), esisso.Random()
http.Redirect(w, r, sso.LoginURL(state, verifier, esi.ScopeAssetsReadAssetsV1), http.StatusFound)

// In the callback, after checking that the state is the one you kept:
token, err := sso.Exchange(ctx, r.FormValue("code"), verifier)
// Store token.Character.ID and token.RefreshToken.
```

After that, one `Source` per character hands out access tokens and refreshes them when needed. The SSO may replace a refresh token when it is used, so the source calls your function to store the new one:

```go
source := sso.Source(refreshToken, func(ctx context.Context, newToken string) error {
	return db.SaveRefreshToken(ctx, characterID, newToken)
})

accessToken, err := source.Token(ctx)
if esisso.IsRevoked(err) {
	// The player has to log in again. For any other error, keep the token.
}
```

`token.Character.Owner` changes when a character moves to another EVE account. Compare it with the one you stored before you let someone into an existing account.

`sso.Verify` checks the signature, audience and expiry of an access token that somebody else sends you.

## Stay inside the limits

`esilimit.Transport` reads ESI's limits off the responses and refuses requests that would break them, without sending them. It handles rate limits (429) per character and route group, the error limit (420) per IP, and outages such as the daily downtime.

```go
limits := &esilimit.Transport{MaxWait: 5 * time.Second}
client := esi.NewClient("my-app/1.0 (me@example.com)", esi.WithHTTPClient(&http.Client{
	Timeout:   30 * time.Second,
	Transport: limits,
}))
```

A request that can't go waits up to `MaxWait`, then fails with an `*esilimit.HeldError` that has the reason and how long to wait. Without `MaxWait` it fails at once.

Run jobs under `esilimit.WithBackground(ctx)`. They are held earlier than other requests, so a job can't use up what a player waiting for a page needs. `limits.Held()` tells a job whether to start at all.

Use one `Transport` for the whole process. It doesn't share what it knows with other processes, even though they share the error limit if they have the same IP.

## Cache responses

`esicache.Transport` keeps responses until they expire, then asks ESI whether they changed. An unchanged response costs half the rate limit tokens.

```go
transport := &esicache.Transport{
	Store: esicache.NewMemory(100 << 20), // 100 MiB
	Base:  limits,                        // the cache goes in front of the limiter
}
```

To keep the cache in Postgres, Redis or on disk, implement `esicache.Store`, which has two methods, `Get` and `Set`.

Authenticated responses are stored per character and scopes, so they survive a token refresh. The cache reads the character from the token without checking the signature. If your server passes on tokens it receives from others, check them with `sso.Verify` first, or a forged token could read another character's cached data.

`esilimit` and `esicache` are plain `http.RoundTripper`s, and work with any other ESI client that accepts an `http.Client`.

## Update to a new ESI version

From a clone of this repository:

```sh
go generate
go test ./...
```

The generator asks ESI for its newest compatibility date, downloads that spec into `spec/openapi.json`, rewrites the `gen_*.go` files and prints the operations and schemas that were added, changed or removed since the spec it replaced. If the spec contains something it can't translate, it stops with an error and leaves the files alone.

To choose the date, or to regenerate from the spec already in the repository after changing the generator:

```sh
go run ./internal/esigen -date 2026-11-19
go run ./internal/esigen -offline
```

`go test -tags live -run Live ./...` calls the real ESI and SSO, without logging in, and checks that the answers are what the code expects.

Files that start with `gen_` are overwritten on every run. Everything else is written by hand.

## License

[MIT](LICENSE). ESI itself, its spec and the data it returns fall under the [EVE Developer License Agreement](https://developers.eveonline.com/license-agreement).

EVE Online is a trademark of Fenris Creations (formerly CCP Games). This project is not affiliated with Fenris Creations.
