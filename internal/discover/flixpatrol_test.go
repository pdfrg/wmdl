package discover

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseFlixRow_AnimeGenre(t *testing.T) {
	tests := []struct {
		name    string
		html    string
		want    bool
		wantTv  bool
		wantMov bool
	}{
		{
			name:   "anime genre detected",
			html:   `<tr class="table-group"><td></td><td><a href="/title/test/"><div class="group-hover:underline"> Test Show </div><div class="flex flex-wrap gap-x-1"><div>TV Show</div><div>Netflix</div><div class="flex gap-x-1"><div class="flex gap-x-1 items-center"><span>Animation</span></div></div><div class="flex gap-x-1"><div class="flex gap-x-1 items-center"><span>Anime</span></div></div></div></a></td></tr>`,
			want:   true,
			wantTv: true,
		},
		{
			name:   "no anime genre",
			html:   `<tr class="table-group"><td></td><td><a href="/title/test/"><div class="group-hover:underline"> Test Show </div><div class="flex flex-wrap gap-x-1"><div>TV Show</div><div>Netflix</div><div class="flex gap-x-1"><div class="flex gap-x-1 items-center"><span>Drama</span></div></div></div></a></td></tr>`,
			want:   false,
			wantTv: true,
		},
		{
			name:   "animation but not anime",
			html:   `<tr class="table-group"><td></td><td><a href="/title/test/"><div class="group-hover:underline"> Test Show </div><div class="flex flex-wrap gap-x-1"><div>TV Show</div><div>Netflix</div><div class="flex gap-x-1"><div class="flex gap-x-1 items-center"><span>Animation</span></div></div></div></a></td></tr>`,
			want:   false,
			wantTv: true,
		},
		{
			name:    "movie with anime genre",
			html:    `<tr class="table-group"><td></td><td><a href="/title/test/"><div class="group-hover:underline"> Test Movie </div><div class="flex flex-wrap gap-x-1"><div>Movie</div><div>Netflix</div><div class="flex gap-x-1"><div class="flex gap-x-1 items-center"><span>Anime</span></div></div></div></a></td></tr>`,
			want:    true,
			wantMov: true,
		},
		{
			name:   "no genre tags at all",
			html:   `<tr class="table-group"><td></td><td><a href="/title/test/"><div class="group-hover:underline"> Test Show </div><div class="flex flex-wrap gap-x-1"><div>TV Show</div><div>Netflix</div></div></a></td></tr>`,
			want:   false,
			wantTv: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := parseFlixRow(tt.html)
			if item.hasAnimeGenre != tt.want {
				t.Errorf("hasAnimeGenre = %v, want %v", item.hasAnimeGenre, tt.want)
			}
			if tt.wantTv && item.MediaType != "tv" {
				t.Errorf("MediaType = %q, want %q", item.MediaType, "tv")
			}
			if tt.wantMov && item.MediaType != "movie" {
				t.Errorf("MediaType = %q, want %q", item.MediaType, "movie")
			}
		})
	}
}

func TestFlixPatrolScrapePage1Failure(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)
	fetchErr := errors.New("page 1 cloudflare challenge")
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		return nil, fetchErr
	}

	_, err := f.Scrape()
	if err == nil {
		t.Fatal("expected error when page 1 fails")
	}
	if !errors.Is(err, fetchErr) && !strings.Contains(err.Error(), "page 1") {
		t.Fatalf("expected page 1 failure wrapped, got: %v", err)
	}
}

func TestFlixPatrolScrapeLaterPageFailureIsTolerated(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)

	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))
	fetchErr := errors.New("page 2 transient failure")
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		switch page {
		case 1:
			return []flixItem{{
				Title:      "Test",
				MediaType:  "movie",
				Date:       streamStart.Format("Jan 2"),
				IMDbRating: 7.5,
			}}, nil
		case 2:
			return nil, fetchErr
		default:
			return []flixItem{{Title: "Old", Date: streamStart.AddDate(0, 0, -8).Format("Jan 2")}}, nil
		}
	}

	items, err := f.Scrape()
	if err != nil {
		t.Fatalf("later-page failure should not abort scrape: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("expected partial items from page 1 despite later-page failure")
	}
}

func TestFlixPatrolScrapePage1EmptyParseRetriesOnce(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)

	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))
	calls := 0
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		calls++
		if page == 1 && calls == 1 {
			return nil, nil // cold-browser empty parse
		}
		if page == 1 {
			return []flixItem{{
				Title:      "Test",
				MediaType:  "movie",
				Date:       streamStart.Format("Jan 2"),
				IMDbRating: 7.5,
			}}, nil
		}
		return nil, nil
	}

	items, err := f.Scrape()
	if err != nil {
		t.Fatalf("retry should recover from page 1 empty parse: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("expected items after page 1 retry")
	}
	if calls != 3 { // page 1, page 1 retry, page 2 (empty → stop)
		t.Fatalf("expected 3 fetch calls, got %d", calls)
	}
}

func TestFlixPatrolScrapePage1PersistentEmptyParseErrors(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)
	f.fetchPageFn = func(_ *FlixPatrolProvider, _ int, _, _ time.Time) ([]flixItem, error) {
		return nil, nil
	}

	_, err := f.Scrape()
	if err == nil {
		t.Fatal("expected error when page 1 stays empty after retry")
	}
	if !strings.Contains(err.Error(), "empty parse") {
		t.Fatalf("expected empty-parse error, got: %v", err)
	}
}

func TestFlixPatrolScrapeRowsOutsideWindowStillSuccess(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)

	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		if page > 1 {
			return nil, nil
		}
		// Non-empty page, but every row is pre-window → 0 in range is legit.
		return []flixItem{{
			Title:      "Old",
			MediaType:  "movie",
			Date:       streamStart.AddDate(0, 0, -1).Format("Jan 2"),
			IMDbRating: 7.5,
		}}, nil
	}

	items, err := f.Scrape()
	if err != nil {
		t.Fatalf("out-of-window rows must not error: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 items, got %d", len(items))
	}
}

func TestFlixPatrolScrapePage1TransientErrorRetries(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)

	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))
	calls := 0
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		if page > 1 {
			return nil, nil
		}
		calls++
		if calls == 1 {
			return nil, context.DeadlineExceeded
		}
		return []flixItem{{
			Title:      "Test",
			MediaType:  "movie",
			Date:       streamStart.Format("Jan 2"),
			IMDbRating: 7.5,
		}}, nil
	}

	items, err := f.Scrape()
	if err != nil {
		t.Fatalf("transient page 1 failure should retry and recover: %v", err)
	}
	if len(items) != 1 || calls != 2 {
		t.Fatalf("expected 1 item after 2 page-1 calls, got %d items / %d calls", len(items), calls)
	}
}

func TestFlixPatrolScrapePage1PersistentErrorFails(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	f.SetWeekRange(2026, 33)

	fetchErr := errors.New("navigation timeout")
	calls := 0
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		calls++
		return nil, fetchErr
	}

	_, err := f.Scrape()
	if !errors.Is(err, fetchErr) {
		t.Fatalf("expected wrapped fetch error, got: %v", err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 page-1 attempts, got %d", calls)
	}
}

func TestFlixPatrolScrapeSharesPageCache(t *testing.T) {
	cache := newFlixPageCache()
	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))

	calls := 0
	fetch := func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		calls++
		if page > 1 {
			return nil, nil
		}
		// Pre-window row makes page 1 stop pagination and populate the cache.
		return []flixItem{{
			Title:      "Old",
			MediaType:  "movie",
			Date:       streamStart.AddDate(0, 0, -1).Format("Jan 2"),
			IMDbRating: 7.5,
		}}, nil
	}

	p1 := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	p1.SetWeekRange(2026, 33)
	p1.SetPageCache(cache)
	p1.fetchPageFn = fetch
	if _, err := p1.Scrape(); err != nil {
		t.Fatalf("p1.Scrape: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 network fetch for p1, got %d", calls)
	}

	p2 := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	p2.SetWeekRange(2026, 33)
	p2.SetPageCache(cache)
	p2.fetchPageFn = fetch
	if _, err := p2.Scrape(); err != nil {
		t.Fatalf("p2.Scrape: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected cached page to avoid extra fetch, got %d total calls", calls)
	}
}

func TestFlixPatrolFailureKeyIncludesMediaType(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", nil)
	if got := f.FailureKey(); got != "flixpatrol" {
		t.Fatalf("unfiltered FailureKey = %q, want flixpatrol", got)
	}
	f.SetMediaTypeFilter("movie")
	if got := f.FailureKey(); got != "flixpatrol movie" {
		t.Fatalf("movie FailureKey = %q, want flixpatrol movie", got)
	}
	f.SetMediaTypeFilter("tv")
	if got := f.FailureKey(); got != "flixpatrol tv" {
		t.Fatalf("tv FailureKey = %q, want flixpatrol tv", got)
	}
}

func TestFlixPatrolScrapePacesBetweenPages(t *testing.T) {
	f := NewFlixPatrolProvider("http://127.0.0.1:9222", context.Background())
	f.SetWeekRange(2026, 33)

	streamTue := truncateToDay(tuesdayOfISOWeek(2026, 33))
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))
	var paced []int
	f.paceFn = func(page int) { paced = append(paced, page) }
	f.fetchPageFn = func(_ *FlixPatrolProvider, page int, _, _ time.Time) ([]flixItem, error) {
		if page > 1 {
			return nil, nil
		}
		return []flixItem{{
			Title:      "Test",
			MediaType:  "movie",
			Date:       streamStart.Format("Jan 2"),
			IMDbRating: 7.5,
		}}, nil
	}

	if _, err := f.Scrape(); err != nil {
		t.Fatalf("Scrape: %v", err)
	}
	// Paced once before page 2, never before page 1.
	if len(paced) != 1 || paced[0] != 2 {
		t.Fatalf("expected pace before page 2 only, got %v", paced)
	}
}
