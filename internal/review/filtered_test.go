package review

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pdfrg/wmdl/internal/db"
	"github.com/pdfrg/wmdl/internal/model"
)

func seedFilteredVideoEvent(t *testing.T, d *db.DB, title, reason string) (int64, *model.Title) {
	t.Helper()
	ctx := context.Background()
	tid, err := d.UpsertTitle(ctx, &model.Title{TmdbID: 9100, Title: title, Year: 2026, MediaType: model.MediaTypeTV})
	require.NoError(t, err)
	id, err := d.CreateReleaseEvent(ctx, &model.ReleaseEvent{
		TitleID:      tid,
		Source:       "test",
		Status:       model.StatusFiltered,
		FilterReason: reason,
		ISOYear:      2026,
		ISOWeek:      32,
	})
	require.NoError(t, err)
	return id, &model.Title{ID: tid, TmdbID: 9100, Title: title, Year: 2026, MediaType: model.MediaTypeTV}
}

func TestFilteredItemsHiddenByDefault(t *testing.T) {
	d := openReviewTestDB(t)
	id, title := seedFilteredVideoEvent(t, d, "Hidden Gem", "language ja is blocked")

	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		{Title: title, Event: &model.ReleaseEvent{ID: id, Source: "test", Status: model.StatusFiltered, ISOYear: 2026, ISOWeek: 32}},
	}, nil, nil, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	assert.Empty(t, tui.filtered, "filtered item must be hidden by default")
	assert.Nil(t, tui.currentItem())

	approved, _, pending, downloaded := tui.Counts()
	assert.Equal(t, 0, approved)
	assert.Equal(t, 0, pending, "filtered item must not count as pending")
	assert.Equal(t, 0, downloaded)
	assert.Equal(t, 1, tui.filteredUndecided())

	// Reason is loaded from the DB and appears once the view is toggled on.
	tui.SetShowFiltered(true)
	require.Len(t, tui.filtered, 1)
	require.NotNil(t, tui.currentItem())

	content := tui.buildReviewContent()
	assert.Contains(t, content, "Filtered:")
	assert.Contains(t, content, "language ja is blocked")
}

func TestApproveFilteredItem(t *testing.T) {
	d := openReviewTestDB(t)
	ctx := context.Background()
	id, title := seedFilteredVideoEvent(t, d, "Hidden Gem", "language ja is blocked")

	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		{Title: title, Event: &model.ReleaseEvent{ID: id, Source: "test", Status: model.StatusFiltered, ISOYear: 2026, ISOWeek: 32}},
	}, nil, nil, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	tui.SetShowFiltered(true)
	tui.approveCurrent()
	require.Equal(t, decisionApproved, tui.items[0].decision)
	require.NoError(t, tui.saveDecisions())

	got, err := d.GetReleaseEventWithTitle(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, model.StatusApproved, got.Event.Status)

	// Approving counts as approved, not pending, and no longer blocks review.
	approved, _, pending, _ := tui.Counts()
	assert.Equal(t, 1, approved)
	assert.Equal(t, 0, pending)
}

func TestRejectFilteredItem(t *testing.T) {
	d := openReviewTestDB(t)
	ctx := context.Background()
	id, title := seedFilteredVideoEvent(t, d, "Hidden Gem", "rating too low")

	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		{Title: title, Event: &model.ReleaseEvent{ID: id, Source: "test", Status: model.StatusFiltered, ISOYear: 2026, ISOWeek: 32}},
	}, nil, nil, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	tui.SetShowFiltered(true)
	tui.rejectCurrent()
	require.NoError(t, tui.saveDecisions())

	got, err := d.GetReleaseEventWithTitle(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, model.StatusRejected, got.Event.Status)
}

func TestFilteredToggleIsFilteredOnly(t *testing.T) {
	d := openReviewTestDB(t)

	video := func(id int64, title string, status model.ReleaseStatus) db.EventWithTitle {
		return db.EventWithTitle{
			Title: &model.Title{ID: id, Title: title, MediaType: model.MediaTypeMovie},
			Event: &model.ReleaseEvent{ID: id, Source: "test", Status: status, ISOYear: 2026, ISOWeek: 32},
		}
	}
	bookEvent := db.EventWithBook{
		Book:   &model.Book{ID: 100, Title: "Filtered Book"},
		Author: &model.Author{ID: 1, Name: "Author"},
		Event: &model.BookReleaseEvent{
			ID: 100, BookID: 100, Source: "test", Status: model.StatusFiltered,
			FormatPref: model.BookFormatBoth, ISOYear: 2026, ISOWeek: 32,
		},
	}

	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		video(1, "Pending Movie", model.StatusPending),
		video(2, "Rejected Movie", model.StatusRejected),
		video(3, "Filtered Movie", model.StatusFiltered),
	}, nil, []db.EventWithBook{bookEvent}, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	// Normal view: pending and already-decided items, no filtered ones.
	assert.ElementsMatch(t, []int{0, 1}, tui.filtered)

	// `f` switches to a filtered-only view, not "add filtered to everything".
	tui.SetShowFiltered(true)
	assert.ElementsMatch(t, []int{2, 3}, tui.filtered)

	// The media-type filter still applies inside the filtered-only view.
	tui.filter = model.MediaTypeBook
	tui.rebuildFiltered()
	assert.Equal(t, []int{3}, tui.filtered)

	// Toggling back restores the normal list.
	tui.filter = ""
	tui.SetShowFiltered(false)
	assert.ElementsMatch(t, []int{0, 1}, tui.filtered)
}

func TestFilteredBookReasonLoaded(t *testing.T) {
	d := openReviewTestDB(t)
	ctx := context.Background()
	authorID, err := d.UpsertAuthor(ctx, &model.Author{Name: "Author", OLID: "ol-filtered"})
	require.NoError(t, err)
	bookID, err := d.UpsertBook(ctx, &model.Book{AuthorID: authorID, Title: "Low Rated"})
	require.NoError(t, err)
	evID, err := d.CreateBookReleaseEvent(ctx, &model.BookReleaseEvent{
		BookID: bookID, Source: "test", Status: model.StatusFiltered,
		FilterReason: "rating 3.1 below min 3.5", FormatPref: model.BookFormatBoth,
		ISOYear: 2026, ISOWeek: 32,
	})
	require.NoError(t, err)

	tui, err := NewReviewTUIWithEvents(nil, nil, []db.EventWithBook{{
		Book:   &model.Book{ID: bookID, AuthorID: authorID, Title: "Low Rated"},
		Author: &model.Author{ID: authorID, Name: "Author"},
		Event: &model.BookReleaseEvent{
			ID: evID, BookID: bookID, Source: "test", Status: model.StatusFiltered,
			FormatPref: model.BookFormatBoth, ISOYear: 2026, ISOWeek: 32,
		},
	}}, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	tui.SetShowFiltered(true)
	content := tui.buildReviewContent()
	assert.Contains(t, content, "Filtered:")
	assert.Contains(t, content, "rating 3.1 below min 3.5")
}

func TestMediaFilterPreservesSelectedItem(t *testing.T) {
	d := openReviewTestDB(t)

	video := func(id int64, title string, mediaType model.MediaType) db.EventWithTitle {
		return db.EventWithTitle{
			Title: &model.Title{ID: id, TmdbID: int(id), Title: title, MediaType: mediaType},
			Event: &model.ReleaseEvent{ID: id, Source: "test", Status: model.StatusPending, ISOYear: 2026, ISOWeek: 32},
		}
	}

	// Sorted order: movies A, B, C, then TV X.
	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		video(1, "Movie A", model.MediaTypeMovie),
		video(2, "Movie B", model.MediaTypeMovie),
		video(3, "Movie C", model.MediaTypeMovie),
		video(4, "TV X", model.MediaTypeTV),
	}, nil, nil, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	tui.cursor = 1
	require.Equal(t, "Movie B", tui.currentItem().event.Title.Title)

	_, _ = tui.updateReview(tea.KeyPressMsg{Code: 'm', Text: "m"})
	assert.Equal(t, model.MediaTypeMovie, tui.filter)
	assert.Equal(t, 1, tui.cursor)
	require.NotNil(t, tui.currentItem())
	assert.Equal(t, "Movie B", tui.currentItem().event.Title.Title)

	// Toggling the media filter back off keeps the same item selected too.
	_, _ = tui.updateReview(tea.KeyPressMsg{Code: 'm', Text: "m"})
	assert.Equal(t, "", string(tui.filter))
	require.NotNil(t, tui.currentItem())
	assert.Equal(t, "Movie B", tui.currentItem().event.Title.Title)
}

func TestFilteredToggleResetsCursorToFirstItem(t *testing.T) {
	d := openReviewTestDB(t)

	video := func(id int64, title string, status model.ReleaseStatus) db.EventWithTitle {
		return db.EventWithTitle{
			Title: &model.Title{ID: id, TmdbID: int(id), Title: title, MediaType: model.MediaTypeMovie},
			Event: &model.ReleaseEvent{ID: id, Source: "test", Status: status, ISOYear: 2026, ISOWeek: 32},
		}
	}

	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{
		video(1, "Movie A", model.StatusPending),
		video(2, "Movie B", model.StatusPending),
		video(3, "Filtered Movie", model.StatusFiltered),
	}, nil, nil, d, "none", 2026, 32, "", model.BookFormatBoth)
	require.NoError(t, err)

	// Normal view has two items; put the cursor on the second one.
	tui.cursor = 1
	require.Equal(t, "Movie B", tui.currentItem().event.Title.Title)

	// First `f` switches to filtered-only view on the first filtered item.
	_, _ = tui.updateReview(tea.KeyPressMsg{Code: 'f', Text: "f"})
	assert.True(t, tui.showFiltered)
	assert.Equal(t, 0, tui.cursor)
	require.NotNil(t, tui.currentItem())
	assert.Equal(t, "Filtered Movie", tui.currentItem().event.Title.Title)

	// Second `f` returns to the normal list, also at the first item.
	_, _ = tui.updateReview(tea.KeyPressMsg{Code: 'f', Text: "f"})
	assert.False(t, tui.showFiltered)
	assert.Equal(t, 0, tui.cursor)
	require.NotNil(t, tui.currentItem())
	assert.Equal(t, "Movie A", tui.currentItem().event.Title.Title)
}
