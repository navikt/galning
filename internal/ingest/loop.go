// Package ingest provides the Ingest Run logic and the 5-minute loop.
package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/navikt/galning/internal/config"
	"github.com/navikt/galning/internal/github"
	"github.com/navikt/galning/internal/metrics"
	"github.com/navikt/galning/internal/oauth"
)

const (
	dryRunLimit     = 50
	insertBatchSize = 1000
)

type archive interface {
	Insert(ctx context.Context, events []github.AuditEvent) error
}

type eventSource interface {
	AuditEvents(ctx context.Context, org, token, afterCursor string, fn func(page []github.AuditEvent, nextCursor string) error) error
}

// Run performs a single Ingest Run: loads the Cursor from the Store,
// fetches new Audit Events from GitHub, inserts them into the Archive in
// batches, and saves the updated Cursor back to the Store after each batch.
func Run(ctx context.Context, cfg config.Config, bq archive, ghClient eventSource, store oauth.Store) error {
	pair, err := store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load cursor: %w", err)
	}
	if pair == nil {
		return fmt.Errorf("not authorised — visit /ingest/authorize to complete the GitHub OAuth flow")
	}

	var cursor string
	if pair != nil {
		cursor = pair.Cursor
	}

	var (
		buf        []github.AuditEvent
		total      int
		lastCursor string
	)

	err = ghClient.AuditEvents(ctx, cfg.GithubOrg, pair.AccessToken, cursor, func(page []github.AuditEvent, nextCursor string) error {
		buf = append(buf, page...)
		// The last page has no next cursor. Keep the previous one, so the next
		// run resumes at the last page, which may since have gained events.
		if nextCursor != "" {
			lastCursor = nextCursor
		}
		if len(buf) < insertBatchSize {
			return nil
		}
		if err := bq.Insert(ctx, buf); err != nil {
			return fmt.Errorf("insert batch: %w", err)
		}
		total += len(buf)
		slog.Info("inserted batch", "count", len(buf), "total_so_far", total)
		buf = buf[:0]

		// Save cursor after each successful batch so we can resume on failure.
		if lastCursor != "" {
			if err := saveCursor(ctx, store, pair, lastCursor); err != nil {
				return fmt.Errorf("save cursor: %w", err)
			}
			pair = &oauth.TokenPair{AccessToken: tokenFrom(pair), Cursor: lastCursor}
			lastCursor = ""
		}
		return nil
	})
	if err != nil {
		metrics.IngestRunsTotal.WithLabelValues("failure").Inc()
		return fmt.Errorf("fetch audit events: %w", err)
	}

	// Flush remaining events that didn't fill a full batch.
	if len(buf) > 0 {
		if err := bq.Insert(ctx, buf); err != nil {
			metrics.IngestRunsTotal.WithLabelValues("failure").Inc()
			return fmt.Errorf("insert final batch: %w", err)
		}
		total += len(buf)

		if lastCursor != "" {
			if err := saveCursor(ctx, store, pair, lastCursor); err != nil {
				metrics.IngestRunsTotal.WithLabelValues("failure").Inc()
				return fmt.Errorf("save cursor: %w", err)
			}
		}
	}

	metrics.IngestRunsTotal.WithLabelValues("success").Inc()
	if total == 0 {
		slog.Info("no new audit events — archive is up to date")
		return nil
	}

	metrics.EventsArchivedTotal.Add(float64(total))
	slog.Info("ingest run complete", "inserted", total)
	return nil
}

// saveCursor persists the updated cursor while preserving the existing access token.
func saveCursor(ctx context.Context, store oauth.Store, current *oauth.TokenPair, cursor string) error {
	updated := &oauth.TokenPair{
		Cursor: cursor,
	}
	if current != nil {
		updated.AccessToken = current.AccessToken
	}
	return store.Save(ctx, updated)
}

// tokenFrom returns the access token from pair, or empty string if pair is nil.
func tokenFrom(pair *oauth.TokenPair) string {
	if pair == nil {
		return ""
	}
	return pair.AccessToken
}

// DryRun fetches the most recent Audit Events from GitHub and logs them to
// stdout. No events are written to the Archive. Used for local testing.
func DryRun(ctx context.Context, cfg config.Config, ghClient *github.AuditClient, store oauth.Store) error {
	pair, err := store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load token: %w", err)
	}
	if pair == nil {
		return fmt.Errorf("not authorised — visit /internal/api/authorize to complete the GitHub OAuth flow")
	}

	slog.Info("dry-run: fetching recent audit events", "org", cfg.GithubOrg, "limit", dryRunLimit)

	events, err := ghClient.RecentAuditEvents(ctx, cfg.GithubOrg, pair.AccessToken, dryRunLimit)
	if err != nil {
		return fmt.Errorf("fetch recent audit events: %w", err)
	}

	if len(events) == 0 {
		slog.Info("dry-run: no audit events returned")
		return nil
	}

	for _, e := range events {
		slog.Info(
			"audit event",
			"document_id", e.DocumentID,
			"action", e.Action,
			"actor", e.Actor,
			"created_at", time.UnixMilli(e.CreatedAt).UTC().Format(time.RFC3339),
		)
	}

	slog.Info("dry-run complete", "count", len(events))
	return nil
}

func StartLoop(ctx context.Context, cfg config.Config, bq *BigQueryClient, ghClient *github.AuditClient, store oauth.Store) {
	run := func() {
		slog.Info("ingest run starting", "org", cfg.GithubOrg)
		if err := Run(ctx, cfg, bq, ghClient, store); err != nil {
			slog.Error("ingest run failed", "error", err)
		}
	}

	run() // run immediately on startup

	ticker := time.NewTicker(cfg.DigestInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			slog.Info("ingest loop stopped")
			return
		case <-ticker.C:
			run()
		}
	}
}
