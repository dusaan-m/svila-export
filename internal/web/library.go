package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/web/views"
)

const libraryCacheTTL = 2 * time.Minute

type libraryCacheEntry struct {
	result    *svila.LibraryResult
	limit     int
	fetchedAt time.Time
	expiresAt time.Time
}

type libraryQueuePayload struct {
	URL          string `json:"url"`
	VideoID      string `json:"video_id"`
	VideoIDCamel string `json:"videoId"`
	Title        string `json:"title"`
	Force        bool   `json:"force"`
	WaitForSvila bool   `json:"wait_for_svila"`
	WaitCamel    bool   `json:"waitForSvila"`
	DownloadOnly *bool  `json:"download_only"`
	DownloadCaml *bool  `json:"downloadOnly"`
}

type libraryItemJSON struct {
	VideoID            string  `json:"videoId"`
	CanonicalURL       string  `json:"canonicalUrl"`
	Title              string  `json:"title"`
	MatchDate          string  `json:"matchDate,omitempty"`
	ClubName           string  `json:"clubName,omitempty"`
	CourtName          string  `json:"courtName,omitempty"`
	DurationSeconds    float64 `json:"durationSeconds,omitempty"`
	Playable           bool    `json:"playable"`
	Shared             bool    `json:"shared"`
	MediaStorageStatus string  `json:"mediaStorageStatus,omitempty"`
	ColdArchived       bool    `json:"coldArchived,omitempty"`
	ThumbnailURL       string  `json:"thumbnailUrl,omitempty"`
	StatusKind         string  `json:"statusKind"`
	BadgeLabel         string  `json:"badgeLabel,omitempty"`
	StatusDetail       string  `json:"statusDetail,omitempty"`
	ExistingJobID      string  `json:"existingJobId,omitempty"`
	YouTubeURL         string  `json:"youtubeUrl,omitempty"`
	CanQueue           bool    `json:"canQueue"`
}

func (s *Server) getCachedLibrary(userID string, limit int) (*svila.LibraryResult, time.Time, bool) {
	return s.getCachedLibraryWithMaxAge(userID, limit, libraryCacheTTL)
}

func (s *Server) getCachedLibraryWithMaxAge(userID string, limit int, maxAge time.Duration) (*svila.LibraryResult, time.Time, bool) {
	s.libCacheMu.RLock()
	entry, ok := s.libCache[userID]
	s.libCacheMu.RUnlock()
	if !ok || entry.result == nil {
		return nil, time.Time{}, false
	}
	now := s.now()
	if !now.Before(entry.expiresAt) {
		return nil, time.Time{}, false
	}
	if maxAge > 0 && now.Sub(entry.fetchedAt) >= maxAge {
		return nil, time.Time{}, false
	}
	if limit > 0 && entry.limit > 0 && limit > entry.limit {
		return nil, time.Time{}, false
	}
	res := entry.result
	if limit > 0 && len(res.Items) > limit {
		sliced := *res
		sliced.Items = append([]svila.LibraryItem(nil), res.Items[:limit]...)
		res = &sliced
	}
	return res, entry.fetchedAt, true
}

func (s *Server) findCachedLibraryItem(userID, videoID string) (svila.LibraryItem, bool) {
	res, _, ok := s.getCachedLibrary(userID, 0)
	if !ok || res == nil {
		return svila.LibraryItem{}, false
	}
	for _, item := range res.Items {
		if item.VideoID == videoID {
			return item, true
		}
	}
	return svila.LibraryItem{}, false
}

func (s *Server) setCachedLibrary(userID string, limit int, res *svila.LibraryResult, fetchedAt time.Time) {
	if res == nil {
		return
	}
	s.libCacheMu.Lock()
	if s.libCache == nil {
		s.libCache = make(map[string]libraryCacheEntry)
	}
	// Avoid replacing a larger unexpired cache entry with a smaller ?limit=N query.
	if existing, ok := s.libCache[userID]; ok && fetchedAt.Before(existing.expiresAt) && existing.limit > limit {
		s.libCacheMu.Unlock()
		return
	}
	s.libCache[userID] = libraryCacheEntry{
		result:    res,
		limit:     limit,
		fetchedAt: fetchedAt,
		expiresAt: fetchedAt.Add(libraryCacheTTL),
	}
	s.libCacheMu.Unlock()
}

func (s *Server) invalidateLibraryCache(userID string) {
	s.libCacheMu.Lock()
	delete(s.libCache, userID)
	s.libCacheMu.Unlock()
}

func (s *Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for library failed", "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	forceRefresh := isTruthyFlag(r.URL.Query().Get("refresh"))
	data := s.loadLibraryViewData(r.Context(), user, settings, forceRefresh, svila.DefaultLibraryLimit)
	s.renderTempl(w, r, http.StatusOK, views.LibraryPage(data))
}

func (s *Server) handleLibraryPartial(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for library partial failed", "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	forceRefresh := isTruthyFlag(r.URL.Query().Get("refresh"))
	data := s.loadLibraryViewData(r.Context(), user, settings, forceRefresh, svila.DefaultLibraryLimit)
	s.renderTempl(w, r, http.StatusOK, views.LibraryContent(data))
}

func (s *Server) handleLibraryAPI(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for library API failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}

	forceRefresh := isTruthyFlag(r.URL.Query().Get("refresh"))
	limit := svila.DefaultLibraryLimit
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		if parsed, parseErr := strconv.Atoi(rawLimit); parseErr == nil && parsed > 0 {
			limit = parsed
		}
	}

	data := s.loadLibraryViewData(r.Context(), user, settings, forceRefresh, limit)
	if data.LoadError != "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"configured": data.SvilaConfigured,
			"items":      []libraryItemJSON{},
			"warnings":   data.Warnings,
			"error":      data.LoadError,
			"authFailed": data.AuthFailed,
		})
		return
	}

	items := make([]libraryItemJSON, 0, len(data.Items))
	for _, vm := range data.Items {
		items = append(items, libraryItemJSON{
			VideoID:            vm.Item.VideoID,
			CanonicalURL:       vm.Item.CanonicalURL,
			Title:              vm.DisplayTitle,
			MatchDate:          vm.Item.MatchDate,
			ClubName:           vm.Item.ClubName,
			CourtName:          vm.Item.CourtName,
			DurationSeconds:    vm.Item.DurationSeconds,
			Playable:           vm.Item.Playable,
			Shared:             vm.Item.Shared,
			MediaStorageStatus: vm.Item.MediaStorageStatus,
			ColdArchived:       vm.ColdArchived,
			ThumbnailURL:       vm.ThumbnailURL,
			StatusKind:         vm.StatusKind,
			BadgeLabel:         vm.BadgeLabel,
			StatusDetail:       vm.StatusDetail,
			ExistingJobID:      vm.ExistingJobID,
			YouTubeURL:         vm.YouTubeURL,
			CanQueue:           vm.CanQueue,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"configured": data.SvilaConfigured,
		"items":      items,
		"warnings":   data.Warnings,
		"fetchedAt":  data.FetchedAt,
	})
}

func (s *Server) handleLibraryQueue(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for library queue failed", "err", err)
		s.respondLibraryQueueError(w, r, http.StatusInternalServerError, "Transfer failed", "Failed to load user settings.")
		return
	}

	input, videoIDHint, err := parseLibraryQueueInput(w, r)
	if err != nil {
		s.respondLibraryQueueError(w, r, http.StatusBadRequest, "Invalid request", err.Error())
		return
	}

	created, err := s.jobs.Submit(r.Context(), user.ID, input)
	if err != nil {
		var dupErr *jobs.DuplicateError
		if errors.As(err, &dupErr) {
			if isHTMX(r) {
				vm := s.buildLibraryItemFromDB(r.Context(), user.ID, dupErr.Existing.SvilaVideoID, settings.DefaultTitleTemplate, dupErr.Existing)
				title := "Match already transferred"
				detail := "This match already exists in your transfer history."
				if dupErr.Active {
					title = "Transfer already in progress"
					detail = "This match is already queued or running."
				}
				s.renderTempl(w, r, http.StatusConflict, views.LibraryQueueHTMXResponse(vm, settings.DefaultUploadEnabled, "amber", title, detail, dupErr.Existing.ID))
				return
			}
			writeDuplicateJSON(w, dupErr)
			return
		}

		if isInvalidJobInputError(err) {
			s.respondLibraryQueueError(w, r, http.StatusBadRequest, "Could not queue match", err.Error())
			return
		}

		s.logger.Error("queue library match failed", "video_id", videoIDHint, "err", err)
		s.respondLibraryQueueError(w, r, http.StatusInternalServerError, "Queue failed", "Internal server error.")
		return
	}

	if isHTMX(r) {
		vm := s.buildLibraryItemFromDB(r.Context(), user.ID, created.SvilaVideoID, settings.DefaultTitleTemplate, *created)
		alertTitle := "Queued transfer"
		detail := "Added to the transfer queue."
		if created.Status == db.JobStatusWaitingSvila {
			alertTitle = "Watching Svila"
			detail = "Will start transferring automatically as soon as Svila finishes processing."
		} else if !created.UploadEnabled {
			detail = "Added to the transfer queue (Download only)."
		}
		s.renderTempl(w, r, http.StatusCreated, views.LibraryQueueHTMXResponse(vm, settings.DefaultUploadEnabled, "emerald", alertTitle, detail, created.ID))
		return
	}

	if prefersJSON(r) {
		writeJSON(w, http.StatusCreated, jobToJSON(*created))
		return
	}

	http.Redirect(w, r, "/library", http.StatusSeeOther)
}

func (s *Server) respondLibraryQueueError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#library-feedback")
		w.Header().Set("HX-Reswap", "innerHTML")
		s.renderTempl(w, r, status, views.TransferAlert("red", title, detail))
		return
	}
	writeJSON(w, status, map[string]string{"error": detail})
}

func (s *Server) loadLibraryViewData(
	ctx context.Context,
	user *db.User,
	settings *db.UserSettings,
	forceRefresh bool,
	limit int,
) views.LibraryData {
	configured := strings.TrimSpace(settings.SvilaEmail) != "" && len(settings.SvilaPasswordEnc) > 0
	data := views.LibraryData{
		Meta:                 s.buildPageMeta("Library", "library", user, settings),
		SvilaConfigured:      configured,
		SvilaEmail:           settings.SvilaEmail,
		DefaultUploadEnabled: settings.DefaultUploadEnabled,
	}
	if !configured {
		return data
	}

	pass, err := s.sealer.DecryptString(settings.SvilaPasswordEnc)
	if err != nil || pass == "" {
		data.LoadError = "Could not decrypt the saved Svila password. Re-save your Svila credentials in Settings."
		data.AuthFailed = true
		return data
	}

	var res *svila.LibraryResult
	if !forceRefresh {
		if cached, fetchedAt, ok := s.getCachedLibrary(user.ID, limit); ok {
			res = cached
			t := fetchedAt
			data.FetchedAt = &t
		}
	}

	if res == nil {
		if s.library == nil {
			data.LoadError = "Svila library browser is unavailable."
			return data
		}
		libCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()

		fetched, fetchErr := s.library.ListRecordings(libCtx, svila.Credentials{
			Email:    settings.SvilaEmail,
			Password: pass,
		}, svila.LibraryListOptions{
			Limit:         limit,
			IncludeActive: true,
		})
		if fetchErr != nil {
			if errors.Is(fetchErr, svila.ErrAuthFailed) || errors.Is(fetchErr, svila.ErrMissingCredentials) {
				data.AuthFailed = true
				data.LoadError = "Svila rejected the saved email or password. Update your Svila credentials in Settings."
			} else if errors.Is(fetchErr, svila.ErrAccessDenied) {
				data.LoadError = "Svila denied access to the recordings list (Firestore query permissions may have changed). You can still paste or share links directly on Transfers."
			} else {
				data.LoadError = fmt.Sprintf("Could not load recordings from Svila right now (%v). You can still queue matches by link on Transfers.", fetchErr)
			}
			return data
		}
		res = fetched
		now := s.now()
		s.setCachedLibrary(user.ID, limit, res, now)
		data.FetchedAt = &now
	}

	if res == nil {
		return data
	}

	data.Warnings = append([]string(nil), res.Warnings...)
	if len(res.Items) == 0 {
		return data
	}

	videoIDs := make([]string, 0, len(res.Items))
	for _, item := range res.Items {
		videoIDs = append(videoIDs, item.VideoID)
	}

	jobsByVideoID := make(map[string][]db.Job)
	matchedJobs, jobErr := s.store.ListJobsByUserAndSvilaIDs(ctx, user.ID, videoIDs)
	if jobErr != nil {
		s.logger.Warn("lookup matching jobs for library failed", "user_id", user.ID, "err", jobErr)
	} else {
		for _, j := range matchedJobs {
			jobsByVideoID[j.SvilaVideoID] = append(jobsByVideoID[j.SvilaVideoID], j)
		}
	}

	items := make([]views.LibraryItemViewModel, 0, len(res.Items))
	for _, item := range res.Items {
		items = append(items, buildLibraryItemViewModel(item, jobsByVideoID[item.VideoID], settings.DefaultTitleTemplate))
	}
	data.Items = items
	return data
}

func (s *Server) buildLibraryItemFromDB(ctx context.Context, userID, videoID, titleTemplate string, fallbackJob db.Job) views.LibraryItemViewModel {
	item, ok := s.findCachedLibraryItem(userID, videoID)
	if !ok {
		item = svila.LibraryItem{
			VideoID:      videoID,
			CanonicalURL: fallbackJob.SourceURL,
			Playable:     true,
			MatchDate:    fallbackJob.MatchDate,
			Title:        fallbackJob.Title,
		}
		if item.CanonicalURL == "" {
			item.CanonicalURL = "https://app.svila.ai/videos/" + videoID
		}
		if meta := jobs.ParseSvilaMeta(fallbackJob.SvilaMetaJSON); meta != nil {
			item.Metadata = *meta
			item.ClubName = meta.ClubName
			item.CourtName = meta.CourtDisplay()
			item.DurationSeconds = meta.DurationSeconds
			item.StartTime = meta.StartTime
			item.ThumbnailURL = meta.ThumbnailURL
			item.MediaStorageStatus = meta.MediaStorageStatus
			if meta.IsColdArchived() {
				item.Playable = false
			}
		}
	}

	related, err := s.store.ListJobsByUserAndSvilaIDs(ctx, userID, []string{videoID})
	if err != nil || len(related) == 0 {
		related = []db.Job{fallbackJob}
	}
	return buildLibraryItemViewModel(item, related, titleTemplate)
}

func buildLibraryItemViewModel(item svila.LibraryItem, relatedJobs []db.Job, titleTemplate string) views.LibraryItemViewModel {
	coldArchived := item.IsColdArchived()
	if coldArchived {
		item.Playable = false
	}

	displayTitle := strings.TrimSpace(item.Metadata.SessionName)
	if displayTitle == "" {
		displayTitle = svila.RenderTitleFromMetadata(titleTemplate, item.MatchDate, item.Metadata, time.Local)
	}

	var metaParts []string
	if item.MatchDate != "" {
		metaParts = append(metaParts, item.MatchDate)
	}
	if ts := item.StartTime; ts != nil {
		metaParts = append(metaParts, ts.Local().Format("15:04"))
	} else if item.CreatedAt != nil {
		metaParts = append(metaParts, item.CreatedAt.Local().Format("15:04"))
	}
	if club := strings.TrimSpace(item.ClubName); club != "" {
		metaParts = append(metaParts, club)
	}
	if court := strings.TrimSpace(item.CourtName); court != "" {
		metaParts = append(metaParts, court)
	}
	if item.DurationSeconds > 0 {
		metaParts = append(metaParts, views.FormatDuration(item.DurationSeconds))
	}

	vm := views.LibraryItemViewModel{
		Item:         item,
		DisplayTitle: displayTitle,
		SummaryLine:  strings.Join(metaParts, " · "),
		ThumbnailURL: sanitizeHTTPSURL(item.ThumbnailURL),
		StatusKind:   "new",
		CanQueue:     true,
		ColdArchived: coldArchived,
	}

	for _, j := range relatedJobs {
		if j.IsInFlightTransfer() {
			if j.Status == db.JobStatusWaitingSvila {
				vm.StatusKind = "waiting_svila"
				vm.BadgeLabel = "Waiting for Svila"
				vm.BadgeClass = "chip-amber"
				vm.BadgePulse = true
			} else {
				vm.StatusKind = "in_queue"
				vm.BadgeLabel = "In Queue"
				vm.BadgeClass = "chip-blue"
				vm.BadgePulse = j.IsRunningTransfer()
			}
			vm.ExistingJobID = j.ID
			vm.StatusDetail = j.Message
			if j.Status == db.JobStatusQueued && j.QueuePosition != nil && *j.QueuePosition > 0 {
				vm.StatusDetail = fmt.Sprintf("Queue #%d · %s", *j.QueuePosition, j.Message)
			}
			vm.CanQueue = false
			return vm
		}
	}

	for _, j := range relatedJobs {
		if j.YouTubeVideoID != "" && (j.Status == db.JobStatusCompleted || j.Status == db.JobStatusYouTubeProcessing) {
			vm.StatusKind = "on_youtube"
			vm.BadgeLabel = "Already on YouTube"
			vm.BadgeClass = "chip-emerald"
			vm.ExistingJobID = j.ID
			vm.YouTubeURL = sanitizeHTTPSURL(j.YouTubeURL)
			if vm.YouTubeURL == "" {
				vm.YouTubeURL = "https://www.youtube.com/watch?v=" + url.QueryEscape(j.YouTubeVideoID)
			}
			vm.CanQueue = item.Playable
			return vm
		}
	}

	for _, j := range relatedJobs {
		if (j.Status == db.JobStatusCompleted && j.YouTubeVideoID == "") ||
			j.Status == db.JobStatusReady ||
			j.MP4State == db.ArtifactStateAvailable {
			vm.StatusKind = "downloaded"
			vm.BadgeLabel = "Downloaded"
			vm.BadgeClass = "chip-emerald"
			if j.Status == db.JobStatusReady {
				vm.BadgeClass = "chip-amber"
				vm.StatusDetail = "Ready to upload"
			}
			vm.ExistingJobID = j.ID
			vm.CanQueue = item.Playable
			return vm
		}
	}

	if coldArchived {
		vm.StatusKind = "cold_archive"
		vm.BadgeLabel = "Cold archive"
		vm.BadgeClass = "chip-amber-muted"
		vm.StatusDetail = "Ask support@svila.ai to restore this recording. Refresh the library after they confirm."
		vm.CanQueue = false
		return vm
	}

	if !item.Playable {
		vm.StatusKind = "unavailable"
		if item.IsActiveRecording() {
			vm.BadgeLabel = "Recording on Svila"
			vm.BadgeClass = "chip-amber"
			vm.BadgePulse = true
		} else {
			vm.BadgeLabel = "Processing on Svila"
			vm.BadgeClass = "chip-neutral"
		}
		vm.CanQueue = false
		vm.CanWait = true
		return vm
	}

	return vm
}

func parseLibraryQueueInput(w http.ResponseWriter, r *http.Request) (jobs.CreateJobInput, string, error) {
	if isJSONContentType(r) {
		var p libraryQueuePayload
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&p); err != nil {
			return jobs.CreateJobInput{}, "", errors.New("invalid JSON request body")
		}
		videoID := strings.TrimSpace(p.VideoID)
		if videoID == "" {
			videoID = strings.TrimSpace(p.VideoIDCamel)
		}
		targetURL := strings.TrimSpace(p.URL)
		if targetURL == "" && videoID != "" {
			targetURL = "https://app.svila.ai/videos/" + videoID
		}
		in := jobs.CreateJobInput{
			URL:          targetURL,
			Title:        strings.TrimSpace(p.Title),
			Force:        p.Force,
			WaitForSvila: p.WaitForSvila || p.WaitCamel,
		}
		if v := coalescePtr(p.DownloadOnly, p.DownloadCaml); v != nil {
			in.HasUploadEnabled = true
			in.UploadEnabled = !*v
		}
		return in, videoID, nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if err := r.ParseForm(); err != nil {
		return jobs.CreateJobInput{}, "", errors.New("invalid form submission")
	}
	videoID := strings.TrimSpace(r.FormValue("video_id"))
	targetURL := strings.TrimSpace(r.FormValue("url"))
	if targetURL == "" && videoID != "" {
		targetURL = "https://app.svila.ai/videos/" + videoID
	}
	in := jobs.CreateJobInput{
		URL:          targetURL,
		Title:        strings.TrimSpace(r.FormValue("title")),
		Force:        isTruthyFlag(r.FormValue("force")),
		WaitForSvila: isTruthyFlag(r.FormValue("wait_for_svila")),
	}
	if r.PostForm.Has("download_only") {
		in.HasUploadEnabled = true
		in.UploadEnabled = !isTruthyFlag(r.FormValue("download_only"))
	}
	return in, videoID, nil
}

func sanitizeHTTPSURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return ""
	}
	return u.String()
}
