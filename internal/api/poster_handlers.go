package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dango-service/dango/internal/crypto"
	"github.com/dango-service/dango/internal/mappings"
	"github.com/dango-service/dango/internal/model"
)

var posterFetchQueue = make(chan struct{}, 3)

func acquirePosterFetch(ctx context.Context) error {
	select {
	case posterFetchQueue <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func releasePosterFetch() { <-posterFetchQueue }

func readPosterBody(resp *http.Response) ([]byte, string, error) {
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > MaxBodyBytes {
		return nil, "", fmt.Errorf("poster body is empty or exceeds %d bytes", MaxBodyBytes)
	}
	contentType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	supported := map[string]bool{"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true}
	if !supported[contentType] {
		return nil, "", fmt.Errorf("response is not a supported raster image")
	}
	width, height, err := posterDimensions(data, contentType)
	if err != nil {
		return nil, "", fmt.Errorf("could not inspect poster dimensions: %w", err)
	}
	if width > height {
		return nil, "", fmt.Errorf("landscape poster rejected (%dx%d)", width, height)
	}
	compressed, compressedType := compressPoster(data)
	return compressed, compressedType, nil
}

func posterDimensions(data []byte, contentType string) (int, int, error) {
	if contentType != "image/webp" {
		config, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return 0, 0, err
		}
		if config.Width <= 0 || config.Height <= 0 {
			return 0, 0, fmt.Errorf("invalid dimensions %dx%d", config.Width, config.Height)
		}
		return config.Width, config.Height, nil
	}
	return webPDimensions(data)
}

func webPDimensions(data []byte) (int, int, error) {
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, fmt.Errorf("invalid WebP container")
	}
	read24 := func(value []byte) int { return int(value[0]) | int(value[1])<<8 | int(value[2])<<16 }
	for offset := 12; offset+8 <= len(data); {
		chunkSize := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		start, end := offset+8, offset+8+chunkSize
		if chunkSize < 0 || end > len(data) {
			return 0, 0, fmt.Errorf("invalid WebP chunk size")
		}
		chunk := data[start:end]
		switch string(data[offset : offset+4]) {
		case "VP8X":
			if len(chunk) < 10 {
				return 0, 0, fmt.Errorf("truncated WebP VP8X header")
			}
			return 1 + read24(chunk[4:7]), 1 + read24(chunk[7:10]), nil
		case "VP8 ":
			if len(chunk) >= 10 && chunk[3] == 0x9d && chunk[4] == 0x01 && chunk[5] == 0x2a {
				width := int(binary.LittleEndian.Uint16(chunk[6:8]) & 0x3fff)
				height := int(binary.LittleEndian.Uint16(chunk[8:10]) & 0x3fff)
				return width, height, nil
			}
		case "VP8L":
			if len(chunk) >= 5 && chunk[0] == 0x2f {
				width := 1 + int(chunk[1]) + (int(chunk[2]&0x3f) << 8)
				height := 1 + int(chunk[2]>>6) + (int(chunk[3]) << 2) + (int(chunk[4]&0x0f) << 10)
				return width, height, nil
			}
		}
		offset = end + chunkSize%2
	}
	return 0, 0, fmt.Errorf("WebP has no recognized image header")
}

// compressPoster normalizes browser-supported raster images to a compact JPEG.
// WebP is already a compressed format and is preserved because the standard
// library cannot decode it. If a malformed/unsupported raster slips through
// MIME sniffing, keep the source bytes rather than losing the image.
func compressPoster(data []byte) ([]byte, string) {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || int64(config.Width)*int64(config.Height) > 10_000_000 {
		contentType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
		return data, contentType
	}
	decoded, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		contentType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
		return data, contentType
	}
	bounds := decoded.Bounds()
	canvas := image.NewRGBA(bounds)
	draw.Draw(canvas, bounds, image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(canvas, bounds, decoded, bounds.Min, draw.Over)
	var output bytes.Buffer
	if err := jpeg.Encode(&output, canvas, &jpeg.Options{Quality: 78}); err != nil || output.Len() == 0 || output.Len() >= len(data) {
		contentType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
		return data, contentType
	}
	return output.Bytes(), "image/jpeg"
}

func serveCachedPoster(w http.ResponseWriter, r *http.Request, path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	contentType := "image/jpeg"
	if raw, err := os.ReadFile(path + ".mime"); err == nil {
		if parsed, _, parseErr := mime.ParseMediaType(string(raw)); parseErr == nil && strings.HasPrefix(parsed, "image/") {
			contentType = parsed
		}
	} else {
		contentType, _, _ = mime.ParseMediaType(http.DetectContentType(data))
	}
	width, height, dimensionErr := posterDimensions(data, contentType)
	if dimensionErr != nil || width > height {
		_ = os.Remove(path)
		_ = os.Remove(path + ".mime")
		return false
	}
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Header().Set("Content-Type", contentType)
	if time.Since(fi.ModTime()) > 24*time.Hour {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
	http.ServeContent(w, r, filepath.Base(path), fi.ModTime(), bytes.NewReader(data))
	return true
}

func persistPoster(path, contentType string, data []byte) {
	tmp, err := os.CreateTemp(filepath.Dir(path), "poster-*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
		return
	}
	_ = os.WriteFile(path+".mime", []byte(contentType), 0644)
}

func (s *Server) getPosterImage(ctx context.Context, key string) ([]byte, string, error) {
	if cc := s.CatalogCache(); cc != nil {
		data, contentType, err := cc.GetPosterImage(ctx, key)
		if err != nil {
			return nil, "", err
		}
		if len(data) > 0 {
			return data, contentType, nil
		}
	}
	if s.db != nil {
		return s.db.GetPosterImage(ctx, key)
	}
	return nil, "", nil
}

func (s *Server) putPosterImage(ctx context.Context, key, contentType string, data []byte) error {
	if cc := s.CatalogCache(); cc != nil {
		return cc.PutPosterImage(ctx, key, contentType, data)
	}
	if s.db != nil {
		return s.db.PutPosterImage(ctx, key, contentType, data)
	}
	return nil
}

func (s *Server) prunePosterImages(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	if cc := s.CatalogCache(); cc != nil {
		n, err := cc.PrunePosterImages(ctx, before)
		if err != nil {
			return 0, err
		}
		total += n
	}
	if s.db != nil {
		n, err := s.db.PrunePosterImages(ctx, before)
		if err != nil && total == 0 {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func (s *Server) deletePosterImages(ctx context.Context) (int64, error) {
	var total int64
	if cc := s.CatalogCache(); cc != nil {
		n, err := cc.DeletePosterImages(ctx)
		if err != nil {
			return 0, err
		}
		total += n
	}
	if s.db != nil {
		n, err := s.db.DeletePosterImages(ctx)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (s *Server) serveStoredPoster(w http.ResponseWriter, r *http.Request, key string) bool {
	data, contentType, err := s.getPosterImage(r.Context(), key)
	if err != nil || len(data) == 0 {
		return false
	}
	width, height, err := posterDimensions(data, contentType)
	if err != nil || width > height {
		return false
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, key, time.Time{}, bytes.NewReader(data))
	return true
}

func (s *Server) importLegacyPoster(ctx context.Context, key, path string) bool {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return false
	}
	contentType, _, _ := mime.ParseMediaType(http.DetectContentType(data))
	width, height, err := posterDimensions(data, contentType)
	if err != nil || width > height {
		return false
	}
	return s.putPosterImage(ctx, key, contentType, data) == nil
}

func (s *Server) posterCacheRetentionDays(ctx context.Context) int {
	if s != nil && s.db != nil {
		if raw, err := s.db.GetSetting(ctx, "poster_cache_retention_days"); err == nil && raw != "" {
			if days, parseErr := strconv.Atoi(raw); parseErr == nil && days >= 1 && days <= 3650 {
				return days
			}
		}
	}
	return 90
}

func (s *Server) prunePosterCacheIfDue(ctx context.Context, cacheDir string) {
	now := time.Now().Unix()
	last := s.posterCacheCleanupAt.Load()
	if now-last < int64((6*time.Hour).Seconds()) || !s.posterCacheCleanupAt.CompareAndSwap(last, now) {
		return
	}
	retention := time.Duration(s.posterCacheRetentionDays(ctx)) * 24 * time.Hour
	if deleted, err := s.prunePosterImages(ctx, time.Now().Add(-retention)); err != nil {
		s.Log("WARN", fmt.Sprintf("Poster DB cleanup failed: %v", err))
	} else if deleted > 0 {
		s.Log("INFO", fmt.Sprintf("Removed %d unused poster images from the database", deleted))
	}
	deleted := evictExpiredPosterCache(cacheDir, time.Now().Add(-retention))
	if deleted > 0 {
		s.Log("INFO", fmt.Sprintf("Removed %d poster cache files unused for %d days", deleted, int(retention.Hours()/24)))
	}
}

func evictExpiredPosterCache(cacheDir string, olderThan time.Time) int {
	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return 0
	}
	deleted := 0
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(cacheDir, entry.Name())
		info, err := entry.Info()
		if err != nil || info.ModTime().After(olderThan) {
			continue
		}
		if strings.HasSuffix(strings.ToLower(entry.Name()), ".mime") {
			basePath := strings.TrimSuffix(path, ".mime")
			if _, statErr := os.Stat(basePath); os.IsNotExist(statErr) {
				_ = os.Remove(path)
			}
			continue
		}
		if os.Remove(path) == nil {
			deleted++
		}
		_ = os.Remove(path + ".mime")
	}
	return deleted
}

// plexThumbURL resolves Plex's relative thumb paths only when the saved server
// URL is a valid absolute HTTP(S) origin. This prevents requests such as
// GET /library/metadata/... from being sent without a scheme/host.
func plexThumbURL(serverURL, thumbPath, token string) (string, error) {
	base, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return "", fmt.Errorf("invalid Plex server URL %q", serverURL)
	}
	if token == "" {
		return "", fmt.Errorf("Plex token is empty")
	}
	thumb, err := url.Parse(strings.TrimSpace(thumbPath))
	if err != nil || thumb.IsAbs() || thumb.Host != "" {
		return "", fmt.Errorf("invalid relative Plex thumb path %q", thumbPath)
	}
	resolved := base.ResolveReference(thumb)
	query := resolved.Query()
	query.Set("X-Plex-Token", token)
	resolved.RawQuery = query.Encode()
	return resolved.String(), nil
}

func isAbsoluteHTTPURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != ""
}

const fallbackPosterSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 300" width="200" height="300">
  <rect width="100%" height="100%" fill="#16181d"/>
  <rect x="25" y="40" width="150" height="220" rx="8" fill="#1f232b" stroke="#2d3340" stroke-width="2"/>
  <path d="M75 120 L125 150 L75 180 Z" fill="#6366f1"/>
  <text x="100" y="225" font-family="sans-serif" font-size="12" fill="#8892b0" text-anchor="middle">No Poster</text>
</svg>`

func writePosterFallback(w http.ResponseWriter, cacheControl string) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", cacheControl)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fallbackPosterSVG))
}

// handlePosterProxy proxies and locally caches anime / media cover posters.
func (s *Server) handlePosterProxy(w http.ResponseWriter, r *http.Request) {
	tracker := strings.ToLower(strings.TrimSpace(r.PathValue("tracker")))
	id := strings.TrimSpace(r.PathValue("id"))

	if tracker == "" || id == "" || strings.Contains(id, "..") || strings.Contains(id, "/") || strings.Contains(id, "\\") {
		writeError(w, http.StatusBadRequest, "Invalid poster tracker or identifier")
		return
	}
	if tracker == "kitsu" {
		writeError(w, http.StatusNotFound, "Poster tracker not supported")
		return
	}

	dataDir := s.cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	cacheDir := filepath.Join(dataDir, "cache", "posters")
	_ = os.MkdirAll(cacheDir, 0755)
	s.prunePosterCacheIfDue(r.Context(), cacheDir)

	mediaType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	if mediaType == "" {
		mediaType = "anime"
	}
	cacheFileName := fmt.Sprintf("%s_%s.jpg", tracker, id)
	if tracker == "anilist" {
		// The previous cache stored img.anili.st promotional composites. Keep
		// AniList's raw coverImage under a new key so those files are bypassed.
		cacheFileName = fmt.Sprintf("anilist_cover_%s.jpg", id)
	}
	if tracker == "tmdb" {
		cacheFileName = fmt.Sprintf("tmdb_%s_%s.jpg", mediaType, id)
	}
	if (tracker == "tvdb" || tracker == "tmdb" || tracker == "imdb" || id == "0" || id == "search") && strings.TrimSpace(r.URL.Query().Get("title")) != "" {
		titleHash := sha256.Sum256([]byte(mediaType + "|" + strings.ToLower(strings.TrimSpace(r.URL.Query().Get("title")))))
		cacheFileName = fmt.Sprintf("%s_%s_%s.jpg", tracker, id, hex.EncodeToString(titleHash[:8]))
	}
	cacheFilePath := filepath.Join(cacheDir, cacheFileName)

	if s.serveStoredPoster(w, r, cacheFileName) {
		return
	}
	if s.importLegacyPoster(r.Context(), cacheFileName, cacheFilePath) && s.serveStoredPoster(w, r, cacheFileName) {
		return
	}
	if err := acquirePosterFetch(r.Context()); err != nil {
		writePosterFallback(w, "no-cache, no-store, must-revalidate")
		return
	}
	defer releasePosterFetch()
	if s.serveStoredPoster(w, r, cacheFileName) {
		return
	}

	// 2. Resolve origin CDN URL for the requested tracker
	var remoteURL string
	titleQuery := strings.TrimSpace(r.URL.Query().Get("title"))
	switch tracker {
	case "anilist":
		if u, err := s.db.GetPosterURLByTrackerID(r.Context(), "anilist", id); err == nil && u != "" {
			remoteURL = u
		}
		if isAniListPromotionalURL(remoteURL) {
			remoteURL = ""
		}
	case "mal", "myanimelist":
		if u, err := s.db.GetPosterURLByTrackerID(r.Context(), "mal", id); err == nil && u != "" {
			remoteURL = u
		}
	case "trakt":
		if u, err := s.db.GetPosterURLByTrackerID(r.Context(), "trakt", id); err == nil && u != "" {
			remoteURL = u
		}
	case "simkl":
		if u, err := s.db.GetPosterURLByTrackerID(r.Context(), "simkl", id); err == nil && u != "" {
			remoteURL = u
		}
	case "tvdb", "tmdb", "imdb":
		if u, err := s.db.GetPosterURLByTrackerID(r.Context(), tracker, id); err == nil && u != "" {
			remoteURL = u
		}
	}
	if remoteURL == "" && titleQuery != "" {
		if u, err := s.db.GetPosterURLByTitle(r.Context(), titleQuery); err == nil && u != "" {
			remoteURL = u
		}
	}
	userID := ""
	if u := UserFromContext(r.Context()); u != nil {
		userID = u.ID
	}
	if strings.HasPrefix(remoteURL, "/api/v2/artwork/") {
		if resolved := s.resolveSiloRelativePosterURL(r.Context(), userID, remoteURL); resolved != "" {
			remoteURL = resolved
		}
	}

	// Ignore stale or relative poster URLs from older database rows so the
	// mapping/title fallbacks can resolve a usable absolute image source.
	if !isAbsoluteHTTPURL(remoteURL) {
		remoteURL = ""
	}
	if isAniListPromotionalURL(remoteURL) {
		remoteURL = ""
	}
	// Fallback to active Plex connection metadata thumb if numeric ratingKey or TVDB id
	if remoteURL == "" && (tracker == "tvdb" || tracker == "plex") && id != "" && id != "0" {
		var conns []model.MediaConnection
		if u := UserFromContext(r.Context()); u != nil {
			conns, _ = s.db.GetConnectionsByUserID(r.Context(), u.ID)
		}
		for _, conn := range conns {
			if conn.ServerType == "plex" && conn.ServerURL != "" && conn.ServerToken != "" {
				decToken, decErr := crypto.Decrypt(conn.ServerToken, s.encKey)
				if decErr == nil && decToken != "" {
					thumbURL, urlErr := plexThumbURL(conn.ServerURL, "/library/metadata/"+url.PathEscape(id)+"/thumb", decToken)
					if urlErr != nil {
						continue
					}
					req, reqErr := http.NewRequestWithContext(r.Context(), http.MethodHead, thumbURL, nil)
					if reqErr == nil {
						client := s.httpClient
						if client == nil {
							client = http.DefaultClient
						}
						if resp, err := client.Do(req); err == nil && resp.StatusCode == http.StatusOK {
							_ = resp.Body.Close()
							remoteURL = thumbURL
							break
						}
					}
				}
			}
		}
	}

	client := s.httpClient
	if client == nil {
		client = http.DefaultClient
	}
	initial := make([]posterSource, 0, 2)
	if remoteURL != "" {
		initial = append(initial, posterSource{URL: remoteURL, Provider: strings.ToUpper(tracker)})
	}
	title := titleQuery
	ids := posterIDs{}
	switch tracker {
	case "tvdb":
		ids.TVDB = id
	case "tmdb":
		ids.TMDB = id
	case "imdb":
		ids.IMDb = id
	case "anilist":
		ids.AniList, _ = strconv.Atoi(id)
	case "mal", "myanimelist":
		ids.MAL, _ = strconv.Atoi(id)
	}
	if !model.IsReadingMediaType(mediaType) && userID != "" && !(strings.EqualFold(mediaType, "anime") && (ids.AniList > 0 || ids.MAL > 0)) {
		initial = append(initial, s.jellyfinPosterSources(r.Context(), userID, ids, nil)...)
	}
	if s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		var mapped *mappings.Entry
		if model.IsReadingMediaType(mediaType) {
			switch {
			case ids.AniList > 0:
				mapped = s.mappingsSvc.FindByAniListForType(ids.AniList, mediaType)
			case ids.MAL > 0:
				mapped = s.mappingsSvc.FindByMALForType(ids.MAL, mediaType)
			}
		} else {
			switch {
			case tracker == "tvdb":
				mapped = s.findPosterMapping(id, title)
			case tracker == "tmdb" && id != "" && id != "0":
				mapped = s.mappingsSvc.FindByTMDB(id)
			case tracker == "imdb" && id != "":
				mapped = s.mappingsSvc.FindByIMDb(id)
			case ids.AniList > 0:
				mapped = s.mappingsSvc.FindByAniList(ids.AniList)
			case ids.MAL > 0:
				mapped = s.mappingsSvc.FindByMAL(ids.MAL)
			case title != "":
				mapped = s.findPosterMapping("", title)
			}
		}
		if mapped != nil {
			if ids.AniList == 0 {
				ids.AniList = mapped.AniListID
			}
			if ids.MAL == 0 {
				ids.MAL = mapped.MALID
			}
		}
	}
	data, contentType, provider, err := s.resolvePosterImage(r.Context(), client, initial, ids, []string{title}, mediaType, userID)
	if err != nil {
		s.Log("WARN", fmt.Sprintf("Poster fallback failed for %s:%s (%q): %v", tracker, id, title, err))
		writePosterFallback(w, "no-cache, no-store, must-revalidate")
		return
	}
	if err := s.putPosterImage(r.Context(), cacheFileName, contentType, data); err != nil {
		s.Log("WARN", fmt.Sprintf("Poster DB cache save failed: %v", err))
	}
	s.Log("DEBUG", fmt.Sprintf("Poster for %s:%s resolved through %s", tracker, id, provider))

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) findPosterMapping(tvdbID, title string) *mappings.Entry {
	if s.mappingsSvc == nil || !s.mappingsSvc.IsLoaded() {
		return nil
	}
	if tvdbID != "" && tvdbID != "0" && tvdbID != "search" {
		if mapped := s.mappingsSvc.FindByTVDB(tvdbID); mapped != nil {
			return mapped
		}
	}
	if strings.TrimSpace(title) != "" {
		return s.mappingsSvc.FindByTitle(strings.TrimSpace(title))
	}
	return nil
}

// handleMediaPosterProxy resolves and caches poster images for any library_entries item.
func (s *Server) handleMediaPosterProxy(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" || strings.Contains(id, "..") || strings.Contains(id, "/") || strings.Contains(id, "\\") {
		writeError(w, http.StatusBadRequest, "Invalid media identifier")
		return
	}

	dataDir := s.cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	cacheDir := filepath.Join(dataDir, "cache", "posters")
	_ = os.MkdirAll(cacheDir, 0755)
	s.prunePosterCacheIfDue(r.Context(), cacheDir)
	entry, err := s.db.GetLibraryEntryByIDOnly(r.Context(), id)
	if err != nil || entry == nil {
		s.Log("WARN", fmt.Sprintf("Media poster fallback: library entry %q was not found", id))
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fallbackPosterSVG))
		return
	}
	if viewer := UserFromContext(r.Context()); viewer != nil && viewer.Role != "admin" && viewer.ID != entry.UserID {
		writeError(w, http.StatusNotFound, "Library entry not found")
		return
	}

	// Resolve the season-specific catalog identity before checking disk cache.
	// A library row can keep the same ID while its current anime season changes.
	if entry.MediaType == "anime" && s.mappingsSvc != nil && s.mappingsSvc.IsLoaded() {
		var mapped *mappings.Entry
		if entry.TVDBID != nil && *entry.TVDBID != "" {
			mapped = s.mappingsSvc.FindByTVDB(*entry.TVDBID)
		}
		if mapped == nil && entry.TMDBID != nil && *entry.TMDBID != "" {
			mapped = s.mappingsSvc.FindByTMDB(*entry.TMDBID)
		}
		if mapped == nil && entry.IMDBID != nil && *entry.IMDBID != "" {
			mapped = s.mappingsSvc.FindByIMDb(*entry.IMDBID)
		}
		if mapped == nil && entry.Title != "" {
			mapped = s.mappingsSvc.FindByTitleForType(entry.Title, entry.MediaType)
		}
		if mapped != nil {
			if (entry.AniListID == nil || *entry.AniListID == 0) && mapped.AniListID > 0 {
				entry.AniListID = &mapped.AniListID
			}
			if (entry.MALID == nil || *entry.MALID == 0) && mapped.MALID > 0 {
				entry.MALID = &mapped.MALID
			}
		}
	}

	posterIdentity := posterCacheIdentity(entry)
	posterIdentityHash := sha256.Sum256([]byte(posterIdentity))
	cacheFileName := fmt.Sprintf("media_%s_%s.jpg", id, hex.EncodeToString(posterIdentityHash[:8]))
	cacheFilePath := filepath.Join(cacheDir, cacheFileName)
	if s.serveStoredPoster(w, r, cacheFileName) {
		return
	}
	if s.importLegacyPoster(r.Context(), cacheFileName, cacheFilePath) && s.serveStoredPoster(w, r, cacheFileName) {
		return
	}
	legacyIdentity := strings.Join([]string{
		"poster-policy-v3", entry.MediaType, entry.PosterURL,
		fmt.Sprint(intPointerValue(entry.AniListID)), fmt.Sprint(intPointerValue(entry.MALID)),
		stringPointerValue(entry.TVDBID), stringPointerValue(entry.TMDBID),
	}, "|")
	legacyHash := sha256.Sum256([]byte(legacyIdentity))
	legacyPath := filepath.Join(cacheDir, fmt.Sprintf("media_%s_%s.jpg", id, hex.EncodeToString(legacyHash[:8])))
	if entry.MediaType == "anime" && s.importLegacyPoster(r.Context(), cacheFileName, legacyPath) && s.serveStoredPoster(w, r, cacheFileName) {
		return
	}
	if err := acquirePosterFetch(r.Context()); err != nil {
		writePosterFallback(w, "no-cache, no-store, must-revalidate")
		return
	}
	defer releasePosterFetch()
	if s.serveStoredPoster(w, r, cacheFileName) {
		return
	}

	client := s.httpClient
	if client == nil {
		client = http.DefaultClient
	}

	var remoteURL string

	preferCatalogAnimePoster := strings.EqualFold(entry.MediaType, "anime") &&
		(intPointerValue(entry.AniListID) > 0 || intPointerValue(entry.MALID) > 0)

	// A. If entry already has a direct HTTP/HTTPS poster URL
	if !preferCatalogAnimePoster && !model.IsReadingMediaType(entry.MediaType) && entry.PosterURL != "" && (strings.HasPrefix(entry.PosterURL, "http://") || strings.HasPrefix(entry.PosterURL, "https://")) {
		remoteURL = entry.PosterURL
	}

	// Resolve a saved Plex thumb path directly before trying catalog providers.
	if !isAbsoluteHTTPURL(remoteURL) {
		remoteURL = ""
	}
	if isAniListPromotionalURL(remoteURL) {
		remoteURL = ""
	}
	if remoteURL == "" && !preferCatalogAnimePoster && !model.IsReadingMediaType(entry.MediaType) {
		conns, _ := s.db.GetConnectionsByUserID(r.Context(), entry.UserID)
		var plexConn *model.MediaConnection
		for i := range conns {
			if conns[i].IsActive && conns[i].ServerType == "plex" {
				plexConn = &conns[i]
				break
			}
		}
		if plexConn != nil {
			rawToken, _ := crypto.Decrypt(plexConn.ServerToken, s.encKey)
			if rawToken != "" && plexConn.ServerURL != "" {
				if entry.PosterURL != "" && strings.HasPrefix(entry.PosterURL, "/") {
					remoteURL, _ = plexThumbURL(plexConn.ServerURL, entry.PosterURL, rawToken)
				}
			}
		}
	}

	initial := make([]posterSource, 0, 1)
	if isAbsoluteHTTPURL(remoteURL) {
		initial = append(initial, posterSource{URL: remoteURL, Provider: "saved poster"})
	}
	if !preferCatalogAnimePoster && !model.IsReadingMediaType(entry.MediaType) {
		if siloURL := s.freshSiloPosterURL(r.Context(), entry); siloURL != "" {
			initial = append([]posterSource{{URL: siloURL, Provider: "Silo"}}, initial...)
		} else if strings.HasPrefix(entry.PosterURL, "/api/v2/artwork/") {
			if relURL := s.resolveSiloRelativePosterURL(r.Context(), entry.UserID, entry.PosterURL); relURL != "" {
				initial = append([]posterSource{{URL: relURL, Provider: "Silo"}}, initial...)
			}
		}
	}
	ids := posterIDs{TVDB: stringPointerValue(entry.TVDBID), IMDb: stringPointerValue(entry.IMDBID), TMDB: stringPointerValue(entry.TMDBID)}
	if entry.AniListID != nil {
		ids.AniList = *entry.AniListID
	}
	if entry.MALID != nil {
		ids.MAL = *entry.MALID
	}
	if !preferCatalogAnimePoster && !model.IsReadingMediaType(entry.MediaType) {
		initial = append(initial, s.jellyfinPosterSources(r.Context(), entry.UserID, ids, entry)...)
	}
	titles := []string{entry.Title, entry.OriginalTitle}
	if model.IsReadingMediaType(entry.MediaType) && (ids.AniList > 0 || ids.MAL > 0) {
		titles = nil
	}
	data, contentType, provider, err := s.resolvePosterImage(r.Context(), client, initial, ids, titles, entry.MediaType, entry.UserID)
	if err != nil {
		s.Log("WARN", fmt.Sprintf("Media poster fallback failed for %q (media id %s): %v", entry.Title, id, err))
		writePosterFallback(w, "private, max-age=60")
		return
	}
	if err := s.putPosterImage(r.Context(), cacheFileName, contentType, data); err != nil {
		s.Log("WARN", fmt.Sprintf("Poster DB cache save failed: %v", err))
	}
	s.Log("DEBUG", fmt.Sprintf("Media poster %q resolved through %s", entry.Title, provider))

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// freshSiloPosterURL refreshes short-lived artwork links from the bound source.
func (s *Server) freshSiloPosterURL(ctx context.Context, entry *model.LibraryEntry) string {
	if entry == nil || entry.UserID == "" {
		return ""
	}
	ids := []string{}
	for _, candidate := range []struct {
		provider string
		value    *string
	}{{"tvdb", entry.TVDBID}, {"tmdb", entry.TMDBID}, {"imdb", entry.IMDBID}} {
		if candidate.value != nil && *candidate.value != "" {
			ids = append(ids, candidate.provider+":"+*candidate.value)
		}
	}
	for _, id := range ids {
		key, err := s.db.SiloPosterSource(ctx, entry.UserID, id)
		if err != nil || key == "" {
			continue
		}
		parts := strings.SplitN(key, ":", 5)
		if len(parts) != 5 {
			continue
		}
		profile, err := url.QueryUnescape(parts[2])
		if err != nil {
			continue
		}
		sourceID, err := url.QueryUnescape(parts[4])
		if err != nil || sourceID == "" {
			continue
		}
		conn, err := s.db.GetConnectionByID(ctx, parts[1], entry.UserID)
		if err != nil || conn == nil || !conn.IsActive || conn.ServerType != "silo" || conn.RemoteUserID != profile {
			continue
		}
		client, err := s.siloClient(conn)
		if err != nil {
			continue
		}
		item, err := client.Catalog.Item(ctx, sourceID)
		if err != nil || item == nil {
			continue
		}
		if item.Type == "episode" && item.SeriesID != "" {
			item, err = client.Catalog.Item(ctx, item.SeriesID)
			if err != nil || item == nil || item.Type != "series" {
				continue
			}
		}
		if (strings.HasPrefix(id, "tvdb:") && item.TVDB != strings.TrimPrefix(id, "tvdb:")) ||
			(strings.HasPrefix(id, "tmdb:") && item.TMDB != strings.TrimPrefix(id, "tmdb:")) ||
			(strings.HasPrefix(id, "imdb:") && item.IMDB != strings.TrimPrefix(id, "imdb:")) {
			continue
		}
		poster, err := url.Parse(item.Poster)
		if err != nil {
			continue
		}
		if poster.IsAbs() && isAbsoluteHTTPURL(item.Poster) {
			return item.Poster
		}
		if poster.Host != "" || !strings.HasPrefix(poster.Path, "/api/v2/artwork/") {
			continue
		}
		base, err := url.Parse(conn.ServerURL)
		if err != nil || !isAbsoluteHTTPURL(conn.ServerURL) {
			continue
		}
		return base.ResolveReference(poster).String()
	}
	return ""
}

func (s *Server) resolveSiloRelativePosterURL(ctx context.Context, userID, rawPath string) string {
	poster, err := url.Parse(strings.TrimSpace(rawPath))
	if err != nil || poster.Host != "" || !strings.HasPrefix(poster.Path, "/api/v2/artwork/") {
		return ""
	}
	if s == nil || s.db == nil {
		return ""
	}
	var conns []model.MediaConnection
	if userID != "" {
		conns, _ = s.db.GetConnectionsByUserID(ctx, userID)
	}
	for _, conn := range conns {
		if !conn.IsActive || conn.ServerType != "silo" || !isAbsoluteHTTPURL(conn.ServerURL) {
			continue
		}
		if base, err := url.Parse(conn.ServerURL); err == nil {
			return base.ResolveReference(poster).String()
		}
	}
	return ""
}

func intPointerValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func stringPointerValue(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// posterCacheIdentity changes only when the preferred image source changes.
// Titles and other metadata can be refreshed without invalidating a cover.
func posterCacheIdentity(entry *model.LibraryEntry) string {
	if model.IsReadingMediaType(entry.MediaType) {
		return fmt.Sprintf("poster-policy-v6|%s|anilist:%d|mal:%d", strings.ToLower(entry.MediaType), intPointerValue(entry.AniListID), intPointerValue(entry.MALID))
	}
	if entry.MediaType == "show" || entry.MediaType == "series" {
		return strings.Join([]string{"series-poster-v1", stringPointerValue(entry.TVDBID), stringPointerValue(entry.IMDBID), stringPointerValue(entry.TMDBID), entry.PosterURL}, "|")
	}
	parts := []string{"poster-policy-v5", strings.ToLower(entry.MediaType)}
	switch {
	case !strings.EqualFold(entry.MediaType, "anime") && isAbsoluteHTTPURL(entry.PosterURL) && !isAniListPromotionalURL(entry.PosterURL):
		parts = append(parts, "url", entry.PosterURL)
	case intPointerValue(entry.AniListID) > 0:
		parts = append(parts, "anilist", strconv.Itoa(*entry.AniListID))
	case intPointerValue(entry.MALID) > 0:
		parts = append(parts, "mal", strconv.Itoa(*entry.MALID))
	case isAbsoluteHTTPURL(entry.PosterURL):
		parts = append(parts, "url", entry.PosterURL)
	case stringPointerValue(entry.TVDBID) != "":
		parts = append(parts, "tvdb", stringPointerValue(entry.TVDBID), strings.ToLower(strings.TrimSpace(entry.Title)))
	case stringPointerValue(entry.TMDBID) != "":
		parts = append(parts, "tmdb", stringPointerValue(entry.TMDBID), strings.ToLower(strings.TrimSpace(entry.Title)))
	default:
		parts = append(parts, "title", strings.ToLower(strings.TrimSpace(entry.Title)))
	}
	return strings.Join(parts, "|")
}

// handleCoverProxy serves cached covers by sha256 hash or filename.
func (s *Server) handleCoverProxy(w http.ResponseWriter, r *http.Request) {
	hash := strings.TrimSpace(r.PathValue("hash"))
	if hash == "" || strings.Contains(hash, "..") || strings.Contains(hash, "/") || strings.Contains(hash, "\\") {
		writeError(w, http.StatusBadRequest, "Invalid cover hash")
		return
	}

	dataDir := s.cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	cacheDir := filepath.Join(dataDir, "cache", "posters")
	s.prunePosterCacheIfDue(r.Context(), cacheDir)
	targetFile := filepath.Join(cacheDir, hash)
	if fi, err := os.Stat(targetFile); err == nil && !fi.IsDir() {
		if time.Since(fi.ModTime()) > 24*time.Hour {
			now := time.Now()
			_ = os.Chtimes(targetFile, now, now)
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		http.ServeFile(w, r, targetFile)
		return
	}

	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(fallbackPosterSVG))
}

// handlePosterCachePurge clears all locally cached poster images from disk.
func (s *Server) handlePosterCachePurge(w http.ResponseWriter, r *http.Request) {
	u := UserFromContext(r.Context())
	if u == nil || u.Role != "admin" {
		writeError(w, http.StatusForbidden, "Admin role required")
		return
	}

	dataDir := s.cfg.DataDir
	if dataDir == "" {
		dataDir = "./data"
	}
	cacheDir := filepath.Join(dataDir, "cache", "posters")
	dbDeleted, dbErr := s.deletePosterImages(r.Context())
	if dbErr != nil {
		writeError(w, http.StatusInternalServerError, "Failed to clear database poster cache")
		return
	}
	entries, err := os.ReadDir(cacheDir)
	if err != nil && !os.IsNotExist(err) {
		writeError(w, http.StatusInternalServerError, "Failed to read cache directory")
		return
	}

	var deletedFiles int
	var freedBytes int64

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if info, err := entry.Info(); err == nil {
			freedBytes += info.Size()
		}
		filePath := filepath.Join(cacheDir, entry.Name())
		if err := os.Remove(filePath); err == nil {
			deletedFiles++
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":                  "ok",
		"database_images_deleted": dbDeleted,
		"deleted_files":           deletedFiles,
		"freed_bytes":             freedBytes,
		"message":                 "Poster cache cleared successfully",
	})
}

// evictPosterCacheLRU cleans up least recently used poster files when quota is exceeded.
func evictPosterCacheLRU(cacheDir string, maxBytes int64) {
	if maxBytes <= 0 {
		maxBytes = 500 * 1024 * 1024 // 500 MB default
	}

	entries, err := os.ReadDir(cacheDir)
	if err != nil {
		return
	}

	type fileMeta struct {
		path    string
		size    int64
		modTime time.Time
	}

	var totalSize int64
	files := make([]fileMeta, 0, len(entries))

	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(strings.ToLower(entry.Name()), ".mime") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		size := info.Size()
		mimeInfo, mimeErr := os.Stat(filepath.Join(cacheDir, entry.Name()+".mime"))
		if mimeErr == nil {
			size += mimeInfo.Size()
		}
		totalSize += size
		files = append(files, fileMeta{
			path:    filepath.Join(cacheDir, entry.Name()),
			size:    size,
			modTime: info.ModTime(),
		})
	}

	if totalSize <= maxBytes {
		return
	}

	// Sort oldest first
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})

	targetSize := int64(float64(maxBytes) * 0.8) // Evict down to 80% of limit
	for _, f := range files {
		if totalSize <= targetSize {
			break
		}
		if err := os.Remove(f.path); err == nil {
			totalSize -= f.size
			_ = os.Remove(f.path + ".mime")
		}
	}
}
