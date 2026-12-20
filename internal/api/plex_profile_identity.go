package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/model"
)

type plexProfileIdentity struct {
	managedID  int
	Aliases    []string
	AccountIDs []int
}

// A numeric managed-user binding is confirmed by the Plex Home switch.
func (s *Server) boundPlexIdentity(ctx context.Context, token string, conn *model.MediaConnection, name string) plexProfileIdentity {
	if id, err := strconv.Atoi(conn.RemoteUserID); err == nil && id > 0 {
		return plexProfileIdentity{AccountIDs: []int{id}, Aliases: []string{name}, managedID: id}
	}
	return s.plexProfileIdentity(ctx, token, name)
}

// plexProfileAliases resolves the Plex Home title/username pair for a selected
// profile. Plex history and webhook account titles can use the Home title,
// while Dango settings commonly store the login username.
func (s *Server) plexProfileIdentity(ctx context.Context, token, configured string) plexProfileIdentity {
	identity := plexProfileIdentity{Aliases: []string{strings.TrimSpace(configured)}}
	configured = strings.TrimSpace(configured)
	if configured == "" || strings.TrimSpace(token) == "" {
		return identity
	}

	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://plex.tv/api/v2/home/users", nil)
	if err != nil {
		return identity
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("X-Plex-Client-Identifier", "dango-sync-daemon")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return identity
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return identity
	}

	var homeData struct {
		Users []struct {
			Title    string `json:"title"`
			Username string `json:"username"`
			ID       int64  `json:"id"`
			Admin    bool   `json:"admin"`
		} `json:"users"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&homeData); err != nil {
		return identity
	}
	for _, profile := range homeData.Users {
		if !strings.EqualFold(strings.TrimSpace(profile.Username), configured) && !strings.EqualFold(strings.TrimSpace(profile.Title), configured) {
			continue
		}
		identity.Aliases = appendUniqueValues(identity.Aliases, profile.Username, profile.Title)
		if profile.ID > 0 {
			identity.AccountIDs = appendUniqueInts(identity.AccountIDs, int(profile.ID))
		}
		// Plex Server reports the home owner as accountID=1 in playback history,
		// even when Plex Home assigns that account a different cloud ID.
		if profile.Admin {
			identity.AccountIDs = appendUniqueInts(identity.AccountIDs, 1)
		}
		break
	}
	return identity
}

// plexTokenMatchesProfile verifies that Plex library metadata (viewCount and
// lastViewedAt) belongs to the profile selected for this Dango user. Plex
// returns those fields for the account represented by X-Plex-Token, so using
// them with an unrelated Home profile would leak another user's watch state.
type plexAccount struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Title    string `json:"title"`
}

func (s *Server) plexTokenAccount(ctx context.Context, token string) plexAccount {
	token = strings.TrimSpace(token)
	if token == "" {
		return plexAccount{}
	}

	client := s.httpClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://plex.tv/api/v2/user", nil)
	if err != nil {
		return plexAccount{}
	}
	req.Header.Set("X-Plex-Token", token)
	req.Header.Set("X-Plex-Client-Identifier", "dango-sync-daemon")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return plexAccount{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return plexAccount{}
	}
	var account plexAccount
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&account); err != nil {
		return plexAccount{}
	}
	return account
}

func (s *Server) plexTokenMatchesProfile(ctx context.Context, token string, profile plexProfileIdentity) (bool, string) {
	account := s.plexTokenAccount(ctx, token)
	accountName := strings.TrimSpace(account.Username)
	if accountName == "" {
		accountName = strings.TrimSpace(account.Title)
	}
	if profile.managedID > 0 {
		return account.ID == int64(profile.managedID), accountName
	}
	if account.ID > 0 && plexAccountIDMatches(int(account.ID), profile.AccountIDs) {
		return true, accountName
	}
	if plexUsernameMatches(account.Username, profile.Aliases...) || plexUsernameMatches(account.Title, profile.Aliases...) {
		return true, accountName
	}
	return false, accountName
}

func appendUniqueInts(dst []int, src ...int) []int {
	seen := make(map[int]struct{}, len(dst))
	for _, value := range dst {
		seen[value] = struct{}{}
	}
	for _, value := range src {
		if value <= 0 {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		dst = append(dst, value)
	}
	return dst
}

func plexAccountIDMatches(actual int, expected []int) bool {
	if actual <= 0 {
		return false
	}
	for _, id := range expected {
		if actual == id {
			return true
		}
	}
	return false
}

func plexStringAccountIDMatches(actual string, expected []int) bool {
	id, err := strconv.Atoi(strings.TrimSpace(actual))
	return err == nil && plexAccountIDMatches(id, expected)
}
