# eve-go-esi

A Go client for [ESI](https://developers.eveonline.com/docs/services/esi/overview/), the public API of EVE Online. The code is generated from CCP's OpenAPI document by a small generator that lives in this repository, so when ESI changes, one command brings the client up to date.

- One method per route, 208 of them for compatibility date 2026-11-19, with typed parameters, bodies and responses.
- No dependencies outside the standard library.
- Every request sends the `X-Compatibility-Date` the types were generated from.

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

The package doesn't do the login or refresh tokens. [golang.org/x/oauth2](https://pkg.go.dev/golang.org/x/oauth2) does both, and the scopes to ask for are constants here, such as `esi.ScopeAssetsReadAssetsV1`. If a client serves a single character, you can give it an oauth2 client through `esi.WithHTTPClient` and leave out `WithToken`.

### Paged routes

`AllPages` reads all the pages of a route that uses `X-Pages`, here ten at a time:

```go
orders, err := esi.AllPages(ctx, 10, func(ctx context.Context, page int32) ([]esi.MarketsRegionIDOrdersGetItem, *esi.Response, error) {
	return client.GetMarketsRegionIDOrders(ctx, 10000002, esi.GetMarketsRegionIDOrdersParams{Page: page})
})
```

ESI rebuilds all the pages of a list at once. If that happens halfway through a read, entries can be missing or appear twice. `AllPages` notices because the pages have different `Last-Modified` times, and reads the list again. If it happens a second time it returns `ErrMixedSnapshots`.

Routes with cursors (`before` and `after`) have no helper: pass the cursor from the last response to the next call.

### Errors, retries and rate limits

A failure status comes back as `*esi.Error`, with the status code and ESI's message:

```go
var apiErr *esi.Error
if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden {
	// this character lacks the in-game role
}
```

`esi.WithRetries(2)` makes the client repeat a GET that failed with a 500, 502, 503 or 504, or got no response. It is off by default, because ESI counts errors per IP and blocks the ones that cause too many.

The client doesn't throttle. Each call returns a `*esi.Response` with what you need to do it: `RetryAfter`, `ErrorLimitRemain`, `ErrorLimitReset`, `RateLimitGroup` and `RateLimitRemaining`.

### Caching

`Response` also has `Expires`, `ETag` and `LastModified`. A call with `esi.WithIfNoneMatch(etag)` returns `esi.ErrNotModified` when nothing changed. For a cache that needs no work in your code, put a caching `http.RoundTripper` in the client given to `esi.WithHTTPClient`.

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

`go test -tags live -run Live .` calls the real ESI on a handful of public routes and checks that the answers decode.

Files that start with `gen_` are overwritten on every run. The rest of the client (`client.go`, `response.go`, `pages.go`) is written by hand.

## License

[MIT](LICENSE). ESI itself, its spec and the data it returns fall under CCP's [EVE Developer License Agreement](https://developers.eveonline.com/license-agreement).

EVE Online is a trademark of CCP hf. This project is not affiliated with CCP.
