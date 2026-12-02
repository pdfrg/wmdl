package discover

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withTMDBBase points the package's TMDB base URL at a test server.
func withTMDBBase(t *testing.T, base string) {
	t.Helper()
	old := tmdbBase
	tmdbBase = base
	t.Cleanup(func() { tmdbBase = old })
}

func TestDiscoverStreamingMoviesQueryAndPagination(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/discover/movie", r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "2026-11-18", q.Get("release_date.gte"))
		assert.Equal(t, "2026-11-24", q.Get("release_date.lte"))
		assert.Equal(t, "4", q.Get("with_release_type"))
		assert.Equal(t, "2025-01-01", q.Get("primary_release_date.gte"), "catalog age floor")
		assert.Empty(t, q.Get("primary_release_date.lte"))
		assert.Equal(t, "US", q.Get("region"), "region normalized to uppercase")
		assert.Equal(t, "popularity.desc", q.Get("sort_by"))
		assert.Equal(t, "20", q.Get("vote_count.gte"))

		pages = append(pages, q.Get("page"))
		page, _ := strconv.Atoi(q.Get("page"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"page":        page,
			"total_pages": 2,
			"results": []map[string]any{
				{"id": 100 + page, "title": "Digital Movie", "release_date": "2026-10-28", "vote_average": 7.1},
			},
		})
	}))
	defer srv.Close()
	withTMDBBase(t, srv.URL)

	c := NewTMDBClient("test-key", "")
	items, err := c.DiscoverStreamingMovies(context.Background(), "2026-11-18", "2026-11-24", "us", 2025)
	require.NoError(t, err)

	assert.Equal(t, []string{"1", "2"}, pages, "paginate until total_pages")
	require.Len(t, items, 2)
	assert.Equal(t, "Digital Movie", items[0].Title)
	assert.Equal(t, 2026, items[0].Year)
	assert.Equal(t, "movie", items[0].MediaType)
}

func TestDiscoverStreamingMoviesWithoutRegionOrAgeFloor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Empty(t, q.Get("primary_release_date.gte"), "0 disables the age floor")
		assert.Empty(t, q.Get("region"), "empty region keeps any-country matching")
		_ = json.NewEncoder(w).Encode(map[string]any{"page": 1, "total_pages": 1, "results": []any{}})
	}))
	defer srv.Close()
	withTMDBBase(t, srv.URL)

	c := NewTMDBClient("test-key", "")
	_, err := c.DiscoverStreamingMovies(context.Background(), "2026-11-18", "2026-11-24", "", 0)
	require.NoError(t, err)
}

func TestDiscoverStreamingTVKeepsPageCap(t *testing.T) {
	var pages []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/discover/tv", r.URL.Path)
		q := r.URL.Query()
		assert.Equal(t, "2026-11-18", q.Get("first_air_date.gte"))
		assert.Equal(t, "2026-11-24", q.Get("first_air_date.lte"))
		pages = append(pages, q.Get("page"))
		page, _ := strconv.Atoi(q.Get("page"))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"page":        page,
			"total_pages": 50, // capped at 3
			"results": []map[string]any{
				{"id": 200 + page, "name": "Show", "first_air_date": "2026-11-20"},
			},
		})
	}))
	defer srv.Close()
	withTMDBBase(t, srv.URL)

	c := NewTMDBClient("test-key", "")
	items, err := c.DiscoverStreamingTV(context.Background(), "2026-11-18", "2026-11-24")
	require.NoError(t, err)

	assert.Equal(t, []string{"1", "2", "3"}, pages)
	assert.Len(t, items, 3)
}

func TestGetMovieDetailsParsesReleaseDates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/movie/1248832", r.URL.Path)
		assert.Equal(t, "release_dates", r.URL.Query().Get("append_to_response"))
		_, _ = w.Write([]byte(`{
			"title":"Digger",
			"release_date":"2026-09-28",
			"release_dates":{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-10-02T00:00:00.000Z","type":3},
					{"release_date":"2026-12-29T00:00:00.000Z","type":4}]}
			]}
		}`))
	}))
	defer srv.Close()
	withTMDBBase(t, srv.URL)

	c := NewTMDBClient("test-key", "")
	details, err := c.GetMovieDetails(context.Background(), 1248832)
	require.NoError(t, err)
	require.NotNil(t, details.ReleaseDates)

	sepStart := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	sepEnd := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
	_, ok := digitalReleaseInWindow(details.ReleaseDates, sepStart, sepEnd)
	assert.False(t, ok, "theatrical date must not count as a digital release")

	decStart := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	decEnd := time.Date(2026, 12, 29, 0, 0, 0, 0, time.UTC)
	d, ok := digitalReleaseInWindow(details.ReleaseDates, decStart, decEnd)
	require.True(t, ok)
	assert.Equal(t, "2026-12-29", d.Format("2006-01-02"))
}

func TestDigitalReleaseInWindow(t *testing.T) {
	sepStart := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	sepEnd := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name    string
		payload string
		start   time.Time
		end     time.Time
		want    string
		wantOK  bool
	}{
		{
			name: "digger digital after window",
			payload: `{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-10-02T00:00:00.000Z","type":3},
					{"release_date":"2026-12-29T00:00:00.000Z","type":4}]}
			]}`,
			start: sepStart, end: sepEnd,
			wantOK: false,
		},
		{
			name: "digital inside window",
			payload: `{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-09-25T00:00:00.000Z","type":4}]}
			]}`,
			start: sepStart, end: sepEnd,
			want: "2026-09-25", wantOK: true,
		},
		{
			name: "earliest in window across countries",
			payload: `{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-09-28T00:00:00.000Z","type":4}]},
				{"iso_3166_1":"DE","release_dates":[
					{"release_date":"2026-09-24T00:00:00.000Z","type":4}]}
			]}`,
			start: sepStart, end: sepEnd,
			want: "2026-09-24", wantOK: true,
		},
		{
			name: "physical and theatrical ignored",
			payload: `{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-09-25T00:00:00.000Z","type":3},
					{"release_date":"2026-09-26T00:00:00.000Z","type":5}]}
			]}`,
			start: sepStart, end: sepEnd,
			wantOK: false,
		},
		{
			name: "fallback to latest digital before window",
			payload: `{"results":[
				{"iso_3166_1":"US","release_dates":[
					{"release_date":"2026-09-10T00:00:00.000Z","type":4},
					{"release_date":"2026-09-20T00:00:00.000Z","type":4}]}
			]}`,
			start: sepStart, end: sepEnd,
			want: "2026-09-20", wantOK: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rd := mustReleaseDates(t, tt.payload)
			got, ok := digitalReleaseInWindow(rd, tt.start, tt.end)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.want, got.Format("2006-01-02"))
			}
		})
	}

	assert.False(t, func() bool {
		_, ok := digitalReleaseInWindow(nil, sepStart, sepEnd)
		return ok
	}(), "nil release dates")
}
