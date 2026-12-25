package outbox

import (
	"context"
	"errors"
	"log"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dango-service/dango/internal/model"
	"github.com/dango-service/dango/internal/providers/contracts"
)

var (
	ErrNeedsReview    = contracts.ErrNeedsReview
	ErrPermanent      = contracts.ErrPermanentConfig
	ErrSuperseded     = contracts.ErrSuperseded
	ErrCatalogMissing = contracts.ErrCatalogMissing
	ErrSuspended      = contracts.ErrProviderSuspended
	ErrNotSupported   = contracts.ErrNotSupported
)

// EligibilityChecker optionally filters pending items prior to claiming so suspended
// or unconfigured providers never starve active accounts or consume retries.
type EligibilityChecker interface {
	IsEligible(ctx context.Context, item *model.OutboxItem) (bool, error)
}

func isPermanentFailure(err error) bool {
	return errors.Is(err, contracts.ErrPermanentConfig)
}

// Dispatcher processes individual outbox tasks towards third-party trackers.
type Dispatcher interface {
	Dispatch(ctx context.Context, item *model.OutboxItem) error
}

// Engine runs the background event processing loop with idempotency and backoff.
type Engine struct {
	repo            *Repository
	dispatcher      Dispatcher
	batchSize       int
	pollDelay       time.Duration
	dispatchTimeout time.Duration
	stopCh          chan struct{}
	wg              sync.WaitGroup
	paused          atomic.Bool
	dryRun          atomic.Bool
}

type trackerAliasResolverProvider interface {
	TrackerAliasResolver() (func(string) (string, bool), map[string]string)
}

// NewEngine creates an Outbox engine worker.
func NewEngine(repo *Repository, dispatcher Dispatcher) *Engine {
	if repo != nil && dispatcher != nil {
		if provider, ok := dispatcher.(trackerAliasResolverProvider); ok {
			resolve, aliases := provider.TrackerAliasResolver()
			repo.SetTrackerResolver(resolve, aliases)
		}
	}
	return &Engine{
		repo:            repo,
		dispatcher:      dispatcher,
		batchSize:       20,
		pollDelay:       2 * time.Second,
		dispatchTimeout: 2 * time.Minute,
		stopCh:          make(chan struct{}),
	}
}

func (e *Engine) syncTrackerAliases() {
	if e.repo == nil || e.dispatcher == nil {
		return
	}
	if provider, ok := e.dispatcher.(trackerAliasResolverProvider); ok {
		resolve, aliases := provider.TrackerAliasResolver()
		e.repo.SetTrackerResolver(resolve, aliases)
	}
}

// Start launches the background processing goroutine.
func (e *Engine) Start(ctx context.Context) {
	e.syncTrackerAliases()
	// No dispatch from a previous process can still be running at startup.
	recovered, err := e.repo.RecoverStaleProcessing(ctx, time.Now().UTC())
	if err != nil {
		log.Printf("outbox engine: startup recovery failed: %v", err)
	} else if recovered > 0 {
		log.Printf("outbox engine: recovered %d stale processing items", recovered)
	}
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		ticker := time.NewTicker(e.pollDelay)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-e.stopCh:
				return
			case <-ticker.C:
				e.processBatch(ctx)
			}
		}
	}()
}

// Stop gracefully shuts down the engine worker.
func (e *Engine) Stop() {
	close(e.stopCh)
	e.wg.Wait()
}

// Pause suspends processing of outbox events without stopping the worker loop.
func (e *Engine) Pause() {
	e.paused.Store(true)
}

// Resume re-enables processing of outbox events.
func (e *Engine) Resume() {
	e.paused.Store(false)
}

// IsPaused returns whether the engine is currently paused.
func (e *Engine) IsPaused() bool {
	return e.paused.Load()
}

// SetDryRun enables or disables simulation mode (events are processed without mutating trackers).
func (e *Engine) SetDryRun(enabled bool) {
	e.dryRun.Store(enabled)
}

// IsDryRun returns whether simulation mode is active.
func (e *Engine) IsDryRun() bool {
	return e.dryRun.Load()
}

func (e *Engine) processBatch(ctx context.Context) {
	if e.paused.Load() {
		return
	}
	e.syncTrackerAliases()

	var eligibleFn func(context.Context, *model.OutboxItem) (bool, error)
	if checker, ok := e.dispatcher.(EligibilityChecker); ok {
		eligibleFn = checker.IsEligible
	}
	items, err := e.repo.FetchReadyEligible(ctx, e.batchSize, 3*time.Second, eligibleFn)
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("outbox engine: fetch pending error: %v", err)
		}
		return
	}

	for i := range items {
		item := &items[i]
		claimed, err := e.repo.MarkProcessing(ctx, item)
		if err != nil {
			log.Printf("outbox engine: mark processing error for %s: %v", item.ID, err)
			continue
		}
		if !claimed {
			continue
		}
		higher, err := e.repo.HasHigherProgress(ctx, item)
		if err != nil {
			log.Printf("outbox engine: inspect queued progress for %s: %v", item.ID, err)
			_ = e.repo.ReleaseProcessing(ctx, item.ID)
			continue
		}
		if higher {
			if err := e.repo.MarkSupersededWithReason(ctx, item.ID, errors.New("A later progress event or manual correction takes precedence")); err != nil {
				log.Printf("outbox engine: supersede %s: %v", item.ID, err)
			} else {
				log.Printf("outbox engine: sync superseded by newer queued progress tracker=%s user=%s title=%q media_type=%s source=%s chapter=%d", item.Tracker, item.UserID, item.SeriesTitle, item.MediaType, item.MediaItemID, item.EpisodeNumber)
			}
			continue
		}
		sourceSeason, sourceEpisode := item.SeasonNumber, item.EpisodeNumber
		sourceMediaID, sourceTitle, tracker, userID := item.MediaItemID, item.SeriesTitle, item.Tracker, item.UserID

		// Dispatch to tracker or simulate in dry-run
		var dispatchErr error
		if e.dryRun.Load() {
			log.Printf("outbox engine [dry-run]: simulated dispatch for item %s (%s - ep %d to %s)", item.ID, item.SeriesTitle, item.EpisodeNumber, item.Tracker)
			if err := e.repo.MarkSimulated(ctx, item.ID); err != nil {
				log.Printf("outbox engine: mark simulated error for %s: %v", item.ID, err)
			}
			continue
		} else {
			dispatchCtx, cancel := context.WithTimeout(ctx, e.dispatchTimeout)
			dispatchErr = e.dispatcher.Dispatch(dispatchCtx, item)
			if dispatchErr == nil {
				dispatchErr = dispatchCtx.Err()
			}
			cancel()
		}

		if errors.Is(dispatchErr, ErrCatalogMissing) {
			if err := e.repo.MarkSupersededWithReason(ctx, item.ID, dispatchErr); err != nil {
				log.Printf("outbox engine: skip unlisted reading work %s: %v", item.ID, err)
			} else {
				log.Printf("outbox engine: skipped unlisted reading work tracker=%s user=%s title=%q chapter=%d", tracker, userID, sourceTitle, sourceEpisode)
			}
		} else if errors.Is(dispatchErr, ErrSuperseded) {
			if err := e.repo.MarkSupersededWithReason(ctx, item.ID, dispatchErr); err != nil {
				log.Printf("outbox engine: supersede %s: %v", item.ID, err)
			} else {
				log.Printf("outbox engine: sync superseded tracker=%s user=%s title=%q media_type=%s source=%s chapter=%d: %v", tracker, userID, sourceTitle, item.MediaType, sourceMediaID, sourceEpisode, dispatchErr)
			}
		} else if dispatchErr == nil {
			if err := e.repo.MarkCompleted(ctx, item.ID); err != nil {
				log.Printf("outbox engine: mark completed error for %s: %v", item.ID, err)
			} else {
				log.Printf("outbox engine: sync completed tracker=%s user=%s title=%q source=%s S%02dE%02d target=%s S%02dE%02d",
					tracker, userID, sourceTitle, sourceMediaID, sourceSeason, sourceEpisode, item.TargetMediaID, item.SeasonNumber, item.EpisodeNumber)
			}
		} else if errors.Is(dispatchErr, ErrSuspended) {
			// Account or tracker is suspended/disabled: release claimed item without consuming retries or logging error spam
			_ = e.repo.ReleaseProcessing(ctx, item.ID)
		} else {
			if errors.Is(dispatchErr, ErrNeedsReview) {
				if err := e.repo.MarkForReview(ctx, item.ID, dispatchErr); err != nil {
					log.Printf("outbox engine: mark for review error for %s: %v", item.ID, err)
				} else {
					log.Printf("outbox engine: sync needs review tracker=%s user=%s title=%q source=%s S%02dE%02d: %v",
						tracker, userID, sourceTitle, sourceMediaID, sourceSeason, sourceEpisode, dispatchErr)
				}
			} else if errors.Is(dispatchErr, ErrNotSupported) {
				if err := e.repo.MarkForReview(ctx, item.ID, dispatchErr); err != nil {
					log.Printf("outbox engine: mark unsupported operation error for %s: %v", item.ID, err)
				} else {
					log.Printf("outbox engine: unsupported operation tracker=%s user=%s title=%q media_type=%s: %v",
						tracker, userID, sourceTitle, item.MediaType, dispatchErr)
				}
			} else if isPermanentFailure(dispatchErr) {
				if err := e.repo.MarkDead(ctx, item.ID, dispatchErr); err != nil {
					log.Printf("outbox engine: mark permanent failure dead for %s: %v", item.ID, err)
				} else {
					log.Printf("outbox engine: sync failed permanently tracker=%s user=%s title=%q source=%s S%02dE%02d target=%s: %v",
						tracker, userID, sourceTitle, sourceMediaID, sourceSeason, sourceEpisode, item.TargetMediaID, dispatchErr)
				}
			} else if err := e.repo.MarkFailed(ctx, item.ID, dispatchErr, CalculateRetryDelay(dispatchErr, item.RetryCount)); err != nil {
				log.Printf("outbox engine: mark failed error for %s: %v", item.ID, err)
			} else {
				log.Printf("outbox engine: sync attempt failed tracker=%s user=%s title=%q source=%s S%02dE%02d target=%s attempt=%d/%d: %v",
					tracker, userID, sourceTitle, sourceMediaID, sourceSeason, sourceEpisode, item.TargetMediaID, item.RetryCount+1, item.MaxRetries, dispatchErr)
			}
		}
	}
}

// CalculateBackoff computes exponential backoff with jitter.
func CalculateBackoff(retryCount int) time.Duration {
	if retryCount < 0 {
		retryCount = 0
	}
	if retryCount > 12 {
		retryCount = 12 // 2^12 = 4096 > 2160 cap; avoids signed int shift overflow
	}
	base := 10 * time.Second
	multiplier := 1 << retryCount // 2^retryCount
	if multiplier > 2160 {        // Max ~6 hours
		multiplier = 2160
	}

	backoff := base * time.Duration(multiplier)
	// Add 0-20% jitter to prevent thundering herd
	jitterWindow := int(backoff.Milliseconds()/5) + 1
	if jitterWindow < 1 {
		jitterWindow = 1
	}
	jitter := time.Duration(rand.Intn(jitterWindow)) * time.Millisecond
	return backoff + jitter
}

// CalculateRetryDelay honors a tracker's Retry-After value when it exceeds the
// normal exponential backoff.
func CalculateRetryDelay(err error, retryCount int) time.Duration {
	delay := CalculateBackoff(retryCount)
	var retryAfter interface{ RetryAfter() time.Duration }
	if errors.As(err, &retryAfter) {
		if serverDelay := retryAfter.RetryAfter(); serverDelay > delay {
			return serverDelay
		}
	}
	return delay
}
