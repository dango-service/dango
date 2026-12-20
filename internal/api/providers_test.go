package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServer_GetProviders(t *testing.T) {
	srv, db, _, session := setupTestServer(t)
	defer db.Close()

	// 1. Unauthenticated request must return 401 Unauthorized
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/providers", nil)
	unauthRec := httptest.NewRecorder()
	srv.ServeHTTP(unauthRec, unauthReq)

	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated request, got %d: %s", unauthRec.Code, unauthRec.Body.String())
	}

	// 2. Authenticated request must return 200 with registered descriptors
	req := authenticatedRequest(http.MethodGet, "/api/v1/providers", session, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp struct {
		ContractVersion int `json:"contract_version"`
		Providers       []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
			Role        string `json:"role"`
		} `json:"providers"`
	}

	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode JSON response: %v", err)
	}

	if resp.ContractVersion != 1 {
		t.Errorf("expected contract_version=1, got %d", resp.ContractVersion)
	}

	if len(resp.Providers) == 0 {
		t.Fatalf("expected registered providers, got 0")
	}

	foundAnilist := false
	foundPlex := false
	for _, p := range resp.Providers {
		if p.ID == "anilist" {
			foundAnilist = true
		}
		if p.ID == "plex" {
			foundPlex = true
		}
	}

	if !foundAnilist {
		t.Errorf("expected anilist in registered providers list")
	}
	if !foundPlex {
		t.Errorf("expected plex in registered providers list")
	}
}
