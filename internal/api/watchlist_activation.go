package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

func watchlistConnectionScope(user *model.User, conn *model.MediaConnection) model.WatchlistScope {
	return model.WatchlistScope{UserID: user.ID, Provider: conn.ServerType, ConnectionID: conn.ID, ProfileID: model.WatchlistProfileID(conn, user), ServerURL: conn.ServerURL}
}

func (s *Server) syncConnectionWatchlist(ctx context.Context, user *model.User, conn *model.MediaConnection) (result model.WatchlistImportResult, retErr error) {
	scope := watchlistConnectionScope(user, conn)
	policy, err := s.db.WatchlistPolicy(ctx, scope)
	if err != nil {
		return result, err
	}
	rules, err := s.db.GetSyncRules(ctx, user.ID)
	if err != nil {
		return result, err
	}
	if rules.WatchlistSync != nil {
		if !*rules.WatchlistSync {
			return result, nil
		}
		trackers, err := s.db.WatchlistRouteTrackers(ctx, scope, nil)
		if err != nil {
			return result, err
		}
		policy.Enabled = true
		policy.AnimeOnly = false
		policy.Trackers = trackers
	}
	if !policy.Enabled {
		return result, nil
	}
	defer func() {
		if errors.Is(retErr, database.ErrWatchlistBusy) {
			return
		}
		cleanup, done := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer done()
		if saveErr := s.db.RecordWatchlistRun(cleanup, scope, result, retErr); saveErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("save watchlist result: %w", saveErr))
		}
	}()

	mod, ok := s.ProviderRegistry().GetLibrary(conn.ServerType)
	if !ok || !mod.Describe().Available || !mod.Describe().Capabilities.SupportsWatchlist {
		return result, fmt.Errorf("%w: source has no watchlist reader", contracts.ErrNotSupported)
	}
	token, err := crypto.Decrypt(conn.ServerToken, s.encKey)
	if err != nil || token == "" {
		return result, errors.New("could not read the connected watchlist credentials")
	}
	var lib contracts.LibraryConnection
	if conn.ServerType == "plex" {
		profile := configuredPlexUsername(conn, user)
		if profile == "" {
			return result, errors.New("select the Plex profile before synchronizing its Watchlist")
		}
		identity := s.boundPlexIdentity(ctx, token, conn, profile)
		if matches, _ := s.plexTokenMatchesProfile(ctx, token, identity); !matches {
			return result, errors.New("the Plex token does not belong to the selected profile; connect that profile's own Plex account to import its Watchlist")
		}
		lib, err = s.openPlexLibraryConn(ctx, conn, token, identity, true)
	} else {
		lib, err = mod.OpenConnection(ctx, contracts.ConnectionBinding{UserID: user.ID, ConnectionID: conn.ID, ProfileID: scope.ProfileID, ServerURL: conn.ServerURL, Token: token})
	}
	if err != nil {
		return result, err
	}
	reader, ok := lib.(contracts.WatchlistReader)
	if !ok {
		return result, fmt.Errorf("%w: declared watchlist capability has no reader", contracts.ErrNotSupported)
	}
	result, err = s.importDurableWatchlist(ctx, user, scope, reader, durableWatchlistPolicy{Trackers: policy.Trackers, AnimeOnly: policy.AnimeOnly, Revision: policy.Revision})
	return result, err
}

func mergeWatchlistResult(to *watchlistSyncResult, r model.WatchlistImportResult) {
	to.Checked += r.Checked
	to.Queued += r.Queued
	to.Skipped += r.Skipped
	to.Created += r.Created
	to.Reviews += r.Reviews
	to.HasMore = to.HasMore || r.HasMore
}

func (s *Server) syncRegisteredWatchlists(ctx context.Context, user *model.User, source, connectionID string) (watchlistSyncResult, error) {
	var result watchlistSyncResult
	if user == nil || !user.Enabled {
		return result, nil
	}
	connections, err := s.db.GetConnectionsByUserID(ctx, user.ID)
	if err != nil {
		return result, err
	}
	var failures []error
	for i := range connections {
		conn := &connections[i]
		if !conn.IsActive || source != "" && conn.ServerType != source || connectionID != "" && conn.ID != connectionID {
			continue
		}
		mod, ok := s.ProviderRegistry().GetLibrary(conn.ServerType)
		if !ok || !mod.Describe().Capabilities.SupportsWatchlist {
			continue
		}
		r, err := s.syncConnectionWatchlist(ctx, user, conn)
		mergeWatchlistResult(&result, r)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s watchlist: %w", strings.ToUpper(conn.ServerType), err))
		}
	}
	return result, errors.Join(failures...)
}
