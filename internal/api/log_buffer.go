package api

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// LogEntry represents a single structured log line sent to the frontend.
type LogEntry struct {
	Time      string `json:"time"`
	Timestamp string `json:"timestamp"`
	Lvl       string `json:"lvl"`
	Level     string `json:"level"`
	Module    string `json:"module"`
	Component string `json:"component"`
	Msg       string `json:"msg"`
	Message   string `json:"message"`
	seq       uint64
}

// LogBuffer is a thread-safe dual ring buffer storing recent daemon logs.
// Operational entries (INFO, SYNC, WARN, ERROR) are kept strictly isolated
// from background telemetry (DEBUG) so routine polls cannot flush important events.
type LogBuffer struct {
	mu             sync.RWMutex
	operationalBuf []LogEntry
	debugBuf       []LogEntry
	maxSize        int
	nextSeq        uint64
	subscribers    map[chan LogEntry]struct{}
}

// NewLogBuffer creates a new LogBuffer with the specified capacity per buffer.
func NewLogBuffer(maxSize int) *LogBuffer {
	if maxSize <= 0 {
		maxSize = 1000
	}
	return &LogBuffer{
		operationalBuf: make([]LogEntry, 0, maxSize),
		debugBuf:       make([]LogEntry, 0, maxSize),
		maxSize:        maxSize,
		subscribers:    make(map[chan LogEntry]struct{}),
	}
}

// Subscribe registers a listener that receives newly added log entries without blocking writers.
func (b *LogBuffer) Subscribe() (<-chan LogEntry, func()) {
	ch := make(chan LogEntry, 128)
	b.mu.Lock()
	if b.subscribers == nil {
		b.subscribers = make(map[chan LogEntry]struct{})
	}
	b.subscribers[ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			if _, ok := b.subscribers[ch]; ok {
				delete(b.subscribers, ch)
				close(ch)
			}
			b.mu.Unlock()
		})
	}
	return ch, unsubscribe
}

// InferModule guesses a module from the log message if not provided.
func InferModule(msg string) (string, string) {
	trimmed := strings.TrimSpace(msg)
	// Check if already starts with bracketed module: "[POLL] message"
	if strings.HasPrefix(trimmed, "[") {
		closeIdx := strings.Index(trimmed, "]")
		if closeIdx > 1 && closeIdx < 20 {
			tag := strings.ToUpper(trimmed[1:closeIdx])
			switch tag {
			case "POLL", "SCAN", "OUTBOX", "AUTH", "WEBHOOK", "MAP", "MAINT", "CORE":
				cleanMsg := strings.TrimSpace(trimmed[closeIdx+1:])
				return tag, cleanMsg
			}
		}
	}

	// Examine only the prefix before any quotes to prevent title or argument contamination
	prefix := trimmed
	if quoteIdx := strings.IndexAny(trimmed, "\"'`"); quoteIdx != -1 {
		prefix = trimmed[:quoteIdx]
	}
	lower := strings.ToLower(prefix)
	switch {
	case strings.Contains(lower, "webhook"):
		return "WEBHOOK", trimmed
	case strings.Contains(lower, "poll"):
		return "POLL", trimmed
	case strings.Contains(lower, "full scan") || strings.Contains(lower, "scan for") || strings.Contains(lower, "scan completed") || strings.Contains(lower, "scan started") || strings.Contains(lower, "periodic scan"):
		return "SCAN", trimmed
	case strings.Contains(lower, "outbox") || strings.Contains(lower, "scrobble") || strings.Contains(lower, "synced") || strings.Contains(lower, "ratings refresh") || strings.Contains(lower, "watchlist refresh") || strings.Contains(lower, "tracker"):
		return "OUTBOX", trimmed
	case strings.Contains(lower, "anibridge") || strings.Contains(lower, "mapping"):
		return "MAP", trimmed
	case strings.Contains(lower, "retention") || strings.Contains(lower, "pruned") || strings.Contains(lower, "database wal") || strings.Contains(lower, "sqlite"):
		return "MAINT", trimmed
	case strings.Contains(lower, "auth") || strings.Contains(lower, "login") || strings.Contains(lower, "logout") || strings.Contains(lower, "password") || strings.Contains(lower, "token"):
		return "AUTH", trimmed
	default:
		return "CORE", trimmed
	}
}

// Add appends a new structured log entry into the appropriate isolated buffer.
func (b *LogBuffer) Add(lvl, module, msg string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	cleanLvl := strings.ToUpper(strings.TrimSpace(lvl))
	if cleanLvl == "" {
		cleanLvl = "INFO"
	}

	cleanModule := strings.ToUpper(strings.TrimSpace(module))
	cleanMsg := strings.TrimSpace(msg)

	// If module is empty, infer it or strip any prefix from msg
	if cleanModule == "" {
		cleanModule, cleanMsg = InferModule(cleanMsg)
	}

	b.nextSeq++
	seq := b.nextSeq

	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	entry := LogEntry{
		Time:      now,
		Timestamp: now,
		Lvl:       cleanLvl,
		Level:     cleanLvl,
		Module:    cleanModule,
		Component: cleanModule,
		Msg:       cleanMsg,
		Message:   cleanMsg,
		seq:       seq,
	}

	if cleanLvl == "DEBUG" {
		if len(b.debugBuf) >= b.maxSize {
			b.debugBuf = b.debugBuf[1:]
		}
		b.debugBuf = append(b.debugBuf, entry)
	} else {
		if len(b.operationalBuf) >= b.maxSize {
			b.operationalBuf = b.operationalBuf[1:]
		}
		b.operationalBuf = append(b.operationalBuf, entry)
	}

	for ch := range b.subscribers {
		select {
		case ch <- entry:
		default:
			// Drop for slow consumers so logging never blocks the daemon.
		}
	}
}

// GetAll returns a copy of all current log entries chronologically ordered.
func (b *LogBuffer) GetAll() []LogEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()

	total := len(b.operationalBuf) + len(b.debugBuf)
	res := make([]LogEntry, 0, total)
	res = append(res, b.operationalBuf...)
	res = append(res, b.debugBuf...)

	sort.SliceStable(res, func(i, j int) bool {
		if res[i].Timestamp != res[j].Timestamp {
			return res[i].Timestamp < res[j].Timestamp
		}
		return res[i].seq < res[j].seq
	})
	return res
}

// GetFiltered returns log entries filtered by level and/or module.
func (b *LogBuffer) GetFiltered(targetLvl, targetMod string) []LogEntry {
	b.mu.RLock()
	defer b.mu.RUnlock()

	targetLvl = strings.ToUpper(strings.TrimSpace(targetLvl))
	targetMod = strings.ToUpper(strings.TrimSpace(targetMod))

	var pool []LogEntry
	if targetLvl == "DEBUG" {
		pool = b.debugBuf
	} else if targetLvl != "" && targetLvl != "ALL" {
		pool = b.operationalBuf
	} else {
		// ALL
		pool = make([]LogEntry, 0, len(b.operationalBuf)+len(b.debugBuf))
		pool = append(pool, b.operationalBuf...)
		pool = append(pool, b.debugBuf...)
		sort.SliceStable(pool, func(i, j int) bool {
			if pool[i].Timestamp != pool[j].Timestamp {
				return pool[i].Timestamp < pool[j].Timestamp
			}
			return pool[i].seq < pool[j].seq
		})
	}

	res := make([]LogEntry, 0, len(pool))
	for _, entry := range pool {
		if targetLvl != "" && targetLvl != "ALL" && entry.Level != targetLvl {
			continue
		}
		if targetMod != "" && targetMod != "ALL" && entry.Module != targetMod {
			continue
		}
		res = append(res, entry)
	}
	return res
}

// LogWriter returns an io.Writer that pipes standard log output into the ring buffer.
type logWriter struct {
	buf *LogBuffer
}

func (w *logWriter) Write(p []byte) (n int, err error) {
	raw := strings.TrimSpace(string(p))
	if raw == "" {
		return len(p), nil
	}

	clean := raw
	// Strip leading date/time prefix if present (e.g. "2026/11/10 01:42:12 " or RFC3339)
	if len(clean) > 20 && clean[4] == '/' && clean[7] == '/' && clean[10] == ' ' {
		clean = strings.TrimSpace(clean[20:])
	} else if len(clean) > 20 && clean[4] == '-' && clean[7] == '-' && clean[10] == 'T' {
		if sp := strings.Index(clean, " "); sp != -1 {
			clean = strings.TrimSpace(clean[sp+1:])
		}
	}

	lvl := "INFO"
	mod := ""

	// 1. Check if line starts with explicit bracketed level: e.g. "[INFO]", "[SYNC]", "[DEBUG]", "[WARN]", "[ERROR]"
	if strings.HasPrefix(clean, "[") {
		closeIdx := strings.Index(clean, "]")
		if closeIdx > 1 && closeIdx <= 10 {
			tag := strings.ToUpper(clean[1:closeIdx])
			switch tag {
			case "INFO", "DEBUG", "WARN", "WARNING", "ERROR", "FATAL", "SYNC":
				if tag == "WARNING" {
					tag = "WARN"
				} else if tag == "FATAL" {
					tag = "ERROR"
				}
				lvl = tag
				clean = strings.TrimSpace(clean[closeIdx+1:])
				// Check if followed by bracketed module: e.g. "[OUTBOX]"
				if strings.HasPrefix(clean, "[") {
					modClose := strings.Index(clean, "]")
					if modClose > 1 && modClose <= 12 {
						modCandidate := strings.ToUpper(clean[1:modClose])
						switch modCandidate {
						case "POLL", "SCAN", "OUTBOX", "AUTH", "WEBHOOK", "MAP", "MAINT", "CORE":
							mod = modCandidate
							clean = strings.TrimSpace(clean[modClose+1:])
						}
					}
				}
			}
		}
	}

	// 2. Check known subsystem contract: Outbox engine events
	// Known format: "outbox engine: <action> ..."
	if strings.HasPrefix(clean, "outbox engine:") || strings.HasPrefix(clean, "outbox engine [dry-run]:") {
		if mod == "" {
			mod = "OUTBOX"
		}
		sub := clean
		if strings.HasPrefix(sub, "outbox engine:") {
			sub = strings.TrimSpace(strings.TrimPrefix(sub, "outbox engine:"))
		} else {
			sub = strings.TrimSpace(strings.TrimPrefix(sub, "outbox engine [dry-run]:"))
		}
		// Match exact action prefixes; do NOT search the entire line for "error" or "fatal",
		// which could appear inside title="..." or source/target strings!
		switch {
		case strings.HasPrefix(sub, "sync completed"):
			lvl = "SYNC"
		case strings.HasPrefix(sub, "sync needs review"):
			lvl = "WARN"
		case strings.HasPrefix(sub, "sync failed permanently") || strings.HasPrefix(sub, "mark permanent failure") ||
			strings.HasPrefix(sub, "fetch pending error") || strings.HasPrefix(sub, "mark processing error") ||
			strings.HasPrefix(sub, "inspect queued progress") || strings.HasPrefix(sub, "mark completed error") ||
			strings.HasPrefix(sub, "mark for review error") || strings.HasPrefix(sub, "mark failed error") ||
			strings.HasPrefix(sub, "startup recovery failed") || strings.HasPrefix(sub, "mark simulated error") ||
			strings.HasPrefix(sub, "supersede ") || strings.HasPrefix(sub, "skip unlisted reading work "):
			lvl = "ERROR"
		case strings.HasPrefix(sub, "sync attempt failed"):
			lvl = "WARN"
		case strings.HasPrefix(sub, "recovered") || strings.HasPrefix(sub, "skipped unlisted reading work") || strings.HasPrefix(clean, "outbox engine [dry-run]:"):
			lvl = "INFO"
		default:
			if lvl == "" || lvl == "INFO" {
				lvl = "INFO"
			}
		}
	} else if lvl == "INFO" {
		// 3. For legacy or unknown lines without explicit brackets:
		// Check the message prefix (before quotes) only:
		prefix := clean
		if quoteIdx := strings.IndexAny(clean, "\"'`"); quoteIdx != -1 {
			prefix = clean[:quoteIdx]
		}
		lowerPrefix := strings.ToLower(prefix)
		switch {
		case strings.HasPrefix(lowerPrefix, "error:") || strings.HasPrefix(lowerPrefix, "fatal:") || strings.HasPrefix(lowerPrefix, "panic:") || strings.HasPrefix(lowerPrefix, "failed to"):
			lvl = "ERROR"
		case strings.HasPrefix(lowerPrefix, "warn:") || strings.HasPrefix(lowerPrefix, "warning:"):
			lvl = "WARN"
		case strings.HasPrefix(lowerPrefix, "debug:"):
			lvl = "DEBUG"
		default:
			lvl = "INFO"
		}
	}

	if mod == "" {
		mod, clean = InferModule(clean)
	}

	w.buf.Add(lvl, mod, clean)
	return len(p), nil
}
