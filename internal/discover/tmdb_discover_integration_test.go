//go:build integration

package discover

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTMDBDiscoverDiggerDigitalWindowLive verifies the regression behind
// Digger: a movie whose theatrical release is 2026-09-28 but whose digital
// release is 2026-12-29 must not appear in the September discover window.
func TestTMDBDiscoverDiggerDigitalWindowLive(t *testing.T) {
	key := os.Getenv("WMDL_TMDB_API_KEY")
	if key == "" {
		key = os.Getenv("TMDB_API_KEY")
	}
	if key == "" {
		t.Skip("set WMDL_TMDB_API_KEY to run live TMDB tests")
	}

	c := NewTMDBClient(key, "")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sep, err := c.DiscoverStreamingMovies(ctx, "2026-09-23", "2026-09-29", "", 2025)
	require.NoError(t, err)
	assert.False(t, containsStreamingTMDBID(sep, 1248832),
		"Digger's digital release is not in the Sep 23-29 window")

	dec, err := c.DiscoverStreamingMovies(ctx, "2026-12-23", "2026-12-29", "", 2025)
	require.NoError(t, err)
	assert.True(t, containsStreamingTMDBID(dec, 1248832),
		"Digger's US digital release is 2026-12-29")

	for _, item := range append(sep, dec...) {
		if item.Year > 0 {
			assert.GreaterOrEqual(t, item.Year, 2025, "age floor excludes catalog re-releases: %s", item.Title)
		}
	}
}

func containsStreamingTMDBID(items []StreamingItem, id int) bool {
	for _, item := range items {
		if item.TMDBID == id {
			return true
		}
	}
	return false
}
