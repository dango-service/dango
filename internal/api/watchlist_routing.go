package api

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/dango-service/dango/internal/database"
	"github.com/dango-service/dango/internal/model"
)

type routedConnection struct {
	ID                 string                 `json:"id"`
	Server             string                 `json:"server"`
	ServerURL          string                 `json:"server_url"`
	Profile            string                 `json:"profile"`
	WatchlistSupported bool                   `json:"watchlist_supported"`
	Watchlist          *model.WatchlistPolicy `json:"watchlist,omitempty"`
	WatchlistStatus    map[string]any         `json:"watchlist_status,omitempty"`
}

func (s *Server) watchlistRoutingConnections(ctx context.Context, u *model.User, conns []model.MediaConnection) ([]routedConnection, error) {
	result := []routedConnection{}
	for i := range conns {
		conn := &conns[i]
		if !conn.IsActive {
			continue
		}
		view := routedConnection{ID: conn.ID, Server: conn.ServerType, ServerURL: conn.ServerURL, Profile: conn.RemoteUsername}
		mod, ok := s.ProviderRegistry().GetLibrary(conn.ServerType)
		if ok && mod.Describe().Capabilities.SupportsWatchlist {
			view.WatchlistSupported = true
			scope := watchlistConnectionScope(u, conn)
			p, err := s.db.WatchlistPolicy(ctx, scope)
			if err != nil {
				return nil, err
			}
			view.Watchlist = &p
			view.WatchlistStatus, err = s.db.WatchlistDiagnostics(ctx, scope)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, view)
	}
	return result, nil
}

func (s *Server) validateWatchlistPolicy(ctx context.Context, u *model.User, p *model.WatchlistPolicy) error {
	conn, err := s.db.GetConnectionByID(ctx, p.ConnectionID, u.ID)
	if err != nil {
		return err
	}
	if conn == nil || !conn.IsActive {
		return errors.New("connection not found")
	}
	mod, ok := s.ProviderRegistry().GetLibrary(conn.ServerType)
	if !ok || !mod.Describe().Capabilities.SupportsWatchlist {
		return errors.New("source has no watchlist reader")
	}
	scope := watchlistConnectionScope(u, conn)
	if p.ScopeKey != "" && p.ScopeKey != database.WatchlistScopeKey(scope) {
		return errors.New("source profile or server changed; refresh before saving")
	}
	if p.Enabled && scope.ProfileID == "" {
		return errors.New("save a source profile before enabling watchlist import")
	}
	if p.Revision < 0 || len(p.Trackers) > 64 {
		return errors.New("invalid watchlist policy")
	}
	p.ScopeKey = database.WatchlistScopeKey(scope)
	p.ServerURL = scope.ServerURL
	p.ProfileID = scope.ProfileID
	names := []string{}
	seen := map[string]bool{}
	for _, name := range p.Trackers {
		mod, ok := s.ProviderRegistry().GetTracker(strings.ToLower(strings.TrimSpace(name)))
		if !ok {
			if !p.Enabled {
				continue
			}
			return errors.New("unknown watchlist tracker")
		}
		desc := mod.Describe()
		if !desc.Capabilities.SupportsWatchlist {
			if !p.Enabled {
				continue
			}
			return errors.New("tracker does not support watchlist sync")
		}
		if !seen[desc.ID] {
			names = append(names, desc.ID)
			seen[desc.ID] = true
		}
	}
	sort.Strings(names)
	p.Trackers = names
	return nil
}
