package discover

import (
	"context"
	"fmt"
	"html"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/chromedp"
	"github.com/rs/zerolog/log"

	"github.com/pdfrg/wmdl/internal/model"
)

type FlixPatrolProvider struct {
	debugURL        string
	allocCtx        context.Context
	targetYear      int
	targetWeek      int
	hasTargetWeek   bool
	mediaTypeFilter model.MediaType
	fetchPageFn     func(f *FlixPatrolProvider, page int, windowStart, windowEnd time.Time) ([]flixItem, error)
	paceFn          func(page int)
	retryWaitFn     func(attempt int)
	pageCache       *flixPageCache
	// paceFn pauses briefly before each page load after the first so we
	// don't strobe the site with back-to-back navigations.
}

// flixPageCache shares parsed pages across FlixPatrol providers in one run.
// Movie (1-week lookback) and TV (8-week lookback) both start at page 1, so
// without this every page they overlap is fetched twice from Cloudflare.
type flixPageCache struct {
	mu    sync.Mutex
	pages map[int][]flixItem
}

func newFlixPageCache() *flixPageCache {
	return &flixPageCache{pages: make(map[int][]flixItem)}
}

func (c *flixPageCache) get(page int) ([]flixItem, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	items, ok := c.pages[page]
	return items, ok
}

func (c *flixPageCache) set(page int, items []flixItem) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pages[page] = append([]flixItem(nil), items...)
}

func (f *FlixPatrolProvider) SetPageCache(c *flixPageCache) {
	f.pageCache = c
}

var (
	_ ReleaseProvider = (*FlixPatrolProvider)(nil)
	_ WeekSettable    = (*FlixPatrolProvider)(nil)
	_ FailureKeyed    = (*FlixPatrolProvider)(nil)
)

func NewFlixPatrolProvider(debugURL string, allocCtx context.Context) *FlixPatrolProvider {
	return &FlixPatrolProvider{
		debugURL:    debugURL,
		allocCtx:    allocCtx,
		fetchPageFn: (*FlixPatrolProvider).fetchPage,
	}
}

func (f *FlixPatrolProvider) Name() string {
	return "flixpatrol"
}

func (f *FlixPatrolProvider) SetMediaTypeFilter(mt model.MediaType) {
	f.mediaTypeFilter = mt
}

func (f *FlixPatrolProvider) SetWeekRange(year, week int) {
	f.targetYear = year
	f.targetWeek = week
	f.hasTargetWeek = true
}

// FailureKey scopes scrape failures to the media type this instance filters,
// so a movie failure doesn't annotate the successful TV FlixPatrol source (or
// vice versa). Generic browser-unavailable failures still use "flixpatrol".
func (f *FlixPatrolProvider) FailureKey() string {
	if f.mediaTypeFilter != "" {
		return "flixpatrol " + string(f.mediaTypeFilter)
	}
	return "flixpatrol"
}

type flixItem struct {
	Date          string
	Title         string
	Year          int
	MediaType     model.MediaType
	IMDbRating    float64
	YoutubeView   int64
	hasAnimeGenre bool
}

var (
	flixDatePat     = regexp.MustCompile(`text-sm sm:text-base">([^<]+)`)
	flixTitlePat    = regexp.MustCompile(`group-hover:underline">\s*([^<]+?)\s*</div>`)
	flixIMDbPat     = regexp.MustCompile(`(\d+\.\d+)/10`)
	flixYTViewsPat  = regexp.MustCompile(`title="([\d,]+) views"`)
	flixTVPat       = regexp.MustCompile(`TV Show`)
	flixMoviePat    = regexp.MustCompile(`Movie`)
	flixTitleYear   = regexp.MustCompile(`\((\d{4})\)`)
	flixPremierePat = regexp.MustCompile(`title="Premiere">\s*<div>\s*<span[^>]*>\d{2}/\d{2}/</span>(\d{4})`)
	flixAnimePat    = regexp.MustCompile(`<span>Anime</span>`)
)

func (f *FlixPatrolProvider) Scrape() ([]ScrapedItem, error) {
	var streamTue time.Time
	if f.hasTargetWeek {
		streamTue = tuesdayOfISOWeek(f.targetYear, f.targetWeek)
	} else {
		now := time.Now()
		streamTue = mostRecentTuesday(now)
	}
	streamTue = truncateToDay(streamTue)
	streamStart := truncateToDay(streamTue.AddDate(0, 0, -6))

	startStr := streamStart.Format("Jan 2")
	endStr := streamTue.Format("Jan 2")
	log.Info().Msgf("FlixPatrol target: %s – %s", startStr, endStr)

	// Pacing/retry defaults turn on only when a real browser is attached
	// (allocCtx non-nil) so unit tests with stubbed fetchPageFn stay fast.
	// Each page gets a fresh tab: sharing one tab across navigations made
	// every Navigate wait ~2min for the full page load event (Cloudflare
	// tarpitting the reused session), while fresh tabs load fast.
	if f.allocCtx != nil {
		if f.paceFn == nil {
			f.paceFn = paceFlixPage
		}
		if f.retryWaitFn == nil {
			f.retryWaitFn = waitFlixRetry
		}
	}

	var allItems []flixItem
	var rawRows int
pageLoop:
	for page := 1; page <= 30; page++ {
		var items []flixItem
		var err error
		if f.pageCache != nil {
			if cached, ok := f.pageCache.get(page); ok {
				items = cached
				log.Debug().Str("provider", "flixpatrol").Msgf("page %d served from run cache", page)
			} else {
				items, err = f.fetchPageWithRetries(page, streamStart, streamTue)
			}
		} else {
			items, err = f.fetchPageWithRetries(page, streamStart, streamTue)
		}
		if err != nil {
			// A failure on the first page means the site (or our browser
			// session) is unavailable, so surface it as a scrape error rather
			// than silently reporting zero items. Later-page failures after a
			// successful first page are logged and skipped — we still have
			// partial data.
			if page == 1 {
				return nil, fmt.Errorf("flixpatrol page %d: %w", page, err)
			}
			log.Warn().Err(err).Msgf("FlixPatrol page %d failed", page)
			continue
		}
		if len(items) == 0 {
			break
		}
		rawRows += len(items)
		allItems = append(allItems, items...)

		// Pages go newest-to-oldest. Once we hit any pre-window date,
		// remaining pages will all be older — stop.
		for _, it := range items {
			d := parseFlixDate(it.Date)
			if !d.IsZero() && d.Before(streamStart) {
				log.Debug().Msgf("FlixPatrol: found pre-window date %s on page %d, stopping", it.Date, page)
				break pageLoop
			}
		}
	}

	// Filter to the target date range
	var filtered []flixItem
	for _, item := range allItems {
		d := parseFlixDate(item.Date)
		if !d.IsZero() && (d.Before(streamStart) || d.After(streamTue)) {
			continue
		}
		filtered = append(filtered, item)
	}

	log.Info().Msgf("FlixPatrol: %d in target range (%d raw rows)", len(filtered), rawRows)

	var results []ScrapedItem
	for _, item := range filtered {
		if item.IMDbRating == 0 && item.YoutubeView == 0 {
			continue
		}
		d := parseFlixDate(item.Date)
		dateStr := ""
		if !d.IsZero() {
			dateStr = d.Format("2006-01-02")
		}
		scraped := ScrapedItem{
			Title:        cleanFlixTitle(item.Title),
			Year:         item.Year,
			MediaType:    item.MediaType,
			ReleaseType:  model.ReleaseStreaming,
			ReleaseDate:  dateStr,
			ImdbRating:   item.IMDbRating,
			YoutubeViews: item.YoutubeView,
			Source:       "flixpatrol",
		}
		if item.hasAnimeGenre {
			scraped.Genres = "Anime"
		}
		if f.mediaTypeFilter != "" && scraped.MediaType != f.mediaTypeFilter {
			continue
		}
		results = append(results, scraped)
	}

	return results, nil
}

// fetchPageWithRetries fetches one page, pacing between pages and retrying a
// failed (or page-1 empty) parse once before giving up. Successful non-empty
// pages are stored in the shared run cache.
func (f *FlixPatrolProvider) fetchPageWithRetries(page int, streamStart, streamTue time.Time) ([]flixItem, error) {
	// Human-like pause between real page loads (skipped before page 1).
	if page > 1 && f.paceFn != nil {
		f.paceFn(page)
	}

	const attempts = 2
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 && f.retryWaitFn != nil {
			f.retryWaitFn(attempt - 1)
		}
		items, err := f.fetchPageFn(f, page, streamStart, streamTue)
		if err == nil {
			if page == 1 && len(items) == 0 {
				lastErr = fmt.Errorf("empty parse after %d attempt(s) (0 rows, possible challenge/incomplete load)", attempt)
				log.Warn().Msgf("FlixPatrol page 1 parsed 0 rows (attempt %d/%d)", attempt, attempts)
				continue
			}
			if len(items) > 0 && f.pageCache != nil {
				f.pageCache.set(page, items)
			}
			return items, nil
		}
		lastErr = err
		log.Warn().Err(err).Msgf("FlixPatrol page %d failed (attempt %d/%d)", page, attempt, attempts)
	}
	return nil, lastErr
}

func (f *FlixPatrolProvider) fetchPage(page int, windowStart, windowEnd time.Time) ([]flixItem, error) {
	// Each page gets a fresh tab: sharing one tab across navigations made
	// every Navigate wait ~2min for the full page load event, while fresh
	// tabs load fast. Callers pace navigations via paceFn.
	if f.allocCtx == nil {
		return nil, fmt.Errorf("chromedp allocator not available")
	}
	ct, cancel := chromedp.NewContext(f.allocCtx)
	defer cancel()
	pageCtx, pageCancel := context.WithTimeout(ct, 120*time.Second)
	defer pageCancel()

	// All CDP work for this page is scoped to pageCtx so no single page
	// can outlive the per-page timeout. (An earlier version ran
	// waitForRealPage/OuterHTML on the parent tab ctx, which has no
	// deadline — a stuck challenge page hung the whole scrape.)
	// Later pages get a shorter challenge wait: partial data beats a dead
	// run. Page 1 keeps the full 120s since its failure is fatal.
	challengeTimeout := 120 * time.Second
	if page > 1 {
		challengeTimeout = 60 * time.Second
	}

	pageStart := time.Now()
	url := fmt.Sprintf("https://flixpatrol.com/calendar/new/titles/streaming/right-now/%d/", page)
	log.Debug().Str("provider", "flixpatrol").Msgf("navigating to page %d", page)
	if err := navigateNoWait(pageCtx, url); err != nil {
		return nil, fmt.Errorf("navigating to page %d: %w", page, err)
	}
	navElapsed := time.Since(pageStart)

	if err := waitForRealPage(pageCtx, challengeTimeout); err != nil {
		return nil, fmt.Errorf("page %d cloudflare challenge (%v elapsed): %w", page, time.Since(pageStart).Round(time.Second), err)
	}
	challengeElapsed := time.Since(pageStart)

	var html string
	if err := chromedp.Run(pageCtx, chromedp.OuterHTML("html", &html)); err != nil {
		return nil, fmt.Errorf("page %d getting HTML: %w", page, err)
	}

	items := parseFlixRows(html)
	log.Debug().Str("provider", "flixpatrol").Msgf("page %d done in %v (navigate %v, challenge-cleared %v): %d bytes HTML -> %d rows", page, time.Since(pageStart).Round(time.Second), navElapsed.Round(time.Second), challengeElapsed.Round(time.Second), len(html), len(items))
	return items, nil
}

// flixPaceBounds is the randomized pause before each FlixPatrol page load
// after the first: 2–5s. Enough to break the machine-gun cadence without
// adding much wall-clock time (worst case ~2min across 30 pages; typical
// runs stop after far fewer).
const (
	flixPaceMin = 2 * time.Second
	flixPaceJit = 3 * time.Second
)

func paceFlixPage(page int) {
	d := flixPaceMin + time.Duration(rand.Int63n(int64(flixPaceJit)))
	log.Debug().Str("provider", "flixpatrol").Msgf("pacing %v before page %d", d.Round(time.Second), page)
	time.Sleep(d)
}

// waitFlixRetry pauses before retrying a failed page. A short pause gives
// Cloudflare tarpitting a chance to clear without stalling the run for minutes.
func waitFlixRetry(_ int) {
	d := 5 * time.Second
	log.Debug().Str("provider", "flixpatrol").Msgf("waiting %v before retry", d)
	time.Sleep(d)
}

func parseFlixRows(html string) []flixItem {
	var items []flixItem
	rows := strings.Split(html, `<tr class="table-group">`)
	for _, row := range rows[1:] {
		item := parseFlixRow(row)
		if item.Title != "" {
			items = append(items, item)
		}
	}
	return items
}

func parseFlixRow(row string) flixItem {
	var item flixItem

	if m := flixDatePat.FindStringSubmatch(row); len(m) > 1 {
		item.Date = strings.TrimSpace(m[1])
	}
	if m := flixTitlePat.FindStringSubmatch(row); len(m) > 1 {
		item.Title = strings.TrimSpace(m[1])
	}
	if flixTVPat.MatchString(row) {
		item.MediaType = model.MediaTypeTV
	} else if flixMoviePat.MatchString(row) {
		item.MediaType = model.MediaTypeMovie
	}
	if flixAnimePat.MatchString(row) {
		item.hasAnimeGenre = true
	}
	if m := flixTitleYear.FindStringSubmatch(item.Title); len(m) > 1 {
		if y, err := strconv.Atoi(m[1]); err == nil && y >= 1900 && y <= 2100 {
			item.Year = y
		}
	}
	// Fall back to year from premiere date in the row HTML.
	// FlixPatrol provides a full premiere date (MM/DD/YYYY) in a tooltip
	// that is more reliable than defaulting to current year.
	if item.Year == 0 {
		if m := flixPremierePat.FindStringSubmatch(row); len(m) > 1 {
			if y, err := strconv.Atoi(m[1]); err == nil && y >= 1900 && y <= 2100 {
				item.Year = y
			}
		}
	}
	if m := flixIMDbPat.FindStringSubmatch(row); len(m) > 1 {
		item.IMDbRating, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := flixYTViewsPat.FindStringSubmatch(row); len(m) > 1 {
		cleaned := strings.ReplaceAll(m[1], ",", "")
		item.YoutubeView, _ = strconv.ParseInt(cleaned, 10, 64)
	}

	return item
}

func cleanFlixTitle(title string) string {
	title = html.UnescapeString(title)
	title = flixTitleYear.ReplaceAllString(title, "")
	return strings.TrimSpace(title)
}

func parseFlixDate(dateStr string) time.Time {
	t, err := time.Parse("Jan 2", dateStr)
	if err != nil {
		return time.Time{}
	}
	now := time.Now()
	year := now.Year()
	if now.Month() < t.Month() {
		year--
	}
	return truncateToDay(t.AddDate(year, 0, 0))
}

func truncateToDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}
