package review

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pdfrg/wmdl/internal/db"
	"github.com/pdfrg/wmdl/internal/model"
)

func ownedMovieEvent(tmdbID int, status model.ReleaseStatus, notes string) db.EventWithTitle {
	return db.EventWithTitle{
		Title: &model.Title{
			ID: 1, TmdbID: tmdbID, Title: "Owned Movie", Year: 2026,
			MediaType: model.MediaTypeMovie,
		},
		Event: &model.ReleaseEvent{
			ID: 1, Status: status, ReleaseType: model.ReleasePhysical, Notes: notes,
		},
	}
}

func ownedAlbumEvent(status model.ReleaseStatus) *db.EventWithAlbumRelease {
	return &db.EventWithAlbumRelease{
		Event: &model.AlbumReleaseEvent{ID: 1, Status: status, ISOYear: 2026, ISOWeek: 35},
		Release: &model.AlbumRelease{
			ArtistName: "Artist", Title: "Album", Year: 2026,
			MBID: "album-mbid", ArtistMBID: "artist-mbid",
		},
	}
}

func radarrCache(tmdbID int, hasFile bool) map[string]*db.LibraryCache {
	details := `{"hasFile":false}`
	if hasFile {
		details = `{"hasFile":true}`
	}
	dbID := strconv.Itoa(tmdbID)
	return map[string]*db.LibraryCache{
		"radarr:" + dbID: {Source: "radarr", ExtID: dbID, ArrTitle: "Owned Movie", Details: details},
	}
}

func lidarrCache(albumMBID, artistMBID, stats string) map[string]*db.LibraryCache {
	return map[string]*db.LibraryCache{
		"lidarr:" + artistMBID:      {Source: "lidarr", ExtID: artistMBID, ArrTitle: "Artist"},
		"lidarr-album:" + albumMBID: {Source: "lidarr-album", ExtID: albumMBID, Details: stats},
	}
}

func TestLibraryInfo_MovieHasFile(t *testing.T) {
	it := &itemState{event: ownedMovieEvent(555, model.StatusPending, "")}

	full := it.libraryInfo(radarrCache(555, true))
	assert.Equal(t, libFull, full.status)
	assert.Contains(t, full.label, "Radarr")

	missing := it.libraryInfo(radarrCache(555, false))
	assert.Equal(t, libPartial, missing.status)
	assert.Contains(t, missing.label, "not downloaded")

	broken := it.libraryInfo(map[string]*db.LibraryCache{
		"radarr:555": {Source: "radarr", ExtID: "555", ArrTitle: "Owned Movie", Details: "not-json"},
	})
	assert.Equal(t, libPartial, broken.status)
}

func TestLibraryInfo_AlbumCompleteness(t *testing.T) {
	ae := ownedAlbumEvent(model.StatusPending)
	it := &itemState{albumEvent: ae}

	complete := it.libraryInfo(lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
		`{"statistics":{"trackFileCount":12,"trackCount":12}}`))
	assert.Equal(t, libFull, complete.status)

	partial := it.libraryInfo(lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
		`{"statistics":{"trackFileCount":5,"trackCount":12}}`))
	assert.Equal(t, libPartial, partial.status)
	assert.Contains(t, partial.label, "partially downloaded 5/12")

	fallbackTotal := it.libraryInfo(lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
		`{"statistics":{"trackFileCount":12,"totalTrackCount":12}}`))
	assert.Equal(t, libFull, fallbackTotal.status)
}

func TestIsLibraryOwned(t *testing.T) {
	t.Run("movie fully in library", func(t *testing.T) {
		it := &itemState{event: ownedMovieEvent(555, model.StatusPending, "")}
		assert.True(t, it.isLibraryOwned(radarrCache(555, true)))
		assert.False(t, it.isLibraryOwned(radarrCache(555, false)))
	})

	t.Run("upgrade offer stays actionable", func(t *testing.T) {
		it := &itemState{event: ownedMovieEvent(555, model.StatusPending, "upgrade: web-dl → physical")}
		assert.False(t, it.isLibraryOwned(radarrCache(555, true)))
	})

	t.Run("downloaded event keeps existing flow", func(t *testing.T) {
		it := &itemState{event: ownedMovieEvent(555, model.StatusDownloaded, "")}
		assert.False(t, it.isLibraryOwned(radarrCache(555, true)))
	})

	t.Run("albums require complete stats", func(t *testing.T) {
		ae := ownedAlbumEvent(model.StatusPending)
		it := &itemState{albumEvent: ae}
		assert.True(t, it.isLibraryOwned(lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
			`{"statistics":{"trackFileCount":10,"trackCount":10}}`)))
		assert.False(t, it.isLibraryOwned(lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
			`{"statistics":{"trackFileCount":2,"trackCount":10}}`)))
	})

	t.Run("books excluded", func(t *testing.T) {
		it := &itemState{bookEvent: &db.EventWithBook{
			Book:   &model.Book{ID: 1, HardcoverID: 77, Title: "Book"},
			Author: &model.Author{ID: 1, Name: "Author"},
			Event:  &model.BookReleaseEvent{ID: 1, Status: model.StatusPending},
		}}
		cache := map[string]*db.LibraryCache{
			"book-client-hc:77": {Source: "book-client-hc", ExtID: "77", ArrTitle: "Book"},
		}
		assert.Equal(t, libFull, it.libraryInfo(cache).status)
		assert.False(t, it.isLibraryOwned(cache))
	})
}

func TestOwnedMovieKeysNoopAndStatusUnchanged(t *testing.T) {
	d := openReviewTestDB(t)
	ctx := context.Background()

	tid, err := d.UpsertTitle(ctx, &model.Title{
		TmdbID: 555, Title: "Owned Movie", Year: 2026, MediaType: model.MediaTypeMovie,
	})
	require.NoError(t, err)
	eid, err := d.CreateReleaseEvent(ctx, &model.ReleaseEvent{
		TitleID: tid, Source: "test", Status: model.StatusPending,
		ReleaseType: model.ReleasePhysical,
	})
	require.NoError(t, err)

	ev := ownedMovieEvent(555, model.StatusPending, "")
	ev.Title.ID = tid
	ev.Event.ID = eid
	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{ev}, nil, nil, d, "off", 2026, 35, "", model.BookFormatBoth)
	require.NoError(t, err)
	tui.libraryCache = radarrCache(555, true)

	require.NotNil(t, tui.currentItem())
	assert.False(t, tui.needsDecision(tui.currentItem()))

	tui.approveCurrent()
	assert.Equal(t, decisionNone, tui.items[0].decision)
	assert.Contains(t, tui.flashMsg, "Already in library")

	tui.rejectCurrent()
	assert.Equal(t, decisionNone, tui.items[0].decision)
	assert.Contains(t, tui.flashMsg, "Already in library")

	tui.undecideCurrent()
	assert.Equal(t, decisionNone, tui.items[0].decision)
	assert.Contains(t, tui.flashMsg, "Already in library")

	approved, rejected, pending, downloaded := tui.Counts()
	assert.Equal(t, 0, approved)
	assert.Equal(t, 0, rejected)
	assert.Equal(t, 0, pending)
	assert.Equal(t, 1, downloaded)

	content := tui.buildReviewContent()
	assert.Contains(t, content, "⊘")
	assert.Contains(t, content, "Already in library")

	confirm := tui.buildConfirmContent()
	assert.Contains(t, confirm, "── Already in library ──")
	assert.Contains(t, confirm, "Owned Movie")
	assert.NotContains(t, confirm, "still undecided")

	require.NoError(t, tui.saveDecisions())
	got, err := d.GetReleaseEventWithTitle(ctx, eid)
	require.NoError(t, err)
	assert.Equal(t, model.StatusPending, got.Event.Status, "library-owned item must keep its DB status")
}

func TestUpgradeOfferRemainsActionable(t *testing.T) {
	d := openReviewTestDB(t)
	ev := ownedMovieEvent(555, model.StatusPending, "upgrade: web-dl → physical")
	tui, err := NewReviewTUIWithEvents([]db.EventWithTitle{ev}, nil, nil, d, "off", 2026, 35, "", model.BookFormatBoth)
	require.NoError(t, err)
	tui.libraryCache = radarrCache(555, true)

	tui.approveCurrent()
	assert.Equal(t, decisionApproved, tui.items[0].decision)
	assert.Empty(t, tui.flashMsg)
	approved, _, pending, _ := tui.Counts()
	assert.Equal(t, 1, approved)
	assert.Equal(t, 0, pending)
}

func TestOwnedAlbumKeysNoopAndModeFilter(t *testing.T) {
	d := openReviewTestDB(t)
	ae := ownedAlbumEvent(model.StatusPending)
	tui, err := NewReviewTUIWithEvents(nil, []db.EventWithAlbumRelease{*ae}, nil, d, "off", 2026, 35, "", model.BookFormatBoth)
	require.NoError(t, err)
	tui.libraryCache = lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
		`{"statistics":{"trackFileCount":10,"trackCount":10}}`)

	tui.approveCurrent()
	assert.Equal(t, decisionNone, tui.items[0].decision)
	assert.Contains(t, tui.flashMsg, "Already in library")

	content := tui.buildReviewContent()
	assert.Contains(t, content, "⊘")
	assert.Contains(t, content, "Already in library")

	// Undecided filter must hide owned items too.
	tui.filterUndecided = true
	tui.rebuildFiltered()
	assert.Empty(t, tui.filtered)
}

func TestPartialAlbumRemainsActionable(t *testing.T) {
	d := openReviewTestDB(t)
	ae := ownedAlbumEvent(model.StatusPending)
	tui, err := NewReviewTUIWithEvents(nil, []db.EventWithAlbumRelease{*ae}, nil, d, "off", 2026, 35, "", model.BookFormatBoth)
	require.NoError(t, err)
	tui.libraryCache = lidarrCache(ae.Release.MBID, ae.Release.ArtistMBID,
		`{"statistics":{"trackFileCount":2,"trackCount":10}}`)

	tui.approveCurrent()
	assert.Equal(t, decisionApproved, tui.items[0].decision)
	assert.Empty(t, tui.flashMsg)
}
