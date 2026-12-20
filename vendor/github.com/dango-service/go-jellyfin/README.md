# go-jellyfin

[![Go Reference](https://pkg.go.dev/badge/github.com/dango-service/go-jellyfin.svg)](https://pkg.go.dev/github.com/dango-service/go-jellyfin)
[![CI](https://github.com/dango-service/go-jellyfin/actions/workflows/ci.yml/badge.svg)](https://github.com/dango-service/go-jellyfin/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A lightweight, standalone Go client and webhook processing library for [Jellyfin Media Server](https://jellyfin.org) (`https://api.jellyfin.org`).
Designed with **zero external dependencies** (Go standard library only), direct streaming deserialization bounded by memory limits, and strict efficiency for background sync daemons like [Dango](https://github.com/dango-service/dango).

---

## Features

- **Zero External Dependencies**: Built entirely upon the Go standard library (`net/http`, `encoding/json`, `context`, `time`, `net/url`).
- **Dual Architecture**:
  - **Jellyfin Webhooks**: Real-time webhook event parser for `jellyfin-plugin-webhook` (`PlaybackStart`, `PlaybackProgress`, `PlaybackStop`, `UserDataSaved`).
  - **Official REST API**: Direct interaction with the Jellyfin OpenAPI endpoints for user accounts, library views, item metadata, and active streaming sessions.
- **Native Anime Provider IDs**: First-class helpers to resolve external IDs directly from media items: `item.ProviderIds.AniList()`, `item.ProviderIds.MAL()`, `item.ProviderIds.AniDB()`, `item.ProviderIds.TVDB()`, `item.ProviderIds.TMDB()`, and `item.ProviderIds.IMDb()`.
- **Streaming JSON**: Direct streaming decoding with `json.NewDecoder` bounded by `io.LimitReader` (10 MiB ceiling) to prevent unbounded memory growth and memory exhaustion attacks.
- **Bidirectional Watched State**: Inspect watch progress via `UserData` (`Played`, `PlayCount`, `LastPlayedDate`) and mutate watched state directly on the server (`MarkPlayed`, `MarkUnplayed`).
- **Active Sessions**: Monitor live streaming playback across all users in real time (`/Sessions`).
- **Played Items**: Query watched episodes and movies for a selected profile in pages, ordered by most recent playback (`GetPlayedItems`).
- **100% Deterministic Testing**: Complete test suite using `net/http/httptest` with zero real-network requests.

---

## Installation

```bash
go get github.com/dango-service/go-jellyfin
```

---

## Usage Examples

### 1. Client Initialization (MediaBrowser Scheme)

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/dango-service/go-jellyfin"
)

func main() {
    client := jellyfin.NewClient("http://192.168.1.50:8096", "YOUR_JELLYFIN_API_KEY",
        jellyfin.WithClientInfo("dango", "server-box", "dango-01", "1.0.0"),
    )

    // List all server users
    users, _, err := client.Users.GetUsers(context.Background())
    if err != nil {
        log.Fatalf("failed to fetch users: %v", err)
    }

    for _, u := range users {
        fmt.Printf("User: %s (ID: %s)\n", u.Name, u.ID)
    }
}
```

### 2. Inspecting Library Views & Anime Items

```go
// Fetch user library views (e.g. Anime, TV Shows, Movies)
views, _, err := client.Library.GetViews(ctx, userID)

// Query series inside an Anime library view
items, _, err := client.Library.GetItems(ctx, userID,
    jellyfin.WithParentID(views[0].ID),
    jellyfin.WithIncludeItemTypes("Series"),
    jellyfin.WithRecursive(true),
)

for _, series := range items.Items {
    fmt.Printf("[%s] AniList ID: %s, MAL ID: %s\n",
        series.Name,
        series.ProviderIds.AniList(),
        series.ProviderIds.MAL(),
    )
}
```

### 3. Querying Series Episodes

```go
// Get all episodes for a series
episodes, _, err := client.Library.GetEpisodes(ctx, seriesID, userID)
for _, ep := range episodes {
    fmt.Printf("S%02dE%02d: %s (Played: %v, Runtime: %.0fs)\n",
        ep.ParentIndexNumber, ep.IndexNumber, ep.Name,
        ep.IsPlayed(), ep.DurationSeconds(),
    )
}
```

For recent watch history, page through watched items without mixing user profiles:

```go
page, _, err := client.Library.GetPlayedItems(ctx, userID,
    jellyfin.WithStartIndex(0), jellyfin.WithLimit(100))
```

### 4. Mutating Watched State (Bidirectional Sync)

```go
// Mark episode as played
now := time.Now().UTC()
userData, _, err := client.Playback.MarkPlayed(ctx, userID, episodeID, &now)
if err != nil {
    log.Fatal(err)
}
fmt.Printf("Episode marked as watched! Play count: %d\n", userData.PlayCount)

// Or unmark as played
_, _, err = client.Playback.MarkUnplayed(ctx, userID, episodeID)
```

### 5. Active Streaming Sessions (Live Monitoring)

```go
sessions, _, err := client.Playback.GetSessions(ctx)
for _, s := range sessions {
    if s.IsPlaying() {
        fmt.Printf("User %s is watching %s on %s (Progress: %.1fs)\n",
            s.UserName, s.NowPlayingItem.Name, s.DeviceName, s.PositionSeconds(),
        )
    }
}
```

### 6. Real-Time Webhook Processing

```go
// In your HTTP server handler:
func jellyfinWebhookHandler(w http.ResponseWriter, r *http.Request) {
    payload, err := jellyfin.ParseWebhook(r)
    if err != nil {
        http.Error(w, err.Error(), http.StatusBadRequest)
        return
    }

    if payload.IsPlaybackStop() && payload.IsCompleted() {
        fmt.Printf("Scrobble completed! User: %s, Episode: %s S%02dE%02d (AniList: %s)\n",
            payload.Username,
            payload.SeriesName,
            payload.Season(),
            payload.Episode(),
            payload.ProviderIds.AniList(),
        )
    }

    w.WriteHeader(http.StatusOK)
}
```

---

## License

MIT License. See [LICENSE](LICENSE) for details.
