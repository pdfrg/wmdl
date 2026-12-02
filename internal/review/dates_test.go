package review

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pdfrg/wmdl/internal/db"
	"github.com/pdfrg/wmdl/internal/model"
)

func mustDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse("2006-01-02", s)
	require.NoError(t, err)
	return d
}

func TestPickReleaseDate(t *testing.T) {
	now := mustDate(t, "2026-12-02")

	tests := []struct {
		name       string
		candidates []string
		ref        string
		hasRef     bool
		want       string
	}{
		{
			name:       "nearest to reference",
			candidates: []string{"2026-12-01", "2027-01-19"},
			ref:        "2026-12-29",
			hasRef:     true,
			want:       "2027-01-19",
		},
		{
			name:       "tie prefers later date",
			candidates: []string{"2026-12-14", "2026-12-16"},
			ref:        "2026-12-15",
			hasRef:     true,
			want:       "2026-12-16",
		},
		{
			name:       "no reference prefers latest past",
			candidates: []string{"2026-11-01", "2026-12-01", "2027-02-01"},
			hasRef:     false,
			want:       "2026-12-01",
		},
		{
			name:       "no reference with only future picks earliest",
			candidates: []string{"2027-02-01", "2027-01-01"},
			hasRef:     false,
			want:       "2027-01-01",
		},
		{
			name:       "invalid dates skipped",
			candidates: []string{"", "nope", "2026-12-29"},
			ref:        "2026-12-29",
			hasRef:     true,
			want:       "2026-12-29",
		},
		{
			name:       "empty candidates",
			candidates: nil,
			hasRef:     false,
			want:       "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := time.Time{}
			if tt.ref != "" {
				ref = mustDate(t, tt.ref)
			}
			assert.Equal(t, tt.want, pickReleaseDate(tt.candidates, ref, tt.hasRef, now))
		})
	}
}

func TestAttachReleaseDatesAndRender(t *testing.T) {
	d := openReviewTestDB(t)
	ctx := context.Background()

	tid, err := d.UpsertTitle(ctx, &model.Title{
		TmdbID: 4242, Title: "Digger", Year: 2026, MediaType: model.MediaTypeMovie,
	})
	require.NoError(t, err)

	evID, err := d.CreateReleaseEvent(ctx, &model.ReleaseEvent{
		TitleID: tid, Source: "tmdb-discover", ReleaseType: model.ReleaseStreaming,
		ReleaseDate: "2026-12-29", Status: model.StatusPending,
	})
	require.NoError(t, err)

	// An older early (theatrical) streaming claim and a physical date.
	for _, e := range []*model.ReleaseEvent{
		{TitleID: tid, Source: "flixpatrol", ReleaseType: model.ReleaseStreaming, ReleaseDate: "2026-09-28", Status: model.StatusRejected},
		{TitleID: tid, Source: "dvdsreleasedates", ReleaseType: model.ReleasePhysical, ReleaseDate: "2027-01-19", Status: model.StatusPending},
	} {
		_, err := d.CreateReleaseEvent(ctx, e)
		require.NoError(t, err)
	}

	title := &model.Title{ID: tid, TmdbID: 4242, Title: "Digger", Year: 2026, MediaType: model.MediaTypeMovie}
	event := &model.ReleaseEvent{
		ID: evID, TitleID: tid, Source: "tmdb-discover", ReleaseType: model.ReleaseStreaming,
		ReleaseDate: "2026-12-29", Status: model.StatusPending,
	}

	tui, err := NewReviewTUIWithEvents(
		[]db.EventWithTitle{{Title: title, Event: event}},
		nil, nil, d, "off", 2026, 49, "", model.BookFormatBoth)
	require.NoError(t, err)
	require.Len(t, tui.items, 1)

	assert.Equal(t, "2026-12-29", tui.items[0].streamingDate, "reviewed event's date wins")
	assert.Equal(t, "2027-01-19", tui.items[0].physicalDate)

	out := tui.buildRightContent(title, event, 80, 40)
	assert.Contains(t, out, "Streaming 2026-12-29")
	assert.Contains(t, out, "Physical 2027-01-19")
}
