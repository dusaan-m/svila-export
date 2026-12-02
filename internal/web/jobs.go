package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/hls"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/web/views"
)

type createJobJSONPayload struct {
	URL                string  `json:"url"`
	Title              string  `json:"title"`
	Description        *string `json:"description"`
	PrivacyStatus      *string `json:"privacyStatus"`
	PrivacySnake       *string `json:"privacy_status"`
	TargetPlaylistID   *string `json:"targetPlaylistId"`
	TargetPlaylistSnk  *string `json:"target_playlist_id"`
	UploadEnabled      *bool   `json:"uploadEnabled"`
	UploadEnabledSnake *bool   `json:"upload_enabled"`
	DownloadOnly       *bool   `json:"downloadOnly"`
	DownloadOnlySnake  *bool   `json:"download_only"`
	Force              bool    `json:"force"`
}

type editJobJSONPayload struct {
	Title             *string `json:"title"`
	Description       *string `json:"description"`
	PrivacyStatus     *string `json:"privacyStatus"`
	PrivacySnake      *string `json:"privacy_status"`
	TargetPlaylistID  *string `json:"targetPlaylistId"`
	TargetPlaylistSnk *string `json:"target_playlist_id"`
}

type jobJSON struct {
	ID               string                  `json:"id"`
	UserID           string                  `json:"userId"`
	SourceURL        string                  `json:"sourceUrl"`
	SvilaVideoID     string                  `json:"svilaVideoId"`
	PlaylistURL      string                  `json:"playlistUrl,omitempty"`
	MatchDate        string                  `json:"matchDate,omitempty"`
	Title            string                  `json:"title"`
	Description      string                  `json:"description"`
	PrivacyStatus    string                  `json:"privacyStatus"`
	TargetPlaylistID string                  `json:"targetPlaylistId,omitempty"`
	UploadEnabled    bool                    `json:"uploadEnabled"`
	Status           string                  `json:"status"`
	QueuePosition    *int                    `json:"queuePosition,omitempty"`
	Message          string                  `json:"message"`
	Progress         jobs.JobProgress        `json:"progress"`
	MissingSegments  []hls.MissingSegment    `json:"missingSegments,omitempty"`
	SkippedSegments  []string                `json:"skippedSegments,omitempty"`
	DurationSeconds  *float64                `json:"durationSeconds,omitempty"`
	SegmentCount     *int                    `json:"segmentCount,omitempty"`
	OutputBytes      *int64                  `json:"outputBytes,omitempty"`
	SegmentsState    string                  `json:"segmentsState"`
	MP4State         string                  `json:"mp4State"`
	MP4DeletedAt     *time.Time              `json:"mp4DeletedAt,omitempty"`
	YouTubeVideoID   string                  `json:"youtubeVideoId,omitempty"`
	YouTubeURL       string                  `json:"youtubeUrl,omitempty"`
	PlaylistAdded    bool                    `json:"playlistAdded"`
	PlaylistError    string                  `json:"playlistError,omitempty"`
	YTProcessing     *jobs.YouTubeProcessing `json:"ytProcessing,omitempty"`
	CreatedAt        time.Time               `json:"createdAt"`
	UpdatedAt        time.Time               `json:"updatedAt"`
	CompletedAt      *time.Time              `json:"completedAt,omitempty"`
}

func jobToJSON(j db.Job) jobJSON {
	return jobJSON{
		ID:               j.ID,
		UserID:           j.UserID,
		SourceURL:        j.SourceURL,
		SvilaVideoID:     j.SvilaVideoID,
		PlaylistURL:      j.PlaylistURL,
		MatchDate:        j.MatchDate,
		Title:            j.Title,
		Description:      j.Description,
		PrivacyStatus:    j.PrivacyStatus,
		TargetPlaylistID: j.TargetPlaylistID,
		UploadEnabled:    j.UploadEnabled,
		Status:           j.Status,
		QueuePosition:    j.QueuePosition,
		Message:          j.Message,
		Progress:         jobs.ParseProgressJSON(j.ProgressJSON),
		MissingSegments:  jobs.ParseMissingSegments(j.MissingSegments),
		SkippedSegments:  jobs.ParseSkippedSegments(j.SkippedSegments),
		DurationSeconds:  j.DurationSeconds,
		SegmentCount:     j.SegmentCount,
		OutputBytes:      j.OutputBytes,
		SegmentsState:    j.SegmentsState,
		MP4State:         j.MP4State,
		MP4DeletedAt:     j.MP4DeletedAt,
		YouTubeVideoID:   j.YouTubeVideoID,
		YouTubeURL:       j.YouTubeURL,
		PlaylistAdded:    j.PlaylistAdded,
		PlaylistError:    j.PlaylistError,
		YTProcessing:     jobs.ParseYouTubeProcessing(j.YTProcessingJSON),
		CreatedAt:        j.CreatedAt,
		UpdatedAt:        j.UpdatedAt,
		CompletedAt:      j.CompletedAt,
	}
}

func isHTMX(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("HX-Request"), "true")
}

func isJSONContentType(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "application/json")
}

func prefersJSON(r *http.Request) bool {
	return !isHTMX(r) && (isJSONContentType(r) || strings.Contains(strings.ToLower(r.Header.Get("Accept")), "application/json"))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	s.sse.ServeHTTPForUser(w, r, user.ID)
}

func (s *Server) handleJobsPartial(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	s.renderDashboardOOBStatus(w, r, http.StatusOK, user.ID, true, true)
}

func (s *Server) handleJobCardPartial(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")
	job, err := s.store.GetJobForUser(r.Context(), user.ID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		s.logger.Error("get job card partial failed", "job_id", id, "err", err)
		http.Error(w, "failed to load job", http.StatusInternalServerError)
		return
	}
	playlists, _ := s.loadPlaylistOptions(r.Context(), user.ID, nil, false)
	s.renderTempl(w, r, http.StatusOK, views.JobCard(views.BuildJobViewModel(*job, playlists)))
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	rows, err := s.store.ListJobsByUser(r.Context(), user.ID, 100)
	if err != nil {
		s.logger.Error("list jobs api failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to list jobs"})
		return
	}
	out := make([]jobJSON, 0, len(rows))
	for _, j := range rows {
		out = append(out, jobToJSON(j))
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")
	job, err := s.store.GetJobForUser(r.Context(), user.ID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
			return
		}
		s.logger.Error("get job api failed", "job_id", id, "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load job"})
		return
	}
	writeJSON(w, http.StatusOK, jobToJSON(*job))
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	input, err := parseCreateJobInput(w, r)
	if err != nil {
		s.respondCreateError(w, r, http.StatusBadRequest, "Invalid transfer request", err.Error())
		return
	}

	created, err := s.jobs.Submit(r.Context(), user.ID, input)
	if err != nil {
		var dupErr *jobs.DuplicateError
		if errors.As(err, &dupErr) {
			if isHTMX(r) {
				s.renderTempl(w, r, http.StatusConflict, views.DuplicateWarningAlert(views.BuildJobViewModel(dupErr.Existing, nil), dupErr.Active))
				return
			}
			writeDuplicateJSON(w, dupErr)
			return
		}

		if isInvalidJobInputError(err) {
			s.respondCreateError(w, r, http.StatusBadRequest, "Could not start transfer", err.Error())
			return
		}

		s.logger.Error("submit job failed", "err", err)
		s.respondCreateError(w, r, http.StatusInternalServerError, "Transfer failed", "Internal server error.")
		return
	}

	if isHTMX(r) {
		w.Header().Set("HX-Trigger-After-Swap", "transferCreated")
		s.renderDashboardOOBStatus(w, r, http.StatusCreated, user.ID, true, false)
		return
	}

	if prefersJSON(r) {
		writeJSON(w, http.StatusCreated, jobToJSON(*created))
		return
	}

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Server) respondCreateError(w http.ResponseWriter, r *http.Request, status int, title, detail string) {
	if isHTMX(r) {
		s.renderTempl(w, r, status, views.TransferAlert("red", title, detail))
		return
	}
	writeJSON(w, status, map[string]string{"error": detail})
}

func (s *Server) handleEditJob(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	input, err := s.parseEditJobInput(w, r, user.ID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			s.respondEditError(w, r, id, http.StatusNotFound, "Transfer not found")
			return
		}
		s.respondEditError(w, r, id, http.StatusBadRequest, err.Error())
		return
	}

	updated, err := s.jobs.EditDetails(r.Context(), user.ID, id, input)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrNotFound):
			s.respondEditError(w, r, id, http.StatusNotFound, "Transfer not found.")
		case errors.Is(err, jobs.ErrNotEditable):
			s.respondEditError(w, r, id, http.StatusConflict, err.Error())
		case errors.Is(err, jobs.ErrInvalidTitle),
			errors.Is(err, jobs.ErrInvalidDescription),
			errors.Is(err, jobs.ErrInvalidPrivacy):
			s.respondEditError(w, r, id, http.StatusBadRequest, err.Error())
		default:
			s.logger.Error("edit job failed", "job_id", id, "err", err)
			s.respondEditError(w, r, id, http.StatusInternalServerError, "Failed to update transfer details.")
		}
		return
	}

	if isHTMX(r) {
		playlists, _ := s.loadPlaylistOptions(r.Context(), user.ID, nil, false)
		s.renderTempl(w, r, http.StatusOK, views.JobCardBody(views.BuildJobViewModel(*updated, playlists)))
		return
	}
	writeJSON(w, http.StatusOK, jobToJSON(*updated))
}

func (s *Server) respondEditError(w http.ResponseWriter, r *http.Request, jobID string, status int, msg string) {
	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#job-"+jobID+"-edit-error")
		w.Header().Set("HX-Reswap", "innerHTML")
		s.renderTempl(w, r, status, views.TransferAlert("red", "Could not save changes", msg))
		return
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	s.runJobAction(w, r, true, true, func(ctx context.Context, userID, id string) (*db.Job, error) {
		return s.jobs.Cancel(ctx, userID, id)
	})
}

func (s *Server) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	s.runJobAction(w, r, true, true, func(ctx context.Context, userID, id string) (*db.Job, error) {
		return s.jobs.Retry(ctx, userID, id)
	})
}

func (s *Server) handleSkipMissing(w http.ResponseWriter, r *http.Request) {
	s.runJobAction(w, r, true, true, func(ctx context.Context, userID, id string) (*db.Job, error) {
		return s.jobs.SkipMissing(ctx, userID, id)
	})
}

func (s *Server) handleQueueUpload(w http.ResponseWriter, r *http.Request) {
	s.runJobAction(w, r, true, true, func(ctx context.Context, userID, id string) (*db.Job, error) {
		return s.jobs.QueueUpload(ctx, userID, id)
	})
}

func (s *Server) handleDeleteJobMP4(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	updated, err := s.jobs.DeleteMP4(r.Context(), user.ID, id)
	if err != nil {
		s.respondActionError(w, r, id, err)
		return
	}

	if isHTMX(r) {
		s.renderDashboardOOB(w, r, user.ID, updated.IsActive(), !updated.IsActive())
		return
	}
	writeJSON(w, http.StatusOK, jobToJSON(*updated))
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	deleted, err := s.jobs.DeleteJob(r.Context(), user.ID, id)
	if err != nil {
		s.respondActionError(w, r, id, err)
		return
	}

	if isHTMX(r) {
		s.renderDashboardOOB(w, r, user.ID, deleted.IsActive(), !deleted.IsActive())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": deleted.ID})
}

func (s *Server) runJobAction(
	w http.ResponseWriter,
	r *http.Request,
	updateActive bool,
	updateHistory bool,
	fn func(ctx context.Context, userID, id string) (*db.Job, error),
) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	updated, err := fn(r.Context(), user.ID, id)
	if err != nil {
		s.respondActionError(w, r, id, err)
		return
	}

	if isHTMX(r) {
		s.renderDashboardOOB(w, r, user.ID, updateActive, updateHistory)
		return
	}
	writeJSON(w, http.StatusOK, jobToJSON(*updated))
}

func (s *Server) renderDashboardOOB(w http.ResponseWriter, r *http.Request, userID string, updateActive, updateHistory bool) {
	s.renderDashboardOOBStatus(w, r, http.StatusOK, userID, updateActive, updateHistory)
}

func (s *Server) renderDashboardOOBStatus(w http.ResponseWriter, r *http.Request, status int, userID string, updateActive, updateHistory bool) {
	rows, err := s.store.ListJobsByUser(r.Context(), userID, 100)
	if err != nil {
		s.logger.Error("list jobs for OOB update failed", "err", err)
		http.Error(w, "failed to refresh transfers", http.StatusInternalServerError)
		return
	}
	playlists, _ := s.loadPlaylistOptions(r.Context(), userID, nil, false)
	active, history := partitionJobViewModels(rows, playlists)
	s.renderTempl(w, r, status, views.DashboardJobsOOB(active, history, updateActive, updateHistory))
}

func isInvalidJobInputError(err error) bool {
	return errors.Is(err, jobs.ErrInvalidURL) ||
		errors.Is(err, jobs.ErrInvalidPrivacy) ||
		errors.Is(err, jobs.ErrInvalidTitle) ||
		errors.Is(err, jobs.ErrInvalidDescription)
}

func writeDuplicateJSON(w http.ResponseWriter, dupErr *jobs.DuplicateError) {
	code := "duplicate_exists"
	if dupErr.Active {
		code = "duplicate_active"
	}
	writeJSON(w, http.StatusConflict, map[string]any{
		"error":         dupErr.Error(),
		"code":          code,
		"active":        dupErr.Active,
		"existingJobId": dupErr.Existing.ID,
	})
}

func coalescePtr[T any](ptrs ...*T) *T {
	for _, p := range ptrs {
		if p != nil {
			return p
		}
	}
	return nil
}

func (s *Server) respondActionError(w http.ResponseWriter, r *http.Request, jobID string, err error) {
	status := http.StatusInternalServerError
	msg := "Transfer action failed."
	switch {
	case errors.Is(err, db.ErrNotFound):
		status = http.StatusNotFound
		msg = "Transfer not found."
	case errors.Is(err, jobs.ErrYouTubeAuthExpired):
		status = http.StatusUnauthorized
		msg = err.Error()
	case errors.Is(err, jobs.ErrInvalidTransition),
		errors.Is(err, jobs.ErrJobActive),
		errors.Is(err, jobs.ErrMP4NotAvailable),
		errors.Is(err, jobs.ErrNothingToSkip),
		errors.Is(err, jobs.ErrNoAvailableSegments),
		errors.Is(err, jobs.ErrYouTubeNotConnected):
		status = http.StatusConflict
		msg = err.Error()
	default:
		s.logger.Error("job action failed", "job_id", jobID, "err", err)
	}

	if isHTMX(r) {
		w.Header().Set("HX-Retarget", "#transfer-feedback")
		w.Header().Set("HX-Reswap", "innerHTML")
		s.renderTempl(w, r, status, views.TransferAlert("red", "Action unavailable", msg))
		return
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleJobVideo(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	id := chi.URLParam(r, "id")

	job, mp4Path, err := s.jobs.MP4FilePath(r.Context(), user.ID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) || errors.Is(err, jobs.ErrMP4NotAvailable) {
			http.NotFound(w, r)
			return
		}
		s.logger.Error("resolve MP4 path failed", "job_id", id, "err", err)
		http.Error(w, "failed to load video", http.StatusInternalServerError)
		return
	}

	f, err := os.Open(mp4Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.NotFound(w, r)
			return
		}
		s.logger.Error("open MP4 failed", "job_id", id, "err", err)
		http.Error(w, "failed to open video", http.StatusInternalServerError)
		return
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}

	filename := sanitizeDownloadFilename(job.Title, job.SvilaVideoID)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{
			"filename": filename,
		}))
	}

	http.ServeContent(w, r, filename, info.ModTime(), f)
}

func (s *Server) handleJobEvent(ev jobs.Event) {
	if s.sse == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	switch ev.Kind {
	case jobs.EventProgress, jobs.EventCardUpdate:
		if ev.Job == nil {
			return
		}
		playlists, _ := s.loadPlaylistOptions(ctx, ev.UserID, nil, false)
		vm := views.BuildJobViewModel(*ev.Job, playlists)
		if ev.Kind == jobs.EventProgress {
			s.publishJobFragment(ctx, ev.UserID, "job-progress-"+ev.JobID, views.JobProgressSlot(vm))
		} else {
			s.publishJobFragment(ctx, ev.UserID, "job-card-"+ev.JobID, views.JobCardBody(vm))
		}

	case jobs.EventTransition:
		rows, err := s.store.ListJobsByUser(ctx, ev.UserID, 100)
		if err != nil {
			s.logger.Error("list jobs for SSE transition failed", "user_id", ev.UserID, "err", err)
			return
		}
		playlists, _ := s.loadPlaylistOptions(ctx, ev.UserID, nil, false)
		active, history := partitionJobViewModels(rows, playlists)
		if ev.ActiveChanged {
			s.publishJobFragment(ctx, ev.UserID, "jobs-active", views.ActiveJobsSSEPayload(active))
		}
		if ev.HistoryChanged {
			s.publishJobFragment(ctx, ev.UserID, "jobs-history", views.HistoryJobsSection(history))
		}
	}
}

func (s *Server) publishJobFragment(ctx context.Context, userID, eventName string, component templ.Component) {
	html, err := renderComponentString(ctx, component)
	if err != nil {
		s.logger.Error("render SSE fragment failed", "event", eventName, "err", err)
		return
	}
	s.sse.Publish(userID, eventName, html)
}

func renderComponentString(ctx context.Context, component templ.Component) (string, error) {
	var buf bytes.Buffer
	if err := component.Render(ctx, &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func parseCreateJobInput(w http.ResponseWriter, r *http.Request) (jobs.CreateJobInput, error) {
	if isJSONContentType(r) {
		var p createJobJSONPayload
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&p); err != nil {
			return jobs.CreateJobInput{}, errors.New("invalid JSON request body")
		}
		in := jobs.CreateJobInput{
			URL:   p.URL,
			Title: p.Title,
			Force: p.Force,
		}
		if p.Description != nil {
			in.Description = *p.Description
			in.HasDescription = true
		}
		if v := coalescePtr(p.PrivacyStatus, p.PrivacySnake); v != nil {
			in.PrivacyStatus = *v
			in.HasPrivacy = true
		}
		if v := coalescePtr(p.TargetPlaylistID, p.TargetPlaylistSnk); v != nil {
			in.TargetPlaylistID = *v
			in.HasPlaylist = true
		}
		if v := coalescePtr(p.UploadEnabled, p.UploadEnabledSnake); v != nil {
			in.UploadEnabled = *v
			in.HasUploadEnabled = true
		} else if v := coalescePtr(p.DownloadOnly, p.DownloadOnlySnake); v != nil {
			in.UploadEnabled = !*v
			in.HasUploadEnabled = true
		}
		return in, nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
	if err := r.ParseForm(); err != nil {
		return jobs.CreateJobInput{}, errors.New("invalid form submission")
	}

	in := jobs.CreateJobInput{
		URL:              r.FormValue("url"),
		Title:            r.FormValue("title"),
		Description:      r.FormValue("description"),
		HasDescription:   r.PostForm.Has("description") || r.PostForm.Has("options_present"),
		PrivacyStatus:    r.FormValue("privacy_status"),
		HasPrivacy:       r.PostForm.Has("privacy_status"),
		TargetPlaylistID: r.FormValue("target_playlist_id"),
		HasPlaylist:      r.PostForm.Has("target_playlist_id"),
		Force:            isTruthyFlag(r.FormValue("force")),
	}

	if r.PostForm.Has("upload_enabled") {
		in.HasUploadEnabled = true
		in.UploadEnabled = isTruthyFlag(r.FormValue("upload_enabled"))
	} else if r.PostForm.Has("download_only") || r.PostForm.Has("options_present") {
		in.HasUploadEnabled = true
		in.UploadEnabled = !isTruthyFlag(r.FormValue("download_only"))
	}
	return in, nil
}

func (s *Server) parseEditJobInput(w http.ResponseWriter, r *http.Request, userID, jobID string) (jobs.EditJobInput, error) {
	if isJSONContentType(r) {
		var p editJobJSONPayload
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&p); err != nil {
			return jobs.EditJobInput{}, errors.New("invalid JSON request body")
		}
		current, err := s.store.GetJobForUser(r.Context(), userID, jobID)
		if err != nil {
			return jobs.EditJobInput{}, err
		}
		in := jobs.EditJobInput{
			Title:            current.Title,
			Description:      current.Description,
			PrivacyStatus:    current.PrivacyStatus,
			TargetPlaylistID: current.TargetPlaylistID,
		}
		if p.Title != nil {
			in.Title = *p.Title
		}
		if p.Description != nil {
			in.Description = *p.Description
		}
		if v := coalescePtr(p.PrivacyStatus, p.PrivacySnake); v != nil {
			in.PrivacyStatus = *v
		}
		if v := coalescePtr(p.TargetPlaylistID, p.TargetPlaylistSnk); v != nil {
			in.TargetPlaylistID = *v
		}
		return in, nil
	}

	r.Body = http.MaxBytesReader(w, r.Body, 256*1024)
	if err := r.ParseForm(); err != nil {
		return jobs.EditJobInput{}, errors.New("invalid form submission")
	}
	return jobs.EditJobInput{
		Title:            r.FormValue("title"),
		Description:      r.FormValue("description"),
		PrivacyStatus:    r.FormValue("privacy_status"),
		TargetPlaylistID: r.FormValue("target_playlist_id"),
	}, nil
}

func isTruthyFlag(v string) bool {
	s := strings.TrimSpace(strings.ToLower(v))
	return s == "1" || s == "true" || s == "on" || s == "yes"
}

func partitionJobViewModels(rows []db.Job, playlists []views.PlaylistOption) (active []views.JobViewModel, history []views.JobViewModel) {
	var activeRows []db.Job
	var historyRows []db.Job
	for _, j := range rows {
		if j.IsActive() {
			activeRows = append(activeRows, j)
		} else {
			historyRows = append(historyRows, j)
		}
	}

	sort.SliceStable(activeRows, func(i, j int) bool {
		a, b := activeRows[i], activeRows[j]
		pa, pb := activeSortTier(a), activeSortTier(b)
		if pa != pb {
			return pa < pb
		}
		if pa == 1 {
			qa, qb := queuePosOrMax(a), queuePosOrMax(b)
			if qa != qb {
				return qa < qb
			}
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.Before(b.CreatedAt)
			}
			return a.ID < b.ID
		}
		return a.CreatedAt.After(b.CreatedAt)
	})

	return views.BuildJobViewModels(activeRows, playlists), views.BuildJobViewModels(historyRows, playlists)
}

func activeSortTier(j db.Job) int {
	if j.IsRunningTransfer() {
		return 0
	}
	if j.Status == db.JobStatusQueued {
		return 1
	}
	if j.Status == db.JobStatusWaitingSvila {
		return 2
	}
	return 3
}

func queuePosOrMax(j db.Job) int {
	if j.QueuePosition == nil {
		return int(^uint(0) >> 1)
	}
	return *j.QueuePosition
}

func sanitizeDownloadFilename(title, videoID string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.TrimSpace(title) {
		switch {
		case unicode.IsControl(r), strings.ContainsRune(`/\:*?"<>|`, r):
			if !lastDash && b.Len() > 0 {
				b.WriteByte('-')
				lastDash = true
			}
		case unicode.IsSpace(r):
			if !lastDash && b.Len() > 0 {
				b.WriteByte(' ')
				lastDash = false
			}
		default:
			b.WriteRune(r)
			lastDash = false
		}
	}
	base := strings.Trim(b.String(), " .-")
	if base == "" {
		base = "svila-" + strings.TrimSpace(videoID)
	}
	if base == "svila-" {
		base = "match"
	}
	if runes := []rune(base); len(runes) > 120 {
		base = strings.TrimSpace(string(runes[:120]))
	}
	return base + ".mp4"
}
