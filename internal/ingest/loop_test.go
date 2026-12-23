package ingest

import (
	"context"
	"testing"

	"github.com/navikt/galning/internal/config"
	"github.com/navikt/galning/internal/github"
	"github.com/navikt/galning/internal/oauth"
)

type fakePage struct {
	count int
	next  string
}

type fakeSource []fakePage

func (s fakeSource) AuditEvents(_ context.Context, _, _, _ string, fn func([]github.AuditEvent, string) error) error {
	for _, p := range s {
		if err := fn(make([]github.AuditEvent, p.count), p.next); err != nil {
			return err
		}
	}
	return nil
}

type fakeArchive struct {
	inserted int
}

func (a *fakeArchive) Insert(_ context.Context, events []github.AuditEvent) error {
	a.inserted += len(events)
	return nil
}

func TestRunSavesCursor(t *testing.T) {
	tests := []struct {
		name         string
		pages        fakeSource
		wantCursor   string
		wantInserted int
	}{
		{"no events", nil, "start", 0},
		{"single page", fakeSource{{50, ""}}, "start", 50},
		{"last page has no next cursor", fakeSource{{100, "page2"}, {100, "page3"}, {50, ""}}, "page3", 250},
		{"batch fills on last page", fakeSource{{insertBatchSize - 100, "page2"}, {100, ""}}, "page2", insertBatchSize},
		{"batch fills before last page", fakeSource{{insertBatchSize, "page2"}, {50, ""}}, "page2", insertBatchSize + 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := oauth.NewInMemoryStore()
			if err := store.Save(ctx, &oauth.TokenPair{AccessToken: "token", Cursor: "start"}); err != nil {
				t.Fatal(err)
			}
			arc := &fakeArchive{}

			if err := Run(ctx, config.Config{}, arc, tt.pages, store); err != nil {
				t.Fatal(err)
			}

			pair, err := store.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if pair.Cursor != tt.wantCursor {
				t.Errorf("cursor = %q, want %q", pair.Cursor, tt.wantCursor)
			}
			if pair.AccessToken != "token" {
				t.Errorf("access token = %q, want it preserved", pair.AccessToken)
			}
			if arc.inserted != tt.wantInserted {
				t.Errorf("inserted = %d, want %d", arc.inserted, tt.wantInserted)
			}
		})
	}
}
