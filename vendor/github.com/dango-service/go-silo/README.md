# go-silo

Go SDK for the native Silo `/api/v2` read API. It has no dependency on Dango,
its database, provider registry, trackers, or synchronization policies.

```go
client, err := silo.NewClient("http://silo.local:8090", apiKey,
    silo.WithProfile(profileID), silo.WithHTTPClient(httpClient))
if err != nil { return err }
libraries, err := client.Library.List(ctx)
page, err := client.Playback.CompletedProgress(ctx, libraryID, cursor, 50)
item, err := client.Catalog.Item(ctx, page.Items[0].ItemID)
```

Use a durable Silo API key (`sa_...`). Keys scoped to a profile are preferred;
an account key still needs an explicit profile for progress and catalog reads.
Profile selection remains the consuming application's responsibility. This SDK
does not store passwords, acquire sessions or silently select the first profile.

## Stable boundary

Exported Go models and methods are the consumer contract. JSON field names,
HTTP endpoints, native cursors, headers and response envelopes belong here. A
compatible upstream API change should be normalized here without changing the
consumer's source code. Breaking SDK changes require a major version. A change
in Silo's meaning, permissions or available features can still require changes
in the consumer; a wrapper cannot guarantee that every future API is equivalent.

Implemented reads: profiles, accessible libraries, completed progress, item
metadata, collections, seasons and episodes. Every operation accepts context
cancellation. Response bodies are bounded. Missing collection envelopes and
incomplete bounded lists are errors, never successful empty results. Redirects
are not followed with API credentials. There are no implicit retries or writes.

The progress API exposes the current completed state, not a complete list of
every historical viewing. `UpdatedAt` is the source progress update timestamp;
the SDK does not invent a watch date or infer rewatch counts.

## Development and integration

`go test ./...` and `go vet ./...` need only the standard library. Tests use
local HTTP fixtures and never require a production API key.

The SDK is published at `github.com/dango-service/go-silo`:

```sh
go get github.com/dango-service/go-silo@latest
```

For reproducible builds, pin a resolved commit version or an actual release tag.
Dango also carries a verified vendored snapshot so its container build does not
require a sibling checkout. Development can use a temporary modfile with a local
`replace`; never commit a developer-specific absolute path. Update the resolved
dependency version, checksums and vendored snapshot together. Updating the SDK
still requires a new consumer build even when its business logic is unchanged.

Source contract: [Silo OpenAPI v2](https://github.com/Silo-Server/silo-server/blob/main/contracts/api/v2/openapi.json)
and [native API lifecycle](https://github.com/Silo-Server/silo-server/blob/main/docs/architecture/api-contract.md).

## Services and compatibility

The client composes stateless `Accounts`, `Library`, `Playback`, `Catalog`, and
`Lists` services. Existing `Client.Profiles`, `Libraries`, `CompletedProgress`,
`Item`, `Collections`, `Seasons`, and `Episodes` methods remain supported and
delegate to the same implementations. Grouping services does not change the
meaning of existing reads.

`client.Lists.ListWatchlist(ctx, ListRequest{Limit: 100})` reads available catalog
cards. `ListWatchlistTitles` reads external titles not yet in the library. Both
preserve the opaque native cursor and require an explicit profile. Do not treat
the disappearance of a title as deletion: watched content, visibility rules and
movement between lists affect the results. The capability document is exposed
by `client.Lists.Capabilities(ctx)` without assuming that membership support
alone grants permission for every list operation.

An available card's `CatalogAddedAt` is a catalog timestamp, not proof of when it
joined the watchlist. An external title's `AddedAt` is its native membership
date. The SDK keeps this distinction rather than manufacturing a watch date.
Available cards retain optional native playback position and user state with pointer
fields, distinguishing missing evidence from explicit false or zero. These fields
do not manufacture watch dates or watchlist membership dates.
Unknown external status values are preserved for the consuming application's
policy. Movie and series TMDB namespaces remain explicit in `MediaType`.

HTTP errors expose status and an optional parsed `RetryAfter` delay; no implicit
retry or mutation is performed. Successful response bodies are decoded through
a bounded stream, including detection of bodies that exceed the 8 MiB budget.
The separate services have no dependency on Dango. Adding these SDK reads does
not activate a source watchlist import in Dango by itself.
