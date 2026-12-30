package review

import (
	"context"
	"database/sql"
	"fmt"
	"image"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/viewport"
	"charm.land/bubbletea/v2"

	"github.com/pdfrg/wmdl/internal/db"
	"github.com/pdfrg/wmdl/internal/model"
)

type TUI struct {
	items             []itemState
	cursor            int
	phase             phase
	database          *db.DB
	width             int
	height            int
	approved          []db.EventWithTitle
	approvedBooks     int
	err               error
	posterImg         image.Image
	posterMode        PosterMode
	posterKey         string                 // key of the poster currently displayed ("" = none)
	posterPending     string                 // key with a debounce timer or load in flight
	posterCache       map[string]image.Image // decoded posters, keyed by posterKeyFor
	posterFailed      map[string]bool        // keys whose load failed, not retried
	flashMsg          string
	vpConfirm         viewport.Model
	filter            model.MediaType // "" = all, else movie/tv/anime/book/music
	filtered          []int           // indices into items matching current filter
	showFiltered      bool            // filtered-only view: show just below-cutoff items
	pendingQuit       bool
	filterUndecided   bool
	year              int
	week              int
	prevAnimeWeek     string                      // most recent earlier week with anime events, for re-review hint
	libraryCache      map[string]*db.LibraryCache // key: "source:ext_id"
	defaultBookFormat model.BookFormat
}

func NewReviewTUIWithEvents(events []db.EventWithTitle, albumEvents []db.EventWithAlbumRelease, bookEvents []db.EventWithBook, database *db.DB, posterMode string, year, week int, prevAnimeWeek string, defaultBookFormat model.BookFormat) (*TUI, error) {
	totalItems := len(events) + len(albumEvents) + len(bookEvents)
	if totalItems == 0 {
		return nil, fmt.Errorf("no events to review")
	}

	items := make([]itemState, totalItems)
	idx := 0

	mediaTypeOrder := map[model.MediaType]int{
		model.MediaTypeMovie: 0,
		model.MediaTypeTV:    1,
		model.MediaTypeAnime: 2,
	}
	slices.SortStableFunc(events, func(a, b db.EventWithTitle) int {
		return mediaTypeOrder[a.Title.MediaType] - mediaTypeOrder[b.Title.MediaType]
	})

	for _, e := range events {
		items[idx] = itemState{event: e, decision: decisionForStatus(e.Event.Status)}
		idx++
	}
	for _, a := range albumEvents {
		ae := a
		items[idx] = itemState{albumEvent: &ae, decision: decisionForStatus(ae.Event.Status)}
		idx++
	}
	for _, b := range bookEvents {
		be := b
		items[idx] = itemState{bookEvent: &be, decision: decisionForStatus(be.Event.Status), origFormatPref: be.Event.FormatPref}
		idx++
	}

	detectTerminal()

	vp := viewport.New()
	vp.SetWidth(80)
	vp.SetHeight(10)

	t := &TUI{
		items:             items,
		database:          database,
		height:            24,
		posterMode:        ParsePosterMode(posterMode),
		vpConfirm:         vp,
		year:              year,
		week:              week,
		prevAnimeWeek:     prevAnimeWeek,
		libraryCache:      buildLibraryCacheMap(database, events, albumEvents, bookEvents),
		defaultBookFormat: defaultBookFormat,
		posterCache:       make(map[string]image.Image),
		posterFailed:      make(map[string]bool),
	}

	t.attachFilterReasons()
	t.attachReleaseDates()
	t.rebuildFiltered()
	return t, nil
}

// attachFilterReasons loads filter_reason for any filtered events so the
// detail pane can explain why an item is hidden. Kept separate from the event
// queries to avoid widening every SELECT in the DB layer.
func (t *TUI) attachFilterReasons() {
	if t.database == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reasons, err := t.database.FilteredReasonsForWeek(ctx, t.year, t.week)
	if err != nil {
		return
	}
	for i := range t.items {
		it := &t.items[i]
		switch {
		case it.bookEvent != nil:
			if it.bookEvent.Event.Status == model.StatusFiltered {
				it.bookEvent.Event.FilterReason = reasons.Book[it.bookEvent.Event.ID]
			}
		case it.albumEvent != nil:
			if it.albumEvent.Event.Status == model.StatusFiltered {
				it.albumEvent.Event.FilterReason = reasons.Album[it.albumEvent.Event.ID]
			}
		default:
			if it.event.Event != nil && it.event.Event.Status == model.StatusFiltered {
				it.event.Event.FilterReason = reasons.Video[it.event.Event.ID]
			}
		}
	}
}

// attachReleaseDates loads each title's streaming/physical release history so
// the detail pane can show both dates, not just the reviewed event's date.
func (t *TUI) attachReleaseDates() {
	if t.database == nil {
		return
	}
	ids := make([]int64, 0, len(t.items))
	seen := make(map[int64]bool, len(t.items))
	for i := range t.items {
		tl := t.items[i].event.Title
		if tl == nil || seen[tl.ID] {
			continue
		}
		seen[tl.ID] = true
		ids = append(ids, tl.ID)
	}
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := t.database.ListReleaseDatesForTitles(ctx, ids)
	if err != nil {
		return
	}
	byTitle := make(map[int64]map[model.ReleaseType][]string, len(ids))
	for _, r := range rows {
		if byTitle[r.TitleID] == nil {
			byTitle[r.TitleID] = make(map[model.ReleaseType][]string)
		}
		byTitle[r.TitleID][r.ReleaseType] = append(byTitle[r.TitleID][r.ReleaseType], r.ReleaseDate)
	}
	for i := range t.items {
		it := &t.items[i]
		if it.event.Title == nil || it.event.Event == nil {
			continue
		}
		ev := it.event.Event
		byType := byTitle[it.event.Title.ID]
		ref, refErr := time.Parse("2006-01-02", ev.ReleaseDate)
		hasRef := refErr == nil

		streaming := byType[model.ReleaseStreaming]
		if ev.ReleaseType == model.ReleaseStreaming && ev.ReleaseDate != "" {
			streaming = append(streaming, ev.ReleaseDate)
		}
		physical := byType[model.ReleasePhysical]
		if ev.ReleaseType == model.ReleasePhysical && ev.ReleaseDate != "" {
			physical = append(physical, ev.ReleaseDate)
		}

		it.streamingDate = pickReleaseDate(streaming, ref, hasRef, time.Now())
		it.physicalDate = pickReleaseDate(physical, ref, hasRef, time.Now())
	}
}

// SetShowFiltered switches between the normal list and the filtered-only view
// (which shows just below-cutoff items) and rebuilds the navigation list.
func (t *TUI) SetShowFiltered(v bool) {
	t.showFiltered = v
	t.rebuildFiltered()
	t.cursor = 0
}

func NewReviewTUI(database *db.DB, posterMode string, defaultBookFormat model.BookFormat) (*TUI, error) {
	listCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := database.ListPendingWithTitles(listCtx)
	if err != nil {
		return nil, fmt.Errorf("loading events: %w", err)
	}

	albumEvents, err := database.ListPendingAlbumReleaseEvents(listCtx)
	if err != nil {
		return nil, fmt.Errorf("loading album events: %w", err)
	}

	bookEvents, err := database.ListPendingBookEventsWithBooks(listCtx)
	if err != nil {
		return nil, fmt.Errorf("loading book events: %w", err)
	}

	if len(events) == 0 && len(albumEvents) == 0 && len(bookEvents) == 0 {
		return nil, fmt.Errorf("no pending releases to review")
	}

	return NewReviewTUIWithEvents(events, albumEvents, bookEvents, database, posterMode, 0, 0, "", defaultBookFormat)
}

func (t *TUI) Run() error {
	p := tea.NewProgram(t)
	final, err := p.Run()
	if err != nil {
		return err
	}
	m := final.(*TUI)
	return m.err
}

func (t *TUI) ApprovedTitles() []db.EventWithTitle {
	return t.approved
}

func (t *TUI) ApprovedCount() int {
	return len(t.approved) + t.approvedBooks
}

// needsDecision reports whether an item still requires an explicit user
// decision. Filtered items may stay undecided, and items already fully present
// in the library are informational only.
func (t *TUI) needsDecision(it *itemState) bool {
	return it.decision == decisionNone && !it.isFiltered() && !it.isLibraryOwned(t.libraryCache)
}

func (t *TUI) Counts() (approved, rejected, pending, downloaded int) {
	for i := range t.items {
		it := &t.items[i]
		if it.isLibraryOwned(t.libraryCache) {
			downloaded++
			continue
		}
		switch it.decision {
		case decisionApproved:
			approved++
		case decisionRejected:
			rejected++
		case decisionDownloaded:
			downloaded++
		default:
			// Undecided filtered items stay filtered; they must not block
			// the week from being considered fully reviewed.
			if !it.isFiltered() {
				pending++
			}
		}
	}
	return
}

// filteredUndecided counts filtered items the user has not acted on.
func (t *TUI) filteredUndecided() int {
	n := 0
	for i := range t.items {
		it := &t.items[i]
		if it.isFiltered() && it.decision == decisionNone && !it.isLibraryOwned(t.libraryCache) {
			n++
		}
	}
	return n
}

func (t *TUI) Init() tea.Cmd {
	return t.schedulePosterCmd()
}

func (t *TUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		t.width = msg.Width
		t.height = msg.Height
		if t.phase == phaseConfirm {
			t.vpConfirm.SetHeight(max(1, t.height-4))
			t.vpConfirm.SetWidth(t.width)
		}
		return t, t.renderPosterCmd()

	case posterDebounceMsg:
		// The user moved on before the debounce elapsed: let the newer
		// schedule (which already owns the current item) win.
		if msg.key != t.currentPosterKey() {
			return t, nil
		}
		if t.posterPending == msg.key {
			t.posterPending = ""
		}
		return t, t.loadPosterCmd(msg.key)

	case posterReadyMsg:
		// Stale result for an item the user has already scrolled past.
		if msg.key == "" || msg.key != t.currentPosterKey() {
			return t, nil
		}
		if t.posterPending == msg.key {
			t.posterPending = ""
		}
		if msg.err != nil {
			t.posterFailed[msg.key] = true
			t.posterKey = msg.key
			t.posterImg = nil
			return t, t.clearPosterCmd()
		}
		t.posterCache[msg.key] = msg.img
		t.posterKey = msg.key
		t.posterImg = msg.img
		return t, t.renderPosterCmd()

	case tea.KeyPressMsg:
		switch t.phase {
		case phaseReview:
			return t.updateReview(msg)
		case phaseConfirm:
			return t.updateConfirm(msg)
		}
	}

	return t, nil
}

// posterDebounceDelay is how long the cursor must rest before a poster load is
// issued. Rapid scrolling therefore triggers one load (for the settled item)
// instead of one per keypress.
const posterDebounceDelay = 120 * time.Millisecond

// currentPosterKey returns the poster key for the item under the cursor, or ""
// when that item has no poster.
func (t *TUI) currentPosterKey() string {
	return posterKeyFor(t.currentItem())
}

// posterKeyFor builds a stable identity for an item's poster so loads can be
// matched against the item the cursor is actually on.
func posterKeyFor(it *itemState) string {
	if it == nil {
		return ""
	}
	switch {
	case it.bookEvent != nil:
		b := it.bookEvent.Book
		switch {
		case b.ImageURL != "":
			return "book:url:" + b.ImageURL
		case b.ISBN13 != "":
			return "book:isbn13:" + b.ISBN13
		case b.ASIN != "":
			return "book:asin:" + b.ASIN
		case b.OLID != "":
			return "book:olid:" + b.OLID
		}
		return ""
	case it.albumEvent != nil:
		r := it.albumEvent.Release
		switch {
		case r.PosterPath != "":
			return "album:url:" + r.PosterPath
		case r.MBID != "":
			return "album:mbid:" + r.MBID
		}
		return ""
	default:
		tl := it.event.Title
		if tl == nil || tl.PosterPath == "" {
			return ""
		}
		if tl.MalID > 0 {
			return "anime:mal:" + strconv.Itoa(tl.MalID)
		}
		if tl.TmdbID > 0 {
			return "tmdb:" + strconv.Itoa(tl.TmdbID)
		}
		return ""
	}
}

// schedulePosterCmd is called after every cursor/filter change. It serves the
// poster from the in-memory cache when possible, otherwise schedules a
// debounced load for the item the cursor is on.
func (t *TUI) schedulePosterCmd() tea.Cmd {
	if t.posterMode == PosterOff {
		return nil
	}
	if t.posterCache == nil {
		t.posterCache = make(map[string]image.Image)
	}
	if t.posterFailed == nil {
		t.posterFailed = make(map[string]bool)
	}

	key := t.currentPosterKey()
	if key == "" {
		t.posterPending = ""
		if t.posterKey == "" && t.posterImg == nil {
			return nil
		}
		t.posterKey = ""
		t.posterImg = nil
		return t.clearPosterCmd()
	}

	if key == t.posterKey {
		return nil // already showing the right poster
	}

	t.posterImg = nil // item changed: drop the stale image while we load

	if img, ok := t.posterCache[key]; ok {
		t.posterKey = key
		t.posterImg = img
		return t.renderPosterCmd()
	}
	if t.posterFailed[key] {
		t.posterKey = key
		return nil
	}
	if t.posterPending == key {
		return nil // debounce timer or load already in flight for this key
	}

	t.posterPending = key
	return tea.Tick(posterDebounceDelay, func(time.Time) tea.Msg {
		return posterDebounceMsg{key: key}
	})
}

// loadPosterCmd loads the poster for key, which must be the current item's key.
// The returned message is stamped with the key so Update can discard it if the
// user has moved on in the meantime.
func (t *TUI) loadPosterCmd(key string) tea.Cmd {
	if t.posterMode == PosterOff || key == "" {
		return nil
	}
	it := t.currentItem()
	if it == nil || posterKeyFor(it) != key {
		return nil
	}

	var fetch func() (image.Image, error)
	switch {
	case it.bookEvent != nil:
		imageURL := it.bookEvent.Book.ImageURL
		fetch = func() (image.Image, error) { return getAlbumPosterImage(imageURL) }
	case it.albumEvent != nil:
		imageURL := it.albumEvent.Release.PosterPath
		fetch = func() (image.Image, error) { return getAlbumPosterImage(imageURL) }
	default:
		tl := it.event.Title
		fetch = func() (image.Image, error) { return getPosterImage(tl) }
	}

	return func() tea.Msg {
		img, err := fetch()
		return posterReadyMsg{key: key, img: img, err: err}
	}
}

func (t *TUI) renderPosterCmd() tea.Cmd {
	if !posterAvailable || t.posterMode == PosterOff || t.posterImg == nil {
		return nil
	}

	apc := buildPosterAPC(t.posterImg)
	if apc == "" {
		return nil
	}

	clear := buildPosterClear()
	raw := fmt.Sprintf("%s\x1b[s\x1b[3;1H%s\x1b[u", clear, apc)
	return tea.Raw(raw)
}

func (t *TUI) clearPosterCmd() tea.Cmd {
	if !kittySupported {
		return nil
	}
	return tea.Raw(buildPosterClear())
}

func (t *TUI) rebuildFiltered() {
	// Remember the selected item by identity so filter changes keep the cursor
	// on the same item when it remains visible (e.g. pressing "m" while
	// reviewing movies must not jump to a different movie).
	selected := -1
	if t.cursor >= 0 && t.cursor < len(t.filtered) {
		selected = t.filtered[t.cursor]
	}
	t.filtered = nil
	for i, it := range t.items {
		if t.filter != "" && it.mediaType() != t.filter {
			continue
		}
		if t.showFiltered {
			// Filtered-only view: show just below-cutoff items so they are
			// not buried among already-decided (e.g. rejected) releases.
			if !it.isFiltered() {
				continue
			}
		} else if it.isFiltered() {
			continue
		}
		if t.filterUndecided && (it.decision != decisionNone || it.isLibraryOwned(t.libraryCache)) {
			continue
		}
		t.filtered = append(t.filtered, i)
	}
	if selected >= 0 {
		for pos, idx := range t.filtered {
			if idx == selected {
				t.cursor = pos
				return
			}
		}
	}
	if t.cursor >= len(t.filtered) {
		t.cursor = 0
	}
}

func (t *TUI) currentItem() *itemState {
	if len(t.filtered) == 0 {
		return nil
	}
	return &t.items[t.filtered[t.cursor]]
}

func (t *TUI) hasDecisions() bool {
	for _, it := range t.items {
		if it.decision != decisionNone && it.decision != decisionDownloaded {
			return true
		}
	}
	return false
}

func (t *TUI) saveDecisions() error {
	saveCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return t.database.Transaction(saveCtx, func(tx *sql.Tx) error {
		for i := range t.items {
			it := &t.items[i]
			if it.decision == decisionNone || it.decision == decisionDownloaded || it.isLibraryOwned(t.libraryCache) {
				continue
			}
			status := model.StatusApproved
			if it.decision == decisionRejected {
				status = model.StatusRejected
			}
			// Never downgrade an already-downloaded item to approved unless the
			// user explicitly expanded a downloaded book's formats to "both".
			if it.isDownloaded() && status == model.StatusApproved && !it.bookFormatExpanded {
				continue
			}

			switch {
			case it.bookEvent != nil:
				pref := it.bookEvent.Event.FormatPref
				if pref != "" {
					if err := t.database.UpdateBookReleaseEventStatusAndFormatTx(saveCtx, tx, it.bookEvent.Event.ID, status, pref); err != nil {
						return err
					}
				} else {
					if err := t.database.UpdateBookReleaseEventStatusTx(saveCtx, tx, it.bookEvent.Event.ID, status); err != nil {
						return err
					}
				}
			case it.albumEvent != nil:
				if err := t.database.UpdateAlbumReleaseEventStatusTx(saveCtx, tx, it.albumEvent.Event.ID, status); err != nil {
					return err
				}
			default:
				if err := t.database.UpdateReleaseEventStatusTx(saveCtx, tx, it.event.Event.ID, status); err != nil {
					return err
				}
			}

			if it.decision == decisionApproved {
				switch {
				case it.bookEvent != nil:
					t.approvedBooks++
				case it.albumEvent != nil:
					t.approved = append(t.approved, db.EventWithTitle{
						Event: &model.ReleaseEvent{
							ID:      it.albumEvent.Event.ID,
							Status:  model.StatusApproved,
							ISOYear: it.albumEvent.Event.ISOYear,
							ISOWeek: it.albumEvent.Event.ISOWeek,
						},
						Title: &model.Title{
							Title:     it.albumEvent.Release.ArtistName + " - " + it.albumEvent.Release.Title,
							Year:      it.albumEvent.Release.Year,
							MediaType: model.MediaTypeMusic,
						},
					})
				default:
					t.approved = append(t.approved, it.event)
				}
			}
		}
		return nil
	})
}

func (t *TUI) updateReview(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	t.flashMsg = ""

	// Handle pending quit prompt: y = save+quit, n = discard+quit, any other key = cancel
	if t.pendingQuit {
		t.pendingQuit = false
		switch msg.String() {
		case "y":
			if err := t.saveDecisions(); err != nil {
				t.err = err
			}
			return t, t.quitCmd()
		case "n":
			return t, t.quitCmd()
		default:
			return t, nil
		}
	}

	switch msg.String() {
	case "q", "ctrl+c":
		if t.hasDecisions() {
			t.pendingQuit = true
			t.flashMsg = "Save changes? (y/n)"
			return t, nil
		}
		return t, t.quitCmd()

	case "j", "down":
		if t.cursor < len(t.filtered)-1 {
			t.cursor++
			return t, t.schedulePosterCmd()
		}

	case "k", "up":
		if t.cursor > 0 {
			t.cursor--
			return t, t.schedulePosterCmd()
		}

	case "g", "home":
		t.cursor = 0
		return t, t.schedulePosterCmd()

	case "G", "end":
		t.cursor = len(t.filtered) - 1
		return t, t.schedulePosterCmd()

	case "pgup":
		t.cursor -= 5
		if t.cursor < 0 {
			t.cursor = 0
		}
		return t, t.schedulePosterCmd()

	case "pgdown":
		t.cursor += 5
		if t.cursor >= len(t.filtered) {
			t.cursor = len(t.filtered) - 1
		}
		return t, t.schedulePosterCmd()

	case "a":
		return t.approveCurrent()

	case "r":
		return t.rejectCurrent()

	case "u":
		return t.undecideCurrent()

	case "m":
		t.filterUndecided = false
		if t.filter == model.MediaTypeMovie {
			t.filter = ""
		} else {
			t.filter = model.MediaTypeMovie
		}
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "t":
		t.filterUndecided = false
		if t.filter == model.MediaTypeTV {
			t.filter = ""
		} else {
			t.filter = model.MediaTypeTV
		}
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "b":
		t.filterUndecided = false
		if t.filter == model.MediaTypeBook {
			t.filter = ""
		} else {
			t.filter = model.MediaTypeBook
		}
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "l":
		t.filterUndecided = false
		if t.filter == model.MediaTypeMusic {
			t.filter = ""
		} else {
			t.filter = model.MediaTypeMusic
		}
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "e":
		t.filterUndecided = false
		if t.filter == model.MediaTypeAnime {
			t.filter = ""
		} else {
			t.filter = model.MediaTypeAnime
		}
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "n":
		t.filterUndecided = !t.filterUndecided
		t.rebuildFiltered()
		return t, t.schedulePosterCmd()

	case "f":
		t.showFiltered = !t.showFiltered
		t.rebuildFiltered()
		t.cursor = 0
		if t.showFiltered {
			t.flashMsg = fmt.Sprintf("Showing only below-cutoff items (%d)", len(t.filtered))
			if len(t.filtered) == 0 {
				t.flashMsg = "No below-cutoff items for this week"
			}
		} else {
			t.flashMsg = "Showing all items (below-cutoff hidden)"
		}
		return t, t.schedulePosterCmd()

	case "o":
		it := t.currentItem()
		if it == nil {
			return t, nil
		}
		if it.bookEvent != nil {
			ev := it.bookEvent.Event
			// Parse structured notes for source-specific URLs
			u := ""
			var slug, ean string
			if ev.Notes != "" {
				for _, part := range strings.Split(ev.Notes, "|") {
					if strings.HasPrefix(part, "url=") {
						u = strings.TrimPrefix(part, "url=")
					} else if strings.HasPrefix(part, "slug=") {
						slug = strings.TrimPrefix(part, "slug=")
					} else if strings.HasPrefix(part, "ean=") {
						ean = strings.TrimPrefix(part, "ean=")
					}
				}
			}
			// Check if Notes itself is a direct URL (Goodreads compatibility)
			if u == "" && !strings.Contains(ev.Notes, "=") {
				u = ev.Notes
			}
			if u == "" && slug != "" {
				u = "https://bookmarks.reviews/reviews/" + slug + "/"
			}
			if u == "" && ean != "" {
				u = "https://bookshop.org/books?ean=" + ean
			}
			if u == "" && it.bookEvent.Book.HardcoverSlug != "" {
				u = fmt.Sprintf("https://hardcover.app/books/%s", it.bookEvent.Book.HardcoverSlug)
			}
			if u == "" && it.bookEvent.Book.OLID != "" {
				u = fmt.Sprintf("https://openlibrary.org/works/%s", it.bookEvent.Book.OLID)
			}
			if u == "" {
				u = "https://www.goodreads.com/search?q=" + url.QueryEscape(it.bookEvent.Book.Title)
			}
			if err := exec.Command("xdg-open", u).Start(); err != nil {
				t.flashMsg = fmt.Sprintf("Failed to open browser: %v", err)
			}
		} else if it.albumEvent != nil {
			u := it.albumEvent.Release.AOTYURL
			if u == "" {
				u = albumNotesURL(it.albumEvent.Event)
			}
			if u == "" {
				u = "https://www.albumoftheyear.org/search/?q=" + url.QueryEscape(it.albumEvent.Release.Title)
			}
			if err := exec.Command("xdg-open", u).Start(); err != nil {
				t.flashMsg = fmt.Sprintf("Failed to open browser: %v", err)
			}
		} else if it.event.Title != nil && it.event.Title.MediaType == model.MediaTypeAnime && it.event.Title.MalID > 0 {
			u := fmt.Sprintf("https://myanimelist.net/anime/%d", it.event.Title.MalID)
			if err := exec.Command("xdg-open", u).Start(); err != nil {
				t.flashMsg = fmt.Sprintf("Failed to open browser: %v", err)
			}
		} else if it.event.Title != nil {
			tl := it.event.Title
			rtURL := tl.RTURL
			if rtURL == "" {
				rtURL = "https://www.rottentomatoes.com/search?search=" + url.QueryEscape(tl.Title)
			}
			if err := exec.Command("xdg-open", rtURL).Start(); err != nil {
				t.flashMsg = fmt.Sprintf("Failed to open browser: %v", err)
			}
		}

	case "enter":
		firstUndecided := -1
		re := 0
		for idx, f := range t.filtered {
			// Filtered items may stay undecided: leaving them hidden is a
			// valid outcome, so they never block confirmation. Library-owned
			// items are informational and never block either.
			if t.needsDecision(&t.items[f]) {
				if firstUndecided == -1 {
					firstUndecided = idx
				}
				re++
			}
		}
		if re > 0 {
			if !t.filterUndecided {
				t.filterUndecided = true
				t.rebuildFiltered()
				t.cursor = 0
				t.flashMsg = fmt.Sprintf("%d title(s) need a decision — make choices, then press Enter again", re)
				return t, t.schedulePosterCmd()
			}
			t.flashMsg = fmt.Sprintf("%d title(s) still need a decision", re)
			return t, nil
		}
		t.phase = phaseConfirm
		t.vpConfirm.SetContent(t.buildConfirmContent())
		t.vpConfirm.SetHeight(max(1, t.height-4))
		t.vpConfirm.SetWidth(t.width)
		t.vpConfirm.GotoTop()
		return t, t.clearPosterCmd()
	}

	return t, nil
}

// approveCurrent handles the `a` key. Downloaded items are not re-approved by
// accident — the one exception is expanding a downloaded book that has a
// missing format to "both", so the missing format gets fetched.
func (t *TUI) approveCurrent() (tea.Model, tea.Cmd) {
	it := t.currentItem()
	if it == nil {
		return t, nil
	}
	if it.isLibraryOwned(t.libraryCache) {
		t.flashMsg = "Already in library — no download needed"
		return t, nil
	}
	if it.isDownloaded() {
		if it.bookEvent != nil && !it.bookFormatExpanded {
			ev := it.bookEvent.Event
			if !ev.EbookProcessed || !ev.AudiobookProcessed {
				ev.FormatPref = model.BookFormatBoth
				it.decision = decisionApproved
				it.bookFormatExpanded = true
			}
		}
		return t, nil
	}
	if it.bookEvent != nil {
		ev := it.bookEvent.Event
		if it.decision == decisionNone {
			ev.FormatPref = t.defaultBookFormat
			it.decision = decisionApproved
			return t, nil
		}
		switch ev.FormatPref {
		case model.BookFormatBoth:
			ev.FormatPref = model.BookFormatEbook
		case model.BookFormatEbook:
			ev.FormatPref = model.BookFormatAudiobook
		case model.BookFormatAudiobook:
			ev.FormatPref = ""
			it.decision = decisionNone
			return t, nil
		}
		if ev.FormatPref != "" {
			it.decision = decisionApproved
		}
		return t, nil
	}
	if it.decision == decisionApproved {
		it.decision = decisionNone
	} else {
		it.decision = decisionApproved
	}
	return t, nil
}

// rejectCurrent handles the `r` key. A downloaded item can be explicitly
// rejected; pressing `r` again restores the downloaded state.
func (t *TUI) rejectCurrent() (tea.Model, tea.Cmd) {
	it := t.currentItem()
	if it == nil {
		return t, nil
	}
	if it.isLibraryOwned(t.libraryCache) {
		t.flashMsg = "Already in library — no download needed"
		return t, nil
	}
	if it.isDownloaded() {
		if it.decision == decisionRejected {
			if it.bookFormatExpanded {
				it.bookEvent.Event.FormatPref = it.origFormatPref
				it.bookFormatExpanded = false
			}
			it.decision = decisionDownloaded
		} else {
			it.decision = decisionRejected
		}
		return t, nil
	}
	if it.decision == decisionRejected {
		it.decision = decisionNone
	} else {
		it.decision = decisionRejected
	}
	return t, nil
}

// undecideCurrent handles the `u` key. For a downloaded item this only undoes
// a book format expansion; otherwise the decision is cleared.
func (t *TUI) undecideCurrent() (tea.Model, tea.Cmd) {
	it := t.currentItem()
	if it == nil {
		return t, nil
	}
	if it.isLibraryOwned(t.libraryCache) {
		t.flashMsg = "Already in library — no download needed"
		return t, nil
	}
	if it.isDownloaded() {
		if it.bookFormatExpanded {
			it.bookEvent.Event.FormatPref = it.origFormatPref
			it.bookFormatExpanded = false
			it.decision = decisionDownloaded
		}
		return t, nil
	}
	it.decision = decisionNone
	return t, nil
}

func (t *TUI) updateConfirm(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "q", "ctrl+c":
		return t, t.quitCmd()

	case "j", "down":
		t.vpConfirm.ScrollDown(1)

	case "k", "up":
		t.vpConfirm.ScrollUp(1)

	case "y":
		if err := t.saveDecisions(); err != nil {
			t.err = err
		}
		return t, t.quitCmd()

	case "n":
		t.phase = phaseReview
		return t, t.schedulePosterCmd()
	}

	return t, nil
}

func (t *TUI) quitCmd() tea.Cmd {
	cmds := []tea.Cmd{tea.Quit}
	if clear := t.clearPosterCmd(); clear != nil {
		cmds = append([]tea.Cmd{clear}, cmds...)
	}
	return tea.Sequence(cmds...)
}

func (t *TUI) View() tea.View {
	var content string
	var footer string

	switch t.phase {
	case phaseReview:
		content = t.buildReviewContent()
		footer = keyStyle.Render("j") + helpStyle.Render("/") + keyStyle.Render("k") + helpStyle.Render("   ") +
			keyStyle.Render("a") + helpStyle.Render(" 🟢  ") +
			keyStyle.Render("r") + helpStyle.Render(" 🔴  ") +
			helpStyle.Render("🔵 downloaded  ") +
			keyStyle.Render("n") + helpStyle.Render(" ❔  ") +
			keyStyle.Render("m") + helpStyle.Render(" 🎬️  ") +
			keyStyle.Render("t") + helpStyle.Render(" 📺️  ") +
			keyStyle.Render("e") + helpStyle.Render(" 🌸  ") +
			keyStyle.Render("b") + helpStyle.Render(" 📚️  ") +
			keyStyle.Render("l") + helpStyle.Render(" 💿️  ") +
			keyStyle.Render("f") + helpStyle.Render(" ⊘ filtered  ") +
			keyStyle.Render("enter") + helpStyle.Render(" confirm  ") +
			keyStyle.Render("o") + helpStyle.Render(" open  ") +
			keyStyle.Render("q") + helpStyle.Render(" quit")
	case phaseConfirm:
		footer = keyStyle.Render("j") + helpStyle.Render("/") + keyStyle.Render("k") + helpStyle.Render(" scroll  ") +
			keyStyle.Render("y") + helpStyle.Render(" continue  ") +
			keyStyle.Render("n") + helpStyle.Render(" return")
	}

	var b strings.Builder

	filterLabel := ""
	switch t.filter {
	case model.MediaTypeMovie:
		filterLabel = "  [movies]"
	case model.MediaTypeTV:
		filterLabel = "  [tv]"
	case model.MediaTypeBook:
		filterLabel = "  [books]"
	case model.MediaTypeMusic:
		filterLabel = "  [albums]"
	case model.MediaTypeAnime:
		filterLabel = "  [anime]"
	}
	if t.filterUndecided {
		filterLabel = "  [undecided]"
	}

	pending := 0
	for i := range t.items {
		if t.needsDecision(&t.items[i]) {
			pending++
		}
	}
	filteredHidden := t.filteredUndecided()
	filteredLabel := ""
	if filteredHidden > 0 {
		marker := ""
		if t.showFiltered {
			marker = " shown"
		}
		filteredLabel = fmt.Sprintf(", %d filtered%s", filteredHidden, marker)
	}

	if t.phase == phaseConfirm {
		b.WriteString(headerStyle.Render(fmt.Sprintf("wmdl review — %d pending%s%s — confirm decisions",
			pending, filteredLabel, filterLabel)))
		b.WriteString("\n\n")
		b.WriteString(t.vpConfirm.View())
	} else {
		b.WriteString(headerStyle.Render(fmt.Sprintf("wmdl review — %d pending%s%s       [%d/%d]",
			pending, filteredLabel, filterLabel, t.cursor+1, len(t.filtered))))
		b.WriteString("\n\n")
		b.WriteString(content)

		if t.flashMsg != "" {
			b.WriteString("\n\n")
			if t.shouldPadForPoster() {
				b.WriteString(strings.Repeat(" ", posterCols+1))
			}
			b.WriteString(warnStyle.Render(t.flashMsg))
		}
	}

	curLines := strings.Count(b.String(), "\n") + 1
	if t.height > 0 {
		pad := t.height - curLines - 2
		for i := 0; i < pad; i++ {
			b.WriteString("\n")
		}
	}

	b.WriteString("\n")
	b.WriteString(footer)

	v := tea.NewView(b.String())
	v.AltScreen = true
	return v
}
