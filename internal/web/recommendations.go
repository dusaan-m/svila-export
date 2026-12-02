package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/web/views"
)

const (
	recommendationWindow   = 24 * time.Hour
	recommendationMaxItems = 3
	recommendationCacheTTL = 25 * time.Second
)

type recommendationItemJSON struct {
	VideoID           string  `json:"videoId"`
	CanonicalURL      string  `json:"canonicalUrl"`
	Title             string  `json:"title"`
	SummaryLine       string  `json:"summaryLine,omitempty"`
	RelativeTime      string  `json:"relativeTime,omitempty"`
	MatchDate         string  `json:"matchDate,omitempty"`
	ClubName          string  `json:"clubName,omitempty"`
	CourtName         string  `json:"courtName,omitempty"`
	DurationSeconds   float64 `json:"durationSeconds,omitempty"`
	ThumbnailURL      string  `json:"thumbnailUrl,omitempty"`
	Shared            bool    `json:"shared"`
	Playable          bool    `json:"playable"`
	IsActiveRecording bool    `json:"isActiveRecording"`
	StatusLabel       string  `json:"statusLabel,omitempty"`
}

type recommendationDismissPayload struct {
	VideoID      string `json:"video_id"`
	VideoIDCamel string `json:"videoId"`
}

func (s *Server) handleRecommendationsPartial(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for recommendations failed", "err", err)
		w.WriteHeader(http.StatusOK)
		return
	}

	maxAge := recommendationCacheTTL
	if isTruthyFlag(r.URL.Query().Get("refresh")) {
		maxAge = 0
	}

	data := s.loadRecommendationsData(r.Context(), user, settings, maxAge)
	s.renderTempl(w, r, http.StatusOK, views.RecommendationsCard(data))
}

func (s *Server) handleRecommendationsAPI(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for recommendations API failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load settings"})
		return
	}

	maxAge := recommendationCacheTTL
	if isTruthyFlag(r.URL.Query().Get("refresh")) {
		maxAge = 0
	}

	data := s.loadRecommendationsData(r.Context(), user, settings, maxAge)
	items := make([]recommendationItemJSON, 0, len(data.Items))
	for _, vm := range data.Items {
		items = append(items, recommendationItemJSON{
			VideoID:           vm.Item.VideoID,
			CanonicalURL:      vm.Item.CanonicalURL,
			Title:             vm.DisplayTitle,
			SummaryLine:       vm.SummaryLine,
			RelativeTime:      vm.RelativeTime,
			MatchDate:         vm.Item.MatchDate,
			ClubName:          vm.Item.ClubName,
			CourtName:         vm.Item.CourtName,
			DurationSeconds:   vm.Item.DurationSeconds,
			ThumbnailURL:      vm.ThumbnailURL,
			Shared:            vm.Item.Shared,
			Playable:          vm.Item.Playable,
			IsActiveRecording: vm.IsActiveRecording,
			StatusLabel:       vm.StatusLabel,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
	})
}

func (s *Server) handleRecommendationStart(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for recommendation start failed", "err", err)
		s.respondRecommendationError(w, r, http.StatusInternalServerError, "Transfer failed", "Failed to load user settings.")
		return
	}

	input, videoIDHint, err := parseLibraryQueueInput(w, r)
	if err != nil {
		s.respondRecommendationError(w, r, http.StatusBadRequest, "Invalid request", err.Error())
		return
	}

	created, err := s.jobs.Submit(r.Context(), user.ID, input)
	if err != nil {
		var dupErr *jobs.DuplicateError
		if errors.As(err, &dupErr) {
			if isHTMX(r) {
				recs := s.loadRecommendationsData(r.Context(), user, settings, libraryCacheTTL)
				title := "Match already transferred"
				detail := "This match already exists in your transfer history."
				if dupErr.Active {
					title = "Transfer already in progress"
					detail = "This match is already queued or running."
				}
				s.renderTempl(w, r, http.StatusConflict, views.RecommendationsDuplicateHTMXResponse(recs, "amber", title, detail))
				return
			}
			writeDuplicateJSON(w, dupErr)
			return
		}

		if isInvalidJobInputError(err) {
			s.respondRecommendationError(w, r, http.StatusBadRequest, "Could not start transfer", err.Error())
			return
		}

		s.logger.Error("start recommended transfer failed", "video_id", videoIDHint, "err", err)
		s.respondRecommendationError(w, r, http.StatusInternalServerError, "Transfer failed", "Internal server error.")
		return
	}

	if isHTMX(r) {
		recs := s.loadRecommendationsData(r.Context(), user, settings, libraryCacheTTL)
		rows, listErr := s.store.ListJobsByUser(r.Context(), user.ID, 100)
		if listErr != nil {
			s.logger.Error("list jobs after recommendation start failed", "err", listErr)
			s.renderTempl(w, r, http.StatusCreated, views.RecommendationsCard(recs))
			return
		}
		playlists, _ := s.loadPlaylistOptions(r.Context(), user.ID, settings, false)
		active, history := partitionJobViewModels(rows, playlists)
		s.renderTempl(w, r, http.StatusCreated, views.RecommendationsStartHTMXResponse(recs, active, history))
		return
	}

	if prefersJSON(r) {
		writeJSON(w, http.StatusCreated, jobToJSON(*created))
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) handleRecommendationDismiss(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings for recommendation dismiss failed", "err", err)
		s.respondRecommendationError(w, r, http.StatusInternalServerError, "Dismiss failed", "Failed to load user settings.")
		return
	}

	videoID, err := parseRecommendationDismissInput(w, r)
	if err != nil {
		s.respondRecommendationError(w, r, http.StatusBadRequest, "Invalid request", err.Error())
		return
	}

	if err := s.store.DismissRecommendation(r.Context(), user.ID, videoID, s.now()); err != nil {
		s.logger.Error("dismiss recommendation failed", "video_id", videoID, "err", err)
		s.respondRecommendationError(w, r, http.StatusInternalServerError, "Dismiss failed", "Could not dismiss recommendation.")
		return
	}

	if isHTMX(r) {
		recs := s.loadRecommendationsData(r.Context(), user, settings, libraryCacheTTL)
		s.renderTempl(w, r, http.StatusOK, views.RecommendationsCard(recs))
		return
	}

	if prefersJSON(r) {
		writeJSON(w, http.StatusOK, map[string]any{"dismissed": true, "videoId": videoID})
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) respondRecommendationError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#transfer-feedback")
		w.Header().Set("HX-Reswap", "innerHTML")
		s.renderTempl(w, r, status, views.TransferAlert("red", title, detail))
		return
	}
	writeJSON(w, status, map[string]string{"error": detail})
}

func (s *Server) loadRecommendationsData(
	ctx context.Context,
	user *db.User,
	settings *db.UserSettings,
	cacheMaxAge time.Duration,
) views.RecommendationsData {
	data := views.RecommendationsData{
		DefaultUploadEnabled: settings.DefaultUploadEnabled,
	}

	if strings.TrimSpace(settings.SvilaEmail) == "" || len(settings.SvilaPasswordEnc) == 0 || s.library == nil {
		return data
	}

	pass, err := s.sealer.DecryptString(settings.SvilaPasswordEnc)
	if err != nil || pass == "" {
		return data
	}

	var res *svila.LibraryResult
	if cacheMaxAge > 0 {
		if cached, _, ok := s.getCachedLibraryWithMaxAge(user.ID, svila.DefaultLibraryLimit, cacheMaxAge); ok {
			res = cached
		}
	}

	if res == nil {
		libCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		fetched, fetchErr := s.library.ListRecordings(libCtx, svila.Credentials{
			Email:    settings.SvilaEmail,
			Password: pass,
		}, svila.LibraryListOptions{
			Limit:         svila.DefaultLibraryLimit,
			IncludeActive: true,
		})
		if fetchErr != nil {
			s.logger.Debug("recommendations svila fetch skipped", "user_id", user.ID, "err", fetchErr)
			return data
		}
		res = fetched
		s.setCachedLibrary(user.ID, svila.DefaultLibraryLimit, res, s.now())
	}

	if res == nil || len(res.Items) == 0 {
		return data
	}

	now := s.now()
	cutoff := now.Add(-recommendationWindow)
	futureLimit := now.Add(2 * time.Hour)

	candidates := make([]svila.LibraryItem, 0, len(res.Items))
	candidateIDs := make([]string, 0, len(res.Items))
	for _, item := range res.Items {
		if !isRecommendationCandidate(item, cutoff, futureLimit, now) {
			continue
		}
		candidates = append(candidates, item)
		candidateIDs = append(candidateIDs, item.VideoID)
	}
	if len(candidates) == 0 {
		return data
	}

	existingVideoIDs := make(map[string]bool)
	matchedJobs, jobErr := s.store.ListJobsByUserAndSvilaIDs(ctx, user.ID, candidateIDs)
	if jobErr != nil {
		s.logger.Warn("lookup matching jobs for recommendations failed", "user_id", user.ID, "err", jobErr)
		return data
	}
	for _, j := range matchedJobs {
		existingVideoIDs[j.SvilaVideoID] = true
	}

	dismissedMap, disErr := s.store.ListDismissedRecommendations(ctx, user.ID, candidateIDs)
	if disErr != nil {
		s.logger.Warn("lookup dismissed recommendations failed", "user_id", user.ID, "err", disErr)
		dismissedMap = map[string]bool{}
	}

	items := make([]views.RecommendationItemViewModel, 0, recommendationMaxItems)
	for _, item := range candidates {
		if existingVideoIDs[item.VideoID] || dismissedMap[item.VideoID] {
			continue
		}
		items = append(items, buildRecommendationItemViewModel(item, settings.DefaultTitleTemplate, now))
		if len(items) >= recommendationMaxItems {
			break
		}
	}

	data.Items = items
	return data
}

func isRecommendationCandidate(item svila.LibraryItem, cutoff, futureLimit, now time.Time) bool {
	if strings.TrimSpace(item.VideoID) == "" || item.IsColdArchived() {
		return false
	}
	statusUpper := strings.ToUpper(strings.TrimSpace(item.Status))
	if statusUpper == "DELETED" || statusUpper == "UPCOMING" {
		return false
	}

	ts := item.EffectiveTime()
	if ts != nil {
		if ts.Before(cutoff) || ts.After(futureLimit) {
			return false
		}
		return true
	}

	// Fallback when Svila record lacks timestamps: accept only matches dated today.
	if item.MatchDate != "" {
		todayUTC := now.UTC().Format("2006-01-02")
		todayLocal := now.Local().Format("2006-01-02")
		return item.MatchDate == todayUTC || item.MatchDate == todayLocal
	}
	return false
}

func buildRecommendationItemViewModel(item svila.LibraryItem, titleTemplate string, now time.Time) views.RecommendationItemViewModel {
	displayTitle := strings.TrimSpace(item.Metadata.SessionName)
	if displayTitle == "" {
		displayTitle = svila.RenderTitleFromMetadata(titleTemplate, item.MatchDate, item.Metadata, time.Local)
	}

	var metaParts []string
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

	isActive := item.IsActiveRecording()
	var statusLabel, statusClass string
	var statusPulse bool
	if !item.Playable {
		if isActive {
			statusLabel = "Recording on Svila"
			statusClass = "chip-amber"
			statusPulse = true
		} else {
			statusLabel = "Processing on Svila"
			statusClass = "chip-amber"
			statusPulse = true
		}
	} else {
		statusLabel = "Ready on Svila"
		statusClass = "chip-emerald"
	}

	return views.RecommendationItemViewModel{
		Item:              item,
		DisplayTitle:      displayTitle,
		SummaryLine:       strings.Join(metaParts, " · "),
		RelativeTime:      formatRelativeMatchTime(item.EffectiveTime(), now),
		ThumbnailURL:      sanitizeHTTPSURL(item.ThumbnailURL),
		IsActiveRecording: isActive,
		StatusLabel:       statusLabel,
		StatusClass:       statusClass,
		StatusPulse:       statusPulse,
	}
}

func formatRelativeMatchTime(ts *time.Time, now time.Time) string {
	if ts == nil {
		return "Today"
	}
	diff := now.Sub(*ts)
	if diff < 2*time.Minute {
		return "Just now"
	}
	if diff < time.Hour {
		return fmt.Sprintf("%dm ago", int(diff.Minutes()))
	}
	if diff < 24*time.Hour {
		return fmt.Sprintf("%dh ago", int(diff.Hours()))
	}
	return "Today"
}

func parseRecommendationDismissInput(w http.ResponseWriter, r *http.Request) (string, error) {
	if isJSONContentType(r) {
		var p recommendationDismissPayload
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16*1024)).Decode(&p); err != nil {
			return "", errors.New("invalid JSON request body")
		}
		videoID := strings.TrimSpace(p.VideoID)
		if videoID == "" {
			videoID = strings.TrimSpace(p.VideoIDCamel)
		}
		if videoID == "" {
			return "", errors.New("video_id is required")
		}
		return videoID, nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	if err := r.ParseForm(); err != nil {
		return "", errors.New("invalid form submission")
	}
	videoID := strings.TrimSpace(r.FormValue("video_id"))
	if videoID == "" {
		return "", errors.New("video_id is required")
	}
	return videoID, nil
}
