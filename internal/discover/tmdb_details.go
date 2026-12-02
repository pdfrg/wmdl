package discover

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type TMDBDiscoverResult struct {
	Page    int `json:"page"`
	Results []struct {
		ID           int     `json:"id"`
		Title        string  `json:"title,omitempty"`
		Name         string  `json:"name,omitempty"`
		ReleaseDate  string  `json:"release_date,omitempty"`
		FirstAirDate string  `json:"first_air_date,omitempty"`
		VoteAverage  float64 `json:"vote_average"`
		Overview     string  `json:"overview"`
		GenreIDs     []int   `json:"genre_ids"`
	} `json:"results"`
	TotalPages int `json:"total_pages"`
}

type StreamingItem struct {
	TMDBID    int
	Title     string
	Year      int
	MediaType string
	Rating    float64
	Date      string
}

type TMDBTVSeason struct {
	SeasonNumber int    `json:"season_number"`
	AirDate      string `json:"air_date"`
	EpisodeCount int    `json:"episode_count"`
}

// TMDB release types from /movie/{id}/release_dates.
const (
	tmdbReleasePremiere          = 1
	tmdbReleaseTheatricalLimited = 2
	tmdbReleaseTheatrical        = 3
	tmdbReleaseDigital           = 4
	tmdbReleasePhysical          = 5
	tmdbReleaseTV                = 6
)

// TMDBReleaseDates is a subset of /movie/{id}/release_dates.
type TMDBReleaseDates struct {
	Results []struct {
		ISO31661     string `json:"iso_3166_1"`
		ReleaseDates []struct {
			ReleaseDate string `json:"release_date"`
			Type        int    `json:"type"`
		} `json:"release_dates"`
	} `json:"results"`
}

// GetMovieReleaseDates fetches theatrical/digital/physical release dates.
func (c *TMDBClient) GetMovieReleaseDates(ctx context.Context, tmdbID int) (*TMDBReleaseDates, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/movie/%d/release_dates", tmdbBase, tmdbID), nil)
	if err != nil {
		return nil, err
	}
	c.setAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB release dates: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB release dates returned %d", resp.StatusCode)
	}
	var rd TMDBReleaseDates
	if err := json.NewDecoder(resp.Body).Decode(&rd); err != nil {
		return nil, err
	}
	return &rd, nil
}

// earliestHomeRelease returns the earliest digital/physical/TV release date
// across all countries, or false when TMDB lists none.
func earliestHomeRelease(rd *TMDBReleaseDates) (time.Time, bool) {
	var best time.Time
	found := false
	for _, c := range rd.Results {
		for _, r := range c.ReleaseDates {
			if r.Type != tmdbReleaseDigital && r.Type != tmdbReleasePhysical && r.Type != tmdbReleaseTV {
				continue
			}
			ds := r.ReleaseDate
			if len(ds) < 10 {
				continue
			}
			d, err := time.Parse("2006-01-02", ds[:10])
			if err != nil {
				continue
			}
			if !found || d.Before(best) {
				best, found = d, true
			}
		}
	}
	return best, found
}

// hasCinemaRelease reports whether TMDB lists any premiere or theatrical
// release for the movie.
func hasCinemaRelease(rd *TMDBReleaseDates) bool {
	for _, c := range rd.Results {
		for _, r := range c.ReleaseDates {
			if r.Type == tmdbReleasePremiere || r.Type == tmdbReleaseTheatricalLimited || r.Type == tmdbReleaseTheatrical {
				return true
			}
		}
	}
	return false
}

// flixStreamingGrace is how far past FlixPatrol's claimed streaming date a
// TMDB home release may fall while still counting as corroboration
// (covers metadata lag and early drops).
const flixStreamingGrace = 3 * 24 * time.Hour

// flixStreamingPlausible reports whether TMDB release data corroborates a
// FlixPatrol "new to streaming" claim dated claimedDate (YYYY-MM-DD).
// Fail-open: unparseable dates, missing TMDB data, or no cinema record all
// return true so genuinely-streaming titles are never dropped on metadata
// gaps. Returns false only when TMDB positively shows a cinema release
// with no home (digital/physical/TV) release within the grace window —
// i.e. a theatrical-only title like Spider-Man: Brand New Day (listed by
// FlixPatrol on Jul 28, theatrical Jul 31, digital Sep 29).
func flixStreamingPlausible(rd *TMDBReleaseDates, claimedDate string) bool {
	claimed, err := time.Parse("2006-01-02", claimedDate)
	if err != nil || rd == nil {
		return true
	}
	home, ok := earliestHomeRelease(rd)
	if ok && !home.After(claimed.Add(flixStreamingGrace)) {
		return true
	}
	if !hasCinemaRelease(rd) {
		return true
	}
	return false
}

func (s *TMDBTVSeason) AirDatePassed() bool {
	if s.AirDate == "" {
		return false
	}
	return s.AirDate <= time.Now().Format("2006-01-02")
}

// TMDBNetwork is a TV network from /tv/{id} (e.g. Netflix, HBO).
type TMDBNetwork struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// TMDBCompany is a production company from /movie/{id}
// (e.g. A24, Warner Bros.).
type TMDBCompany struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// joinTMDBNames joins up to maxNames names with ", " (cap at 3 keeps
// review/notification lines readable).
func joinTMDBNames(names []string, maxNames int) string {
	if len(names) > maxNames {
		names = names[:maxNames]
	}
	return strings.Join(names, ", ")
}

// NetworkNames returns the TV network names, capped at 3.
func (d *TMDBDetails) NetworkNames() string {
	names := make([]string, 0, len(d.Networks))
	for _, n := range d.Networks {
		if n.Name != "" {
			names = append(names, n.Name)
		}
	}
	return joinTMDBNames(names, 3)
}

// StudioNames returns the movie production company names, capped at 3.
func (d *TMDBDetails) StudioNames() string {
	names := make([]string, 0, len(d.ProductionCompanies))
	for _, c := range d.ProductionCompanies {
		if c.Name != "" {
			names = append(names, c.Name)
		}
	}
	return joinTMDBNames(names, 3)
}

type TMDBDetails struct {
	Title               string        `json:"title,omitempty"`
	Name                string        `json:"name,omitempty"`
	ReleaseDate         string        `json:"release_date,omitempty"`
	FirstAirDate        string        `json:"first_air_date,omitempty"`
	Overview            string        `json:"overview"`
	Networks            []TMDBNetwork `json:"networks,omitempty"`
	ProductionCompanies []TMDBCompany `json:"production_companies,omitempty"`
	Genres              []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"genres"`
	Runtime             int      `json:"runtime"`
	VoteAverage         float64  `json:"vote_average"`
	IMDbID              string   `json:"imdb_id,omitempty"`
	OriginalLanguage    string   `json:"original_language"`
	OriginCountry       []string `json:"origin_country"`
	BelongsToCollection *struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"belongs_to_collection"`
	Seasons      []TMDBTVSeason    `json:"seasons,omitempty"`
	PosterPath   string            `json:"poster_path"`
	ReleaseDates *TMDBReleaseDates `json:"release_dates,omitempty"`
}

func (d *TMDBDetails) DisplayTitle() string {
	if d.Title != "" {
		return d.Title
	}
	return d.Name
}

func (d *TMDBDetails) DisplayYear() int {
	date := d.ReleaseDate
	if date == "" {
		date = d.FirstAirDate
	}
	if len(date) >= 4 {
		var y int
		_, _ = fmt.Sscanf(date[:4], "%d", &y)
		return y
	}
	return 0
}

type TMDBCollectionPart struct {
	ID          int    `json:"id"`
	Title       string `json:"title"`
	ReleaseDate string `json:"release_date"`
}

type TMDBCollection struct {
	ID    int                  `json:"id"`
	Name  string               `json:"name"`
	Parts []TMDBCollectionPart `json:"parts"`
}

type TMDBContentRatings struct {
	Results []struct {
		Iso3166_1 string `json:"iso_3166_1"`
		Rating    string `json:"rating"`
	} `json:"results"`
}

type TMDBReleaseDateResult struct {
	Results []TMDBReleaseDateEntry `json:"results"`
}

type TMDBReleaseDateEntry struct {
	Iso3166_1    string            `json:"iso_3166_1"`
	ReleaseDates []TMDBReleaseDate `json:"release_dates"`
}

type TMDBReleaseDate struct {
	Certification string `json:"certification"`
	Type          int    `json:"type"`
}

func (c *TMDBClient) DiscoverStreamingMovies(ctx context.Context, startDate, endDate, region string, minReleaseYear int) ([]StreamingItem, error) {
	u, _ := url.Parse(tmdbBase + "/discover/movie")
	q := u.Query()
	// Filter by the actual digital (streaming) release date, not the
	// theatrical primary release date. Without this, a theatrical-only movie
	// whose cinema date falls in the window is misreported as streaming.
	q.Set("release_date.gte", startDate)
	q.Set("release_date.lte", endDate)
	q.Set("with_release_type", "4") // 4 = digital
	// Drop catalog re-releases: TMDB records old films newly added to a
	// streaming service (often in a single country) as a fresh digital date.
	if minReleaseYear > 0 {
		q.Set("primary_release_date.gte", fmt.Sprintf("%d-01-01", minReleaseYear))
	}
	if region != "" {
		q.Set("region", strings.ToUpper(region))
	}
	q.Set("sort_by", "popularity.desc")
	q.Set("vote_count.gte", "20")
	u.RawQuery = q.Encode()

	return c.discoverStream(ctx, u, "movie", 0)
}

func (c *TMDBClient) DiscoverStreamingTV(ctx context.Context, startDate, endDate string) ([]StreamingItem, error) {
	u, _ := url.Parse(tmdbBase + "/discover/tv")
	q := u.Query()
	q.Set("first_air_date.gte", startDate)
	q.Set("first_air_date.lte", endDate)
	q.Set("sort_by", "popularity.desc")
	q.Set("vote_count.gte", "20")
	u.RawQuery = q.Encode()

	return c.discoverStream(ctx, u, "tv", 3)
}

// maxDiscoverPages is a sanity guard against a runaway pagination loop.
const maxDiscoverPages = 100

// discoverStream paginates a TMDB discover endpoint. maxPages <= 0 means
// paginate until TMDB reports the last page (bounded by maxDiscoverPages).
func (c *TMDBClient) discoverStream(ctx context.Context, u *url.URL, mediaType string, maxPages int) ([]StreamingItem, error) {
	var items []StreamingItem

	for page := 1; page <= maxDiscoverPages; page++ {
		if maxPages > 0 && page > maxPages {
			break
		}
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, err
		}

		q := u.Query()
		q.Set("page", fmt.Sprintf("%d", page))
		u.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		c.setAuth(req)

		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return nil, fmt.Errorf("TMDB discover returned %d", resp.StatusCode)
		}

		var result TMDBDiscoverResult
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return nil, err
		}

		for _, r := range result.Results {
			title := r.Title
			if title == "" {
				title = r.Name
			}
			date := r.ReleaseDate
			if date == "" {
				date = r.FirstAirDate
			}
			year := 0
			if len(date) >= 4 {
				_, _ = fmt.Sscanf(date[:4], "%d", &year)
			}

			items = append(items, StreamingItem{
				TMDBID:    r.ID,
				Title:     title,
				Year:      year,
				MediaType: mediaType,
				Rating:    r.VoteAverage,
				Date:      date,
			})
		}

		if page >= result.TotalPages {
			break
		}
	}

	return items, nil
}

// digitalReleaseInWindow returns the earliest digital (type 4) release date
// that falls within [start, end] (inclusive), across all countries. When no
// digital date lands in the window, it returns the latest digital date on or
// before end, or false when none exists.
func digitalReleaseInWindow(rd *TMDBReleaseDates, start, end time.Time) (time.Time, bool) {
	if rd == nil {
		return time.Time{}, false
	}
	var inWindow, beforeEnd time.Time
	var haveIn, haveBefore bool
	for _, c := range rd.Results {
		for _, r := range c.ReleaseDates {
			if r.Type != tmdbReleaseDigital {
				continue
			}
			ds := r.ReleaseDate
			if len(ds) < 10 {
				continue
			}
			d, err := time.Parse("2006-01-02", ds[:10])
			if err != nil {
				continue
			}
			if !d.Before(start) && !d.After(end) {
				if !haveIn || d.Before(inWindow) {
					inWindow, haveIn = d, true
				}
				continue
			}
			if !d.After(end) && (!haveBefore || d.After(beforeEnd)) {
				beforeEnd, haveBefore = d, true
			}
		}
	}
	if haveIn {
		return inWindow, true
	}
	return beforeEnd, haveBefore
}

func (c *TMDBClient) GetCollection(ctx context.Context, collectionID int) (*TMDBCollection, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/collection/%d", tmdbBase, collectionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.setAuth(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB collection: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB collection returned %d", resp.StatusCode)
	}
	var coll TMDBCollection
	if err := json.NewDecoder(resp.Body).Decode(&coll); err != nil {
		return nil, err
	}
	return &coll, nil
}

func (c *TMDBClient) GetMovieDetails(ctx context.Context, tmdbID int) (*TMDBDetails, error) {
	// append_to_response reuses this call to fetch release dates for free.
	return c.getDetails(ctx, fmt.Sprintf("%s/movie/%d?append_to_response=release_dates", tmdbBase, tmdbID))
}

func (c *TMDBClient) GetTVDetails(ctx context.Context, tmdbID int) (*TMDBDetails, error) {
	return c.getDetails(ctx, fmt.Sprintf("%s/tv/%d", tmdbBase, tmdbID))
}

func (c *TMDBClient) getDetails(ctx context.Context, url string) (*TMDBDetails, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c.setAuth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching TMDB details: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("TMDB details returned %d", resp.StatusCode)
	}

	var details TMDBDetails
	if err := json.NewDecoder(resp.Body).Decode(&details); err != nil {
		return nil, err
	}
	return &details, nil
}

func (c *TMDBClient) GetTVRating(ctx context.Context, tmdbID int) string {
	if err := c.limiter.Wait(ctx); err != nil {
		return ""
	}

	path := fmt.Sprintf("%s/tv/%d/content_ratings", tmdbBase, tmdbID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return ""
	}
	c.setAuth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var result TMDBContentRatings
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return ""
	}

	for _, r := range result.Results {
		if r.Iso3166_1 == "US" && r.Rating != "" {
			return r.Rating
		}
	}
	return ""
}

func (c *TMDBClient) GetUSCertification(ctx context.Context, tmdbID int, mediaType string) string {
	if err := c.limiter.Wait(ctx); err != nil {
		return ""
	}

	path := fmt.Sprintf("%s/%s/%d/release_dates", tmdbBase, mediaType, tmdbID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return ""
	}
	c.setAuth(req)

	resp, err := c.http.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return ""
	}

	var result TMDBReleaseDateResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return ""
	}

	for _, entry := range result.Results {
		if entry.Iso3166_1 == "US" {
			for _, rd := range entry.ReleaseDates {
				if rd.Certification != "" {
					return rd.Certification
				}
			}
		}
	}
	return ""
}
