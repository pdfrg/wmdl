package discover

import (
	"context"
	"fmt"
	"time"

	"github.com/pdfrg/wmdl/internal/model"
)

type TMDBDiscoverProvider struct {
	client          *TMDBClient
	targetYear      int
	targetWeek      int
	hasTargetWeek   bool
	mediaTypeFilter model.MediaType
	region          string
	minReleaseYear  int
}

var (
	_ ReleaseProvider = (*TMDBDiscoverProvider)(nil)
	_ WeekSettable    = (*TMDBDiscoverProvider)(nil)
)

func NewTMDBDiscoverProvider(client *TMDBClient) *TMDBDiscoverProvider {
	return &TMDBDiscoverProvider{client: client}
}

func (t *TMDBDiscoverProvider) Name() string {
	return "tmdb-discover"
}

func (t *TMDBDiscoverProvider) SetMediaTypeFilter(mt model.MediaType) {
	t.mediaTypeFilter = mt
}

func (t *TMDBDiscoverProvider) SetWeekRange(year, week int) {
	t.targetYear = year
	t.targetWeek = week
	t.hasTargetWeek = true
}

// SetRegion restricts TMDB digital release matching to one ISO 3166-1
// country. Empty means any country.
func (t *TMDBDiscoverProvider) SetRegion(region string) {
	t.region = region
}

// SetMinReleaseYear drops titles whose original release is older than the
// given year. 0 disables the floor.
func (t *TMDBDiscoverProvider) SetMinReleaseYear(year int) {
	t.minReleaseYear = year
}

func (t *TMDBDiscoverProvider) Scrape() ([]ScrapedItem, error) {
	var streamTue time.Time

	if t.hasTargetWeek {
		streamTue = tuesdayOfISOWeek(t.targetYear, t.targetWeek)
	} else {
		now := time.Now()
		streamTue = mostRecentTuesday(now)
	}
	streamStart := streamTue.AddDate(0, 0, -6) // previous Wednesday
	streamEnd := streamTue                     // this Tuesday

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var items []ScrapedItem

	startStr := streamStart.Format("2006-01-02")
	endStr := streamEnd.Format("2006-01-02")

	// Discover movies
	if t.mediaTypeFilter == "" || t.mediaTypeFilter == model.MediaTypeMovie {
		movies, err := t.client.DiscoverStreamingMovies(ctx, startStr, endStr, t.region, t.minReleaseYear)
		if err != nil {
			return nil, fmt.Errorf("discovering streaming movies: %w", err)
		}
		for _, m := range movies {
			items = append(items, ScrapedItem{
				Title:       m.Title,
				Year:        m.Year,
				TmdbID:      m.TMDBID,
				MediaType:   model.MediaTypeMovie,
				ReleaseType: model.ReleaseStreaming,
				ReleaseDate: m.Date,
				Source:      "tmdb-discover",
				WindowStart: startStr,
				WindowEnd:   endStr,
			})
		}
	}

	// Discover TV
	if t.mediaTypeFilter == "" || t.mediaTypeFilter == model.MediaTypeTV {
		tvshows, err := t.client.DiscoverStreamingTV(ctx, startStr, endStr)
		if err != nil {
			return nil, fmt.Errorf("discovering streaming tv: %w", err)
		}
		for _, t := range tvshows {
			items = append(items, ScrapedItem{
				Title:       t.Title,
				Year:        t.Year,
				TmdbID:      t.TMDBID,
				MediaType:   model.MediaTypeTV,
				ReleaseType: model.ReleaseStreaming,
				ReleaseDate: t.Date,
				Source:      "tmdb-discover",
				WindowStart: startStr,
				WindowEnd:   endStr,
			})
		}
	}

	return items, nil
}
