package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/pdfrg/wmdl/internal/config"
	"github.com/pdfrg/wmdl/internal/db"
	"github.com/pdfrg/wmdl/internal/discover"
	"github.com/pdfrg/wmdl/internal/hook"
	"github.com/pdfrg/wmdl/internal/model"
	"github.com/pdfrg/wmdl/internal/notifier"
	"github.com/pdfrg/wmdl/internal/process"
	"github.com/pdfrg/wmdl/internal/quality"
	"github.com/pdfrg/wmdl/internal/review"
)

func runDiscoverForWeek(ctx context.Context, database *db.DB, cfg *config.Config, year, week int, headless bool, typeFilters []model.MediaType, lookbackOverrides discover.LookbackOverrides) (discovered bool, err error) {
	hook.RunSoft(ctx, cfg.Hooks.PreDiscover, "pre-discover")
	defer hook.RunDeferred(ctx, cfg.Hooks.PostDiscover, "post-discover")

	ws, err := database.GetWeekState(ctx, year, week)
	if err != nil {
		return false, fmt.Errorf("checking week state: %w", err)
	}

	if ws != nil && ws.Discovered && len(lookbackOverrides) == 0 {
		fmt.Fprintf(os.Stderr, "Week %d-W%02d already discovered.\n", year, week)
		if !process.PromptYesNo(ctx, "Continue anyway?") {
			return false, nil
		}
	}

	runner := discover.NewRunner(log.Logger, cfg, database, headless)
	if len(typeFilters) > 0 {
		runner.SetMediaTypeFilter(typeFilters...)
	}
	if len(lookbackOverrides) > 0 {
		runner.SetLookbackOverrides(lookbackOverrides)
	}
	if year != 0 && week != 0 {
		runner.SetTargetWeek(year, week)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	if err := runner.Run(ctx); err != nil {
		return false, err
	}
	return true, nil
}

func runReviewForWeek(ctx context.Context, database *db.DB, cfg *config.Config, year, week int, showFiltered bool) (approved int, err error) {
	var target *model.WeekState

	if year != 0 && week != 0 {
		target, err = database.GetWeekState(ctx, year, week)
		if err != nil {
			return 0, fmt.Errorf("finding week state: %w", err)
		}
		if target == nil {
			return 0, fmt.Errorf("week %d-W%02d not discovered yet", year, week)
		}
	} else {
		target, err = database.GetLatestDiscoveredWeek(ctx)
		if err != nil {
			return 0, fmt.Errorf("finding target week: %w", err)
		}
		if target == nil {
			fmt.Fprintln(os.Stderr, "No weeks discovered yet. Run 'wmdl discover' first.")
			return 0, nil
		}
	}

	year, week = target.Year, target.Week

	// Auto-approve yolo-mode items before review (they skip the TUI entirely)
	autoApproveYoloItems(ctx, database, cfg, year, week)

	events, err := database.ListEventsByWeekWithTitles(ctx, year, week)
	if err != nil {
		return 0, fmt.Errorf("loading events: %w", err)
	}

	// Deduplicate: keep only the latest event per title (prevents
	// showing old rejected + new re-queued copies of the same title).
	{
		seen := make(map[int64]bool)
		deduped := make([]db.EventWithTitle, 0, len(events))
		for _, ev := range events {
			if seen[ev.Event.TitleID] {
				continue
			}
			seen[ev.Event.TitleID] = true
			deduped = append(deduped, ev)
		}
		events = deduped
	}

	albumEvents, err := database.ListAlbumReleaseEventsByWeek(ctx, year, week)
	if err != nil {
		return 0, fmt.Errorf("loading album events: %w", err)
	}

	bookEvents, err := database.ListBookEventsByWeek(ctx, year, week)
	if err != nil {
		return 0, fmt.Errorf("loading book events: %w", err)
	}

	prevAnimeWeek := ""
	prevYear, prevWeek, err := database.GetPreviousAnimeWeek(ctx, year, week)
	if err == nil && prevYear > 0 {
		prevAnimeWeek = fmt.Sprintf("%d-W%02d", prevYear, prevWeek)
	}

	// Count total approved (including yolo auto-approvals), total decided,
	// and check for pending across all media types.
	approved, decided, hasPending := countReviewStatus(events, albumEvents, bookEvents)
	filteredCount := countFilteredEvents(events, albumEvents, bookEvents)
	// --show-filtered is an explicit request to inspect below-cutoff items,
	// so open the TUI even when nothing is pending.
	reviewFiltered := showFiltered && filteredCount > 0

	if !hasPending && !reviewFiltered {
		if !target.Reviewed {
			if approved > 0 {
				fmt.Fprintf(os.Stderr, "All %d items auto-approved (yolo mode) for %d-W%02d.\n", approved, year, week)
				target.Reviewed = true
				if err := database.UpsertWeekState(ctx, target); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: tracking week state: %v\n", err)
				}
				return approved, nil
			}
			fmt.Fprintf(os.Stderr, "No pending releases for %d-W%02d.\n", year, week)
			return 0, nil
		}
		// target.Reviewed is true — all items were decided in a prior
		// session (manually or by yolo). Fall through to re-review menu.
	}

	if !reviewFiltered && reviewReReviewPrompt(target.Reviewed, hasPending) {
		fmt.Fprintf(os.Stderr, "All releases for %d-W%02d have already been reviewed.\n", year, week)
		for {
			fmt.Fprintf(os.Stderr, "[r] review again  [e] export choices  [q] quit\n")
			fmt.Fprintf(os.Stderr, "Choose: ")
			var choice string
			if _, err := fmt.Scanln(&choice); err != nil {
				return 0, nil
			}
			switch choice {
			case "r":
				tui, err := review.NewReviewTUIWithEvents(events, albumEvents, bookEvents, database, cfg.PosterMode, year, week, prevAnimeWeek, model.BookFormat(cfg.MediaTypes.Books.DefaultFormat))
				if err != nil {
					return 0, err
				}
				tui.SetShowFiltered(showFiltered)
				if err := tui.Run(); err != nil {
					return 0, err
				}
				apr, _, pending, dl := tui.Counts()
				approved = apr
				printReviewResult(apr, pending, dl)
				target.Reviewed = (pending == 0)
				if err := database.UpsertWeekState(ctx, target); err != nil {
					fmt.Fprintf(os.Stderr, "Warning: tracking week state: %v\n", err)
				}
				if pending > 0 {
					return 0, nil
				}
				return approved, nil
			case "e":
				printReviewExport(events, albumEvents, bookEvents)
				return 0, nil
			case "q":
				return 0, nil
			default:
				fmt.Fprintf(os.Stderr, "Invalid choice.\n")
			}
		}
	}

	// If some items are already decided, offer to review all
	if hasPending && decided > 0 {
		fmt.Fprintf(os.Stderr, "Some items already decided. [a] review all  [p] review pending only\n")
		fmt.Fprintf(os.Stderr, "Choose [p]: ")
		var choice string
		if _, err := fmt.Scanln(&choice); err != nil {
			choice = ""
		}
		if strings.ToLower(strings.TrimSpace(choice)) == "a" {
			tui, err := review.NewReviewTUIWithEvents(events, albumEvents, bookEvents, database, cfg.PosterMode, year, week, prevAnimeWeek, model.BookFormat(cfg.MediaTypes.Books.DefaultFormat))
			if err != nil {
				return 0, err
			}
			tui.SetShowFiltered(showFiltered)
			if err := tui.Run(); err != nil {
				return 0, err
			}
			apr, _, pending, dl := tui.Counts()
			approved = apr
			printReviewResult(apr, pending, dl)
			target.Reviewed = (pending == 0)
			if err := database.UpsertWeekState(ctx, target); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: tracking week state: %v\n", err)
			}
			if pending > 0 {
				return 0, nil
			}
			return approved, nil
		}
	}

	// Filtered items ride along so the TUI can switch to a filtered-only view;
	// they are hidden by default and never block review completion.
	var pendingEvents []db.EventWithTitle
	for _, ev := range events {
		if ev.Event.Status == model.StatusPending || ev.Event.Status == model.StatusFiltered {
			pendingEvents = append(pendingEvents, ev)
		}
	}

	var pendingAlbumEvents []db.EventWithAlbumRelease
	for _, ev := range albumEvents {
		if ev.Event.Status == model.StatusPending || ev.Event.Status == model.StatusFiltered {
			pendingAlbumEvents = append(pendingAlbumEvents, ev)
		}
	}

	var pendingBookEvents []db.EventWithBook
	for _, ev := range bookEvents {
		if ev.Event.Status == model.StatusPending || ev.Event.Status == model.StatusFiltered {
			pendingBookEvents = append(pendingBookEvents, ev)
		}
	}

	autoApproved := approved // yolo auto-approvals counted before TUI
	tui, err := review.NewReviewTUIWithEvents(pendingEvents, pendingAlbumEvents, pendingBookEvents, database, cfg.PosterMode, year, week, prevAnimeWeek, model.BookFormat(cfg.MediaTypes.Books.DefaultFormat))
	if err != nil {
		return 0, err
	}
	tui.SetShowFiltered(showFiltered)
	if err := tui.Run(); err != nil {
		return 0, err
	}

	apr, _, pending, _ := tui.Counts()
	approved = apr + autoApproved
	printReviewResult(approved, pending, 0)
	target.Reviewed = (pending == 0)
	if err := database.UpsertWeekState(ctx, target); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: tracking week state: %v\n", err)
	}
	if pending > 0 {
		return 0, nil
	}
	return approved, nil
}

// printReviewResult reports the outcome of a review TUI session.
func printReviewResult(approved, pending, downloaded int) {
	if pending > 0 {
		fmt.Fprintf(os.Stderr, "\n%d items still need decisions.\n", pending)
		return
	}
	switch {
	case approved > 0:
		fmt.Fprintf(os.Stderr, "\nApproved %d titles for processing.\n", approved)
	case downloaded > 0:
		fmt.Fprintf(os.Stderr, "\nAll %d items already downloaded.\n", downloaded)
	default:
		fmt.Fprintf(os.Stderr, "\nAll items rejected — nothing to process.\n")
	}
}

// countReviewStatus tallies approved, decided (non-pending), and whether any
// events are still pending across video, album, and book release events.
// countFilteredEvents counts below-cutoff events in the week's loaded events.
func countFilteredEvents(events []db.EventWithTitle, albumEvents []db.EventWithAlbumRelease, bookEvents []db.EventWithBook) int {
	n := 0
	for _, ev := range events {
		if ev.Event.Status == model.StatusFiltered {
			n++
		}
	}
	for _, ev := range albumEvents {
		if ev.Event.Status == model.StatusFiltered {
			n++
		}
	}
	for _, ev := range bookEvents {
		if ev.Event.Status == model.StatusFiltered {
			n++
		}
	}
	return n
}

func countReviewStatus(events []db.EventWithTitle, albumEvents []db.EventWithAlbumRelease, bookEvents []db.EventWithBook) (approved, decided int, hasPending bool) {
	for _, ev := range events {
		switch ev.Event.Status {
		case model.StatusApproved:
			approved++
			decided++
		case model.StatusPending:
			hasPending = true
		case model.StatusFiltered:
			// Hidden below-cutoff items must not block review completion.
		default:
			decided++
		}
	}
	for _, ev := range albumEvents {
		switch ev.Event.Status {
		case model.StatusApproved:
			approved++
			decided++
		case model.StatusPending:
			hasPending = true
		case model.StatusFiltered:
		default:
			decided++
		}
	}
	for _, ev := range bookEvents {
		switch ev.Event.Status {
		case model.StatusApproved:
			approved++
			decided++
		case model.StatusPending:
			hasPending = true
		case model.StatusFiltered:
		default:
			decided++
		}
	}
	return approved, decided, hasPending
}

// reviewReReviewPrompt reports whether the week was fully reviewed and no new
// pending items have appeared since — the "[r] review again" menu applies.
// When new pending items exist after the week was marked reviewed (e.g. a
// later discover --type music run), the review-all / review-pending prompt
// should be offered instead.
func reviewReReviewPrompt(reviewed, hasPending bool) bool {
	return reviewed && !hasPending
}

func runProcessForWeek(ctx context.Context, database *db.DB, cfg *config.Config, year, week int, typeFilter model.MediaType) error {
	var target *model.WeekState
	var err error

	if year != 0 && week != 0 {
		target, err = database.GetWeekState(ctx, year, week)
		if err != nil {
			return fmt.Errorf("finding week state: %w", err)
		}
		if target == nil {
			return fmt.Errorf("week %d-W%02d not discovered yet", year, week)
		}
	} else {
		target, err = database.GetLatestDiscoveredWeek(ctx)
		if err != nil {
			return fmt.Errorf("finding target week: %w", err)
		}
		if target == nil {
			log.Info().Msg("No weeks discovered yet.")
			log.Info().Msg("Run 'wmdl discover' first.")
			return nil
		}
	}

	year, week = target.Year, target.Week

	// Auto-approve yolo-mode items so they're processable without review
	autoApproveYoloItems(ctx, database, cfg, year, week)

	if !target.Reviewed {
		// After auto-approval, check if any non-yolo items remain pending
		pending, err := database.ListEventsByWeekAndStatus(ctx, year, week, model.StatusPending)
		if err != nil {
			return fmt.Errorf("checking pending events: %w", err)
		}
		pendingAlbums, err := database.ListAlbumReleaseEventsByWeekAndStatus(ctx, year, week, model.StatusPending)
		if err != nil {
			return fmt.Errorf("checking pending albums: %w", err)
		}
		pendingBooks, err := database.ListBookEventsByWeekAndStatus(ctx, year, week, model.StatusPending)
		if err != nil {
			return fmt.Errorf("checking pending books: %w", err)
		}
		if len(pending) == 0 && len(pendingAlbums) == 0 && len(pendingBooks) == 0 {
			target.Reviewed = true
			if err := database.UpsertWeekState(ctx, target); err != nil {
				log.Warn().Err(err).Msg("tracking week state")
			}
		} else {
			return fmt.Errorf("week %d-W%02d has not been fully reviewed — run 'wmdl review' first", year, week)
		}
	}

	allEvents, err := database.ListEventsByWeekWithTitles(ctx, year, week)
	if err != nil {
		return fmt.Errorf("loading events: %w", err)
	}
	if len(allEvents) == 0 {
		log.Info().Msgf("No video/anime releases found for week %d-W%02d.", year, week)
	}

	albumEventsForProcess, err := database.ListAlbumReleaseEventsByWeekAndStatus(ctx, year, week, model.StatusApproved)
	if err != nil {
		return fmt.Errorf("loading approved albums: %w", err)
	}
	bookEventsForProcess, err := database.ListBookEventsByWeekAndStatus(ctx, year, week, model.StatusApproved)
	if err != nil {
		return fmt.Errorf("loading approved books: %w", err)
	}

	if typeFilter != "" {
		switch typeFilter {
		case model.MediaTypeMusic:
			allEvents = nil
			bookEventsForProcess = nil
		case model.MediaTypeBook:
			allEvents = nil
			albumEventsForProcess = nil
		default:
			var filtered []db.EventWithTitle
			for _, ev := range allEvents {
				if ev.Title.MediaType == typeFilter {
					filtered = append(filtered, ev)
				}
			}
			allEvents = filtered
			albumEventsForProcess = nil
			bookEventsForProcess = nil
		}
	}

	var pending, downloaded []db.EventWithTitle
	for _, ev := range allEvents {
		switch ev.Event.Status {
		case model.StatusApproved:
			pending = append(pending, ev)
		case model.StatusDownloaded:
			downloaded = append(downloaded, ev)
		}
	}

	var events []db.EventWithTitle

	// Determine which services are needed based on active processing modes
	modes := cfg.UsedModes()

	switch {
	case len(pending) == 0 && len(downloaded) == 0 && len(albumEventsForProcess) == 0 && len(bookEventsForProcess) == 0:
		log.Info().Msgf("No processable releases for week %d-W%02d — all rejected.", year, week)
		target.Processed = true
		if err := database.UpsertWeekState(ctx, target); err != nil {
			log.Warn().Err(err).Msg("tracking week state")
		}
		return nil

	case len(downloaded) > 0 && len(pending) == 0:
		log.Info().Msgf("All %d releases for %d-W%02d already downloaded.", len(downloaded), year, week)
		if modes[config.ProcessModeYolo] {
			log.Info().Msg("yolo mode: re-processing all")
		} else if !process.PromptYesNo(ctx, "Continue anyway (re-process all)?") {
			return nil
		}
		events = downloaded

	case len(downloaded) > 0 && len(pending) > 0:
		log.Info().Msgf("%d/%d releases already downloaded for %d-W%02d.", len(downloaded), len(pending)+len(downloaded), year, week)
		for {
			log.Info().Msg("[a] re-process all  [u] only not-yet-downloaded  [q] quit")
			fmt.Fprintf(os.Stderr, "Choose: ")
			var choice string
			if _, err := fmt.Scanln(&choice); err != nil {
				return nil
			}
			switch choice {
			case "a":
				events = append(pending, downloaded...)
			case "u":
				events = pending
			case "q":
				return nil
			default:
				log.Info().Msg("Invalid choice.")
				continue
			}
			break
		}

	default:
		events = pending
	}

	exec := process.NewExecutor(log.Logger, cfg, database)

	needsProwlarr := modes[config.ProcessModeFull] || modes[config.ProcessModeProwlarrGrab]
	needsDownloader := modes[config.ProcessModeFull]

	// Split anime Phase B (airing) items — skip search, add directly to Sonarr
	var animeAiring []db.EventWithTitle
	var searchable []db.EventWithTitle
	for _, ev := range events {
		if ev.Title.MediaType == model.MediaTypeAnime && (ev.Event.Source == "jikan-airing" || ev.Event.Source == "anilist-airing" || ev.Event.Source == "tenrai-airing") {
			animeAiring = append(animeAiring, ev)
		} else {
			searchable = append(searchable, ev)
		}
	}
	events = searchable

	hasSearchable := len(events) > 0
	hasAlbums := len(albumEventsForProcess) > 0
	hasBooks := len(bookEventsForProcess) > 0
	hasAnimeAiring := len(animeAiring) > 0

	// Determine which library services are actually needed this week, based on
	// the approved items present and each media type's processing mode.
	hasMovies := false
	hasTVAnime := false
	for _, ev := range events {
		switch ev.Title.MediaType {
		case model.MediaTypeMovie:
			hasMovies = true
		case model.MediaTypeTV, model.MediaTypeAnime:
			hasTVAnime = true
		}
	}
	needsLibMode := func(m string) bool {
		return m == config.ProcessModeFull || m == config.ProcessModeArr || m == config.ProcessModeAuto || m == config.ProcessModeYolo
	}
	scope := process.LibraryScope{
		Radarr: hasMovies && needsLibMode(cfg.MediaTypeMode(model.MediaTypeMovie)),
		Sonarr: (hasTVAnime || hasAnimeAiring) && (needsLibMode(cfg.MediaTypeMode(model.MediaTypeTV)) || needsLibMode(cfg.MediaTypeMode(model.MediaTypeAnime))),
		Lidarr: hasAlbums && needsLibMode(cfg.MediaTypeMode(model.MediaTypeMusic)),
		Book:   hasBooks && needsLibMode(cfg.MediaTypeMode(model.MediaTypeBook)),
	}

	// For anime airing items with no Sonarr to add to, skip them entirely
	if !scope.Sonarr {
		animeAiring = nil
		hasAnimeAiring = false
	}

	if !hasSearchable && !hasAnimeAiring && !hasAlbums && !hasBooks {
		log.Info().Msgf("No processable releases for week %d-W%02d — all rejected or already downloaded.", year, week)
		target.Processed = true
		if err := database.UpsertWeekState(ctx, target); err != nil {
			log.Warn().Err(err).Msg("tracking week state")
		}
		return nil
	}

	// ─── Health check (mode-aware) ───────────────────────────────
	health := exec.HealthCheck(ctx, needsProwlarr, needsDownloader, scope)

	if len(health.Critical) > 0 || len(health.Warnings) > 0 {
		fmt.Fprintln(os.Stderr, "── Service health check ──")
		for _, c := range health.Critical {
			fmt.Fprintf(os.Stderr, "  ✗ %s\n", c)
		}
		for _, w := range health.Warnings {
			fmt.Fprintf(os.Stderr, "  ! %s\n", w)
		}
	}

	if len(health.Critical) > 0 {
		if modes[config.ProcessModeYolo] {
			log.Error().Msg("yolo mode: critical services unreachable, aborting")
			return fmt.Errorf("critical services unreachable")
		}
		fmt.Fprintln(os.Stderr, "  Critical services unreachable. Cannot proceed without them.")
		for {
			fmt.Fprintf(os.Stderr, "  [r] retry  [q] quit\n")
			fmt.Fprintf(os.Stderr, "  Choose: ")
			ch := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(os.Stdin)
				scanner.Scan()
				ch <- scanner.Text()
			}()
			select {
			case ans := <-ch:
				switch strings.ToLower(strings.TrimSpace(ans)) {
				case "r", "retry":
					health = exec.HealthCheck(ctx, needsProwlarr, needsDownloader, scope)
					if len(health.Critical) == 0 && len(health.Warnings) == 0 {
						fmt.Fprintln(os.Stderr, "  All services OK")
						break
					}
					if len(health.Critical) > 0 {
						continue
					}
				case "q", "quit":
					return nil
				}
			case <-ctx.Done():
				return ctx.Err()
			}
			break
		}
	}

	if len(health.Warnings) > 0 && len(health.Critical) == 0 {
		if modes[config.ProcessModeYolo] {
			log.Error().Msg("yolo mode: library services unreachable, aborting")
			return fmt.Errorf("library services unreachable")
		}
		for {
			fmt.Fprintf(os.Stderr, "  [r] retry  [p] proceed without unreachable services  [q] quit\n")
			fmt.Fprintf(os.Stderr, "  Choose: ")
			ch := make(chan string, 1)
			go func() {
				scanner := bufio.NewScanner(os.Stdin)
				scanner.Scan()
				ch <- scanner.Text()
			}()
			select {
			case ans := <-ch:
				switch strings.ToLower(strings.TrimSpace(ans)) {
				case "r", "retry":
					health = exec.HealthCheck(ctx, needsProwlarr, needsDownloader, scope)
					if len(health.Critical) > 0 {
						fmt.Fprintln(os.Stderr, "  Critical services also unreachable now.")
						return fmt.Errorf("critical services unreachable")
					}
					if len(health.Warnings) > 0 {
						continue
					}
					fmt.Fprintln(os.Stderr, "  All services OK")
				case "p", "proceed":
					// Proceed even though some library services are unreachable.
				case "q", "quit":
					return nil
				}
			case <-ctx.Done():
				return ctx.Err()
			}
			break
		}
	}

	// Derive per-service skips from the final health state (retries may have
	// recovered services). Only unreachable services are skipped.
	skips := process.ComputeLibrarySkips(scope, health.DownLibrary)
	exec.SetLibrarySkips(skips)

	// ─── Pre-warm caches (only for library services that are needed) ──
	warmCtx, warmCancel := context.WithCancel(ctx)
	defer warmCancel()

	preWarmDone := make(chan struct{}, 4)
	warmRadarr := !skips.Radarr
	warmSonarr := !skips.Sonarr
	warmLidarr := !skips.Lidarr && len(albumEventsForProcess) > 0
	warmBook := !skips.Book && hasBooks && exec.BookClientAvailable()

	if warmRadarr {
		go func() { defer func() { preWarmDone <- struct{}{} }(); exec.PreWarmRadarr(warmCtx) }()
	} else {
		preWarmDone <- struct{}{}
	}
	if warmSonarr {
		go func() { defer func() { preWarmDone <- struct{}{} }(); exec.PreWarmSonarr(warmCtx) }()
	} else {
		preWarmDone <- struct{}{}
	}
	if warmLidarr {
		go func() { defer func() { preWarmDone <- struct{}{} }(); exec.PreWarmLidarr(warmCtx) }()
	} else {
		preWarmDone <- struct{}{}
	}
	if warmBook {
		go func() { defer func() { preWarmDone <- struct{}{} }(); exec.PreWarmBookClient(warmCtx) }()
	} else {
		preWarmDone <- struct{}{}
	}
	if warmRadarr || warmSonarr || warmLidarr || warmBook {
		fmt.Fprintf(os.Stderr, "  Pre-warming library data in background...\n")
	}

	// ─── BATCH SEARCH PHASE (all background, no user interaction) ─────
	fmt.Fprintf(os.Stderr, "\n── Batch search phase ──\n")

	var primaryVideoResults []*process.SearchResult
	var musicResults []*process.MusicSearchResult
	var bookResults []*process.BookSearchResult

	if cfg.ProcessMode == config.ProcessModeBatch || cfg.ProcessMode == "" {
		// Compute Phase 3 candidates (collection gaps, earlier seasons) —
		// only for items using modes that manage a library
		var phase3Candidates []process.Phase3Candidate
		if (scope.Radarr || scope.Sonarr) && (hasSearchable || hasAnimeAiring) {
			allForPhase3 := make([]db.EventWithTitle, 0, len(events)+len(animeAiring))
			for _, ev := range events {
				mode := cfg.MediaTypeMode(ev.Title.MediaType)
				if mode == config.ProcessModeFull || mode == config.ProcessModeArr || mode == config.ProcessModeAuto || mode == config.ProcessModeYolo {
					allForPhase3 = append(allForPhase3, ev)
				}
			}
			for _, ev := range animeAiring {
				mode := cfg.MediaTypeMode(ev.Title.MediaType)
				if mode == config.ProcessModeFull || mode == config.ProcessModeArr || mode == config.ProcessModeAuto || mode == config.ProcessModeYolo {
					allForPhase3 = append(allForPhase3, ev)
				}
			}
			if len(allForPhase3) > 0 {
				phase3Candidates = exec.ComputePhase3Candidates(ctx, allForPhase3)
				if len(phase3Candidates) > 0 {
					fmt.Fprintf(os.Stderr, "  Pre-computed %d Phase 3 candidates (collection gaps + earlier seasons)\n", len(phase3Candidates))
				}
			}
		}

		// Search all primary video events (skip arr/auto/yolo items — no Prowlarr needed)
		var searchEvents []db.EventWithTitle
		for _, ev := range events {
			mode := cfg.MediaTypeMode(ev.Title.MediaType)
			if mode != config.ProcessModeArr && mode != config.ProcessModeAuto && mode != config.ProcessModeYolo {
				searchEvents = append(searchEvents, ev)
			}
		}
		if len(searchEvents) > 0 {
			log.Info().Msgf("Searching %d movie/TV release(s)...", len(searchEvents))
			primaryVideoResults = exec.SearchAll(ctx, searchEvents)
		}

		// Search all Phase 3 candidates
		if len(phase3Candidates) > 0 {
			exec.SearchAllCandidates(ctx, phase3Candidates)
		}

		// Search all music
		if hasAlbums {
			musicResults = exec.SearchMusicAll(ctx, albumEventsForProcess)
		}

		// Search all books (skip arr/auto/yolo — LL handles search)
		if hasBooks {
			bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
			if bookMode != config.ProcessModeArr && bookMode != config.ProcessModeAuto && bookMode != config.ProcessModeYolo {
				bookResults = exec.SearchBooksAll(ctx, bookEventsForProcess)
			}
		}

		// Compute and search book Phase 3 candidates (missing series members)
		if hasBooks && exec.BookClientAvailable() && exec.HCClientAvailable() && !skips.Book {
			bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
			if bookMode == config.ProcessModeFull || bookMode == config.ProcessModeProwlarrGrab {
				exec.ComputeBookPhase3Candidates(ctx, bookEventsForProcess)
				if len(exec.BookPhase3SearchPhase) > 0 {
					log.Info().Int("count", len(exec.BookPhase3SearchPhase)).Msg("book phase 3 candidates to pick")
				}
			}
		}

		// Optional notification: searches complete
		if cfg.Notifier.SearchCompleteNotify {
			notify, err := notifier.New(cfg.Notifier)
			if err == nil {
				msg := fmt.Sprintf("%d-W%02d · %d primary + %d music + %d books",
					year, week, len(events), len(albumEventsForProcess), len(bookEventsForProcess))
				if len(phase3Candidates) > 0 {
					msg += fmt.Sprintf(" + %d collection/season", len(phase3Candidates))
				}
				if err := notify.Send("wmdl: Searches Complete", msg, 5); err != nil {
					log.Warn().Err(err).Msg("sending search complete notification")
				}
			}
		}

		fmt.Fprintf(os.Stderr, "  All searches complete. Starting picker phase...\n")
	} else {
		// Interactive mode — no batch pre-search
		// Processing happens in the picker sections below
		fmt.Fprintf(os.Stderr, "  Interactive mode: processing items one at a time...\n")
	}

	// ─── PRIMARY PICKERS (movies/TV/anime, mode-aware) ──────────
	var picked []process.PickedItem
	var batchItems []*process.BatchItem
	if hasSearchable {
		if cfg.ProcessMode == config.ProcessModeBatch || cfg.ProcessMode == "" {
			// Batch mode: split results, collect all items, single TUI
			var fullResults, grabResults []*process.SearchResult
			for _, sr := range primaryVideoResults {
				mode := cfg.MediaTypeMode(sr.Event.Title.MediaType)
				if mode == config.ProcessModeProwlarrGrab {
					grabResults = append(grabResults, sr)
				} else {
					fullResults = append(fullResults, sr)
				}
			}

			// Collect video results
			for _, sr := range grabResults {
				if len(sr.Top) == 0 {
					continue
				}
				batchItems = append(batchItems, &process.BatchItem{
					ID:           fmt.Sprintf("v-%d", sr.Event.Event.ID),
					Label:        labelForSearchResult(sr),
					Releases:     sr.Top,
					SearchResult: sr,
				})
			}
			for _, sr := range fullResults {
				if len(sr.Top) == 0 {
					continue
				}
				batchItems = append(batchItems, &process.BatchItem{
					ID:           fmt.Sprintf("v-%d", sr.Event.Event.ID),
					Label:        labelForSearchResult(sr),
					Releases:     sr.Top,
					SearchResult: sr,
				})
			}
		} else {
			// Interactive mode — process one at a time
			for _, ev := range events {
				mode := cfg.MediaTypeMode(ev.Title.MediaType)
				if mode == config.ProcessModeProwlarrGrab {
					exec.SearchAndGrabOne(ctx, ev)
				} else {
					if item := exec.SearchAndPickOne(ctx, ev); item != nil {
						picked = append(picked, *item)
					}
				}
			}
		}
	}

	// ─── ARR/AUTO/YOLO MODE ITEMS (no Prowlarr search, add directly to *arr) ──
	// Handled after batch/interactive mode — these weren't searched, so construct
	// synthetic PickedItems for the library phase.
	for _, ev := range events {
		mode := cfg.MediaTypeMode(ev.Title.MediaType)
		if mode == config.ProcessModeArr || mode == config.ProcessModeAuto || mode == config.ProcessModeYolo {
			season := quality.ParseSeasonNumber(ev.Title.Title)
			picked = append(picked, process.PickedItem{Event: ev, Season: season})
		}
	}

	// ─── BATCH PICKER (single TUI for all items, batch mode only) ─────────
	var albumResults []process.MusicAlbumResult
	var bookDownloadedInfo map[int64]*process.BookDownloadInfo

	if cfg.ProcessMode == config.ProcessModeBatch || cfg.ProcessMode == "" {
		// Collect music results
		if hasAlbums {
			for _, sr := range musicResults {
				if len(sr.Top) == 0 {
					continue
				}
				batchItems = append(batchItems, &process.BatchItem{
					ID:          fmt.Sprintf("m-%d", sr.Event.Event.ID),
					Label:       fmt.Sprintf("%s - %s", sr.Event.Release.ArtistName, sr.Event.Release.Title),
					Releases:    sr.Top,
					MusicResult: sr,
				})
			}
		}

		// Collect book results (convert ParsedBookRelease to ParsedRelease for picker)
		if hasBooks {
			bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
			if bookMode != config.ProcessModeArr && bookMode != config.ProcessModeAuto && bookMode != config.ProcessModeYolo {
				for _, sr := range bookResults {
					if len(sr.Top) == 0 {
						continue
					}
					parsed := make([]quality.ParsedRelease, len(sr.Top))
					for i, br := range sr.Top {
						parsed[i] = br.ParsedRelease
					}
					batchItems = append(batchItems, &process.BatchItem{
						ID:         fmt.Sprintf("b-%d-%s", sr.Event.Event.ID, sr.Format),
						Label:      fmt.Sprintf("%s by %s [%s]", sr.Event.Book.Title, sr.Event.Author.Name, sr.Format),
						Releases:   parsed,
						BookResult: sr,
					})
				}
			}
		}

		// Collect Phase 3 items (full/prowlarr-grab mode only; arr/auto/yolo stay
		// in Phase3SearchPhase for ProcessPhase3Pickers to handle later).
		if (scope.Radarr || scope.Sonarr) && (hasSearchable || hasAnimeAiring) && len(exec.Phase3SearchPhase) > 0 {
			var remaining []process.Phase3SearchEntry
			for _, entry := range exec.Phase3SearchPhase {
				c := entry.Candidate
				mode := cfg.MediaTypeMode(c.MediaType)
				if mode == config.ProcessModeArr || mode == config.ProcessModeAuto || mode == config.ProcessModeYolo {
					remaining = append(remaining, entry)
				} else if len(entry.Top) > 0 {
					label := fmt.Sprintf("%s (%d)", c.Title, c.Year)
					if c.Season > 0 {
						label = fmt.Sprintf("Season %d - %s", c.Season, c.Title)
					}
					batchItems = append(batchItems, &process.BatchItem{
						ID:       fmt.Sprintf("p3-%d-%d", c.TmdbID, c.Season),
						Label:    label,
						Phase3:   true,
						Releases: entry.Top,
						SearchResult: &process.SearchResult{
							Event: db.EventWithTitle{
								Title: &model.Title{
									Title:     c.Title,
									Year:      c.Year,
									MediaType: c.MediaType,
									TmdbID:    c.TmdbID,
									TvdbID:    c.TvdbID,
								},
							},
							Season: c.Season,
							Top:    entry.Top,
						},
					})
				}
			}
			exec.Phase3SearchPhase = remaining
		}

		// Collect book Phase 3 items into BatchPicker
		if hasBooks && exec.BookClientAvailable() && exec.HCClientAvailable() && !skips.Book {
			bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
			if bookMode == config.ProcessModeFull || bookMode == config.ProcessModeProwlarrGrab {
				for _, sr := range exec.BookPhase3SearchPhase {
					if len(sr.Top) == 0 {
						continue
					}
					parsed := make([]quality.ParsedRelease, len(sr.Top))
					for i, br := range sr.Top {
						parsed[i] = br.ParsedRelease
					}
					batchItems = append(batchItems, &process.BatchItem{
						ID:         fmt.Sprintf("bp3-%d-%s", sr.Event.Book.HardcoverID, sr.Format),
						Label:      fmt.Sprintf("%s by %s [%s]", sr.Event.Book.Title, sr.Event.Author.Name, sr.Format),
						Releases:   parsed,
						Phase3:     true,
						BookResult: sr,
					})
				}
			}
		}

		// Run the batch picker — single TUI session
		if len(batchItems) > 0 {
			fmt.Fprintf(os.Stderr, "  Processing %d item(s) in picker...\n", len(batchItems))
			picker := process.NewBatchPicker(batchItems)
			result, err := picker.Run()
			if err != nil && !errors.Is(err, process.ErrAbort) {
				return err
			}
			if errors.Is(err, process.ErrAbort) {
				log.Info().Msg("pipeline aborted by user")
			}
			// Prompt for music trial decisions after batch picker
			if hasAlbums && cfg.Library.Lidarr.URL != "" {
				musicMode := cfg.MediaTypeMode(model.MediaTypeMusic)
				if musicMode == config.ProcessModeFull {
					for _, item := range result.Items {
						if item.MusicResult == nil || len(item.Selected) == 0 {
							continue
						}
						ae := item.MusicResult.Event.Release
						item.Trial = exec.PromptMusicTrial(ctx, ae.ArtistName, ae.ArtistMBID)
					}
				}
			}

			batchPicked, batchAlbumResults, batchBookInfo := exec.ProcessBatchResults(ctx, result.Items)
			picked = append(picked, batchPicked...)
			albumResults = batchAlbumResults
			bookDownloadedInfo = batchBookInfo
		}
	} else {
		// Interactive mode — music and book processing
		if hasAlbums {
			albumResults = exec.ProcessMusicAlbumsInteractive(ctx, albumEventsForProcess)
		}
		// Interactive book processing is handled after Phase 3
	}

	// ─── ALL LIBRARY DECISIONS ──────────────────────────────────
	if warmRadarr || warmSonarr || warmLidarr || warmBook {
		if hasSearchable || hasAnimeAiring || hasAlbums || (hasBooks && exec.BookClientAvailable()) {
			fmt.Fprintf(os.Stderr, "  Waiting for library data...\n")
			<-preWarmDone
			<-preWarmDone
			<-preWarmDone
			<-preWarmDone
		}
	}

	if len(picked) > 0 {
		exec.ProcessLibraryDecisions(ctx, picked)
	}

	if len(albumResults) > 0 {
		exec.ProcessMusicAlbumDecisions(ctx, albumResults)
	}

	// Book library decisions (add to LL)
	if hasBooks && exec.BookClientAvailable() && !skips.Book {
		bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
		var bookEvents []db.EventWithBook
		if bookMode == config.ProcessModeArr || bookMode == config.ProcessModeAuto || bookMode == config.ProcessModeYolo || bookMode == config.ProcessModeFull {
			bookEvents = bookEventsForProcess
		} else if len(bookDownloadedInfo) > 0 {
			bookEvents = bookEventsForProcess
		}
		if len(bookEvents) > 0 {
			exec.ProcessBookLibraryDecisions(ctx, bookEvents, bookDownloadedInfo)
		}
	}

	// ─── Anime Phase B processing (airing items) ─────────────────
	if !skips.Sonarr {
		for _, ae := range animeAiring {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			mode := cfg.MediaTypeMode(ae.Title.MediaType)
			searchNow := mode == config.ProcessModeArr || mode == config.ProcessModeAuto || mode == config.ProcessModeYolo
			series, err := exec.AddAiringAnimeToSonarr(ctx, ae, searchNow)
			if err != nil {
				log.Warn().Err(err).Str("title", ae.Title.Title).Msg("error adding airing anime to Sonarr")
				continue
			}
			if series == nil {
				continue
			}
			if err := database.UpdateReleaseEventStatus(ctx, ae.Event.ID, model.StatusDownloaded); err != nil {
				log.Warn().Err(err).Msg("updating anime event status")
			}
			exec.SearchAiringAnimeEarlierSeasons(ctx, ae, series)
		}
	}

	// ─── PHASE 3 PICKERS (collection movies + earlier seasons) ──
	exec.ProcessPhase3Pickers(ctx)

	// ─── Book interactive processing (search+download only) ─────
	var bookInteractiveInfo map[int64]*process.BookDownloadInfo
	if hasBooks && cfg.ProcessMode != config.ProcessModeBatch && cfg.ProcessMode != "" {
		bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
		if bookMode == config.ProcessModeFull {
			bookInteractiveInfo = exec.ProcessBooks(ctx, bookEventsForProcess)
		}
	}

	// Book library decisions for interactive mode (if not already handled above)
	if hasBooks && exec.BookClientAvailable() && !skips.Book && cfg.ProcessMode != config.ProcessModeBatch && cfg.ProcessMode != "" {
		bookMode := cfg.MediaTypeMode(model.MediaTypeBook)
		var bookEvents []db.EventWithBook
		if bookMode == config.ProcessModeArr || bookMode == config.ProcessModeAuto || bookMode == config.ProcessModeYolo || bookMode == config.ProcessModeFull {
			bookEvents = bookEventsForProcess
		} else if len(bookInteractiveInfo) > 0 {
			bookEvents = bookEventsForProcess
		}
		if len(bookEvents) > 0 {
			exec.ProcessBookLibraryDecisions(ctx, bookEvents, bookInteractiveInfo)
		}
	}

	if hasSearchable || hasAnimeAiring || hasAlbums || hasBooks {
		target.Processed = true
		if err := database.UpsertWeekState(ctx, target); err != nil {
			log.Warn().Err(err).Msg("tracking week state")
		}
	}

	if len(exec.Unfound) > 0 {
		log.Warn().Msgf("No results found for %d item(s):", len(exec.Unfound))
		for _, u := range exec.Unfound {
			log.Info().Str("title", u).Msg("unfound")
		}
	}

	if len(exec.Skipped) > 0 {
		log.Warn().Msgf("Skipped %d item(s):", len(exec.Skipped))
		for _, s := range exec.Skipped {
			log.Info().Str("title", s).Msg("skipped")
		}
	}

	// ─── Yolo notification: send summary if notifier is configured ──
	if modes[config.ProcessModeYolo] && cfg.Notifier.Service != "" {
		notify, nErr := notifier.New(cfg.Notifier)
		if nErr == nil {
			msg := fmt.Sprintf("%d-W%02d processed", year, week)
			if len(picked) > 0 {
				msg += fmt.Sprintf(" · %d movies/TV added to *arr", len(picked))
			}
			if len(albumResults) > 0 {
				msg += fmt.Sprintf(" · %d albums added", len(albumResults))
			}
			if hasBooks && len(bookResults) > 0 {
				msg += fmt.Sprintf(" · %d books", len(bookResults))
			}
			if err := notify.Send("wmdl: Yolo Complete", msg, 5); err != nil {
				log.Warn().Err(err).Msg("sending yolo complete notification")
			}
		}
	}

	return nil
}

// autoApproveYoloItems sets all pending events with yolo mode to approved,
// bypassing the review TUI. Safe to call multiple times (idempotent).
func autoApproveYoloItems(ctx context.Context, database *db.DB, cfg *config.Config, year, week int) {
	events, err := database.ListEventsByWeekWithTitles(ctx, year, week)
	if err != nil {
		log.Warn().Err(err).Msg("loading events for yolo auto-approve")
		return
	}
	for _, ev := range events {
		if ev.Event.Status == model.StatusPending && cfg.MediaTypeMode(ev.Title.MediaType) == config.ProcessModeYolo {
			if err := database.UpdateReleaseEventStatus(ctx, ev.Event.ID, model.StatusApproved); err != nil {
				log.Warn().Err(err).Str("title", ev.Title.Title).Msg("yolo auto-approve failed")
			} else {
				log.Info().Str("title", ev.Title.Title).Msg("auto-approved (yolo mode)")
			}
		}
	}

	albumEvents, err := database.ListAlbumReleaseEventsByWeek(ctx, year, week)
	if err != nil {
		log.Warn().Err(err).Msg("loading album events for yolo auto-approve")
		return
	}
	for _, ae := range albumEvents {
		if ae.Event.Status == model.StatusPending && cfg.MediaTypeMode(model.MediaTypeMusic) == config.ProcessModeYolo {
			if err := database.UpdateAlbumReleaseEventStatus(ctx, ae.Event.ID, model.StatusApproved); err != nil {
				log.Warn().Err(err).Str("album", ae.Release.Title).Msg("yolo auto-approve failed")
			} else {
				log.Info().Str("album", ae.Release.Title).Str("artist", ae.Release.ArtistName).Msg("auto-approved (yolo mode)")
			}
		}
	}

	bookEvents, err := database.ListBookEventsByWeek(ctx, year, week)
	if err != nil {
		log.Warn().Err(err).Msg("loading book events for yolo auto-approve")
		return
	}
	for _, be := range bookEvents {
		if be.Event.Status == model.StatusPending && cfg.MediaTypeMode(model.MediaTypeBook) == config.ProcessModeYolo {
			if err := database.UpdateBookReleaseEventStatus(ctx, be.Event.ID, model.StatusApproved); err != nil {
				log.Warn().Err(err).Str("book", be.Book.Title).Msg("yolo auto-approve failed")
			} else {
				log.Info().Str("book", be.Book.Title).Str("author", be.Author.Name).Msg("auto-approved (yolo mode)")
			}
		}
	}
}

func labelForSearchResult(sr *process.SearchResult) string {
	if sr.Event.Title.Year > 0 {
		return fmt.Sprintf("%s (%d)", sr.Event.Title.Title, sr.Event.Title.Year)
	}
	return sr.Event.Title.Title
}
