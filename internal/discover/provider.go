package discover

import (
	"time"

	"github.com/pdfrg/wmdl/internal/model"
)

func isoWeekToDate(year, week int) time.Time {
	jan4 := time.Date(year, 1, 4, 0, 0, 0, 0, time.UTC)
	dayOffset := (int(jan4.Weekday()) - 1 + 7) % 7
	week1Monday := jan4.AddDate(0, 0, -dayOffset)
	return week1Monday.AddDate(0, 0, 7*(week-1))
}

func tuesdayOfISOWeek(year, week int) time.Time {
	monday := isoWeekToDate(year, week)
	return monday.AddDate(0, 0, 1)
}

type ReleaseProvider interface {
	Name() string
	Scrape() ([]ScrapedItem, error)
}

// FailureKeyed is implemented by providers whose per-instance failures should
// be attributed separately (e.g. FlixPatrol movie vs tv). FailureKey returns
// the notification source label for that instance. Providers without it are
// keyed by Name().
type FailureKeyed interface {
	FailureKey() string
}

type WeekSettable interface {
	SetWeekRange(year, week int)
}

type ScrapedItem struct {
	Title           string
	Year            int
	TmdbID          int
	MediaType       model.MediaType
	ReleaseType     model.ReleaseType
	ReleaseDate     string
	ImdbID          string
	ImdbRating      float64
	RTCriticsScore  float64
	RTAudienceScore float64
	YoutubeViews    int64
	Source          string
	Notes           string
	Overview        string
	USRating        string
	Genres          string
	Networks        string // TV network(s) / movie studio(s), comma-separated (max 3)
	MalID           int

	// WindowStart/WindowEnd bound the 7-day window a provider actually
	// scanned (not necessarily the program week). Used to derive the true
	// release date for lookback-scanned streaming items.
	WindowStart string
	WindowEnd   string

	// Book-specific fields (empty for non-book)
	RatingsCount   int
	ShelvingsCount int

	// Music-specific fields (empty for movie/TV/anime)
	ArtistName      string
	AlbumType       model.AlbumType
	AOTYCriticScore float64
	AOTYCriticCount int
	AOTYUserScore   float64
	AOTYUserCount   int
	AOTYMustHear    bool
	ImageURL        string
	AOTYURL         string
	AllMusicRating  float64
	AllMusicURL     string

	// Filtered marks an item that failed a quality/content cutoff but is still
	// being persisted (status "filtered") so review can show it on demand.
	Filtered     bool
	FilterReason string

	// Anime-specific fields (empty for non-anime)
	AnimeType     string
	AnimeEpisodes int
	AnimeStatus   string
	AnimeMembers  int
	AnimeRank     int
	AnimeSource   string
	AnimeStudio   string
	Themes        string
	Demographics  string
	Streaming     string
}
