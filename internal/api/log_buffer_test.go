package api

import (
	"fmt"
	"sync"
	"testing"
)

func TestLogBuffer_DualBufferIsolation(t *testing.T) {
	// Capacity of 5 for both operational and debug
	buf := NewLogBuffer(5)

	// 1. Add 3 operational logs
	buf.Add("INFO", "CORE", "Server startup")
	buf.Add("SYNC", "OUTBOX", "Scrobbled episode 1")
	buf.Add("WARN", "MAP", "Unmapped anime ID")

	// 2. Flood with 20 DEBUG background polling logs
	for i := 0; i < 20; i++ {
		buf.Add("DEBUG", "POLL", fmt.Sprintf("Periodic poll tick %d: 0 sessions", i))
	}

	// 3. Verify operational buffer STILL contains all 3 original operational logs!
	// (Debug flood must NOT push out operational events)
	operational := buf.GetFiltered("INFO", "")
	if len(operational) != 1 || operational[0].Msg != "Server startup" {
		t.Fatalf("expected 1 INFO log preserved, got %v", operational)
	}

	syncLogs := buf.GetFiltered("SYNC", "")
	if len(syncLogs) != 1 || syncLogs[0].Msg != "Scrobbled episode 1" {
		t.Fatalf("expected 1 SYNC log preserved, got %v", syncLogs)
	}

	warnLogs := buf.GetFiltered("WARN", "")
	if len(warnLogs) != 1 || warnLogs[0].Msg != "Unmapped anime ID" {
		t.Fatalf("expected 1 WARN log preserved, got %v", warnLogs)
	}

	// 4. Verify debug buffer holds only up to maxSize (5)
	debugLogs := buf.GetFiltered("DEBUG", "")
	if len(debugLogs) != 5 {
		t.Fatalf("expected 5 DEBUG logs (bounded by maxSize), got %d", len(debugLogs))
	}
	if debugLogs[4].Msg != "Periodic poll tick 19: 0 sessions" {
		t.Fatalf("expected newest debug log, got %s", debugLogs[4].Msg)
	}
}

func TestLogBuffer_InferModule(t *testing.T) {
	cases := []struct {
		input       string
		expectedMod string
		expectedMsg string
	}{
		{"[AUTH] User member logged in", "AUTH", "User member logged in"},
		{"[OUTBOX] Scrobbled S01E05 -> Trakt", "OUTBOX", "Scrobbled S01E05 -> Trakt"},
		{"Poll scan checking server: 0 active sessions", "POLL", "Poll scan checking server: 0 active sessions"},
		{"Full scan completed on Tower: 3 libraries", "SCAN", "Full scan completed on Tower: 3 libraries"},
		{"Plex webhook received: event=media.scrobble", "WEBHOOK", "Plex webhook received: event=media.scrobble"},
		{"AniBridge match via tvdb: Dandadan", "MAP", "AniBridge match via tvdb: Dandadan"},
		{"retention pruned 10 completed events", "MAINT", "retention pruned 10 completed events"},
		{"User password changed", "AUTH", "User password changed"},
		{"Dango daemon initialized", "CORE", "Dango daemon initialized"},
	}

	for _, tc := range cases {
		mod, clean := InferModule(tc.input)
		if mod != tc.expectedMod {
			t.Errorf("for %q, expected module %q, got %q", tc.input, tc.expectedMod, mod)
		}
		if clean != tc.expectedMsg {
			t.Errorf("for %q, expected msg %q, got %q", tc.input, tc.expectedMsg, clean)
		}
	}
}

func TestLogBuffer_GetFiltered(t *testing.T) {
	buf := NewLogBuffer(10)

	buf.Add("INFO", "AUTH", "User login")
	buf.Add("INFO", "SCAN", "Manual scan started")
	buf.Add("SYNC", "OUTBOX", "Scrobble dispatched")
	buf.Add("DEBUG", "POLL", "Idle poll tick")
	buf.Add("DEBUG", "SCAN", "Scan diagnostics")

	// Filter by level
	infoEntries := buf.GetFiltered("INFO", "")
	if len(infoEntries) != 2 {
		t.Fatalf("expected 2 INFO entries, got %d", len(infoEntries))
	}

	// Filter by module
	scanEntries := buf.GetFiltered("", "SCAN")
	if len(scanEntries) != 2 {
		t.Fatalf("expected 2 SCAN entries, got %d", len(scanEntries))
	}

	// Filter by both
	debugPoll := buf.GetFiltered("DEBUG", "POLL")
	if len(debugPoll) != 1 || debugPoll[0].Msg != "Idle poll tick" {
		t.Fatalf("expected 1 DEBUG POLL entry, got %v", debugPoll)
	}
}

func TestLogBuffer_Concurrency(t *testing.T) {
	buf := NewLogBuffer(100)
	var wg sync.WaitGroup

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if j%2 == 0 {
					buf.Add("DEBUG", "POLL", fmt.Sprintf("worker %d debug %d", workerID, j))
				} else {
					buf.Add("INFO", "OUTBOX", fmt.Sprintf("worker %d info %d", workerID, j))
				}
				_ = buf.GetAll()
			}
		}(i)
	}

	wg.Wait()
	all := buf.GetAll()
	if len(all) == 0 {
		t.Fatalf("expected log entries after concurrent writes")
	}
}
