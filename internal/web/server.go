package web

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/dusaan-m/svila-export/internal/auth"
	"github.com/dusaan-m/svila-export/internal/config"
	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
	"github.com/dusaan-m/svila-export/internal/notify"
	"github.com/dusaan-m/svila-export/internal/sse"
	"github.com/dusaan-m/svila-export/internal/svila"
	"github.com/dusaan-m/svila-export/internal/web/views"
	"github.com/dusaan-m/svila-export/internal/youtube"
)

var shareURLPattern = regexp.MustCompile(`https?://[^\s<>"']+`)

type Dependencies struct {
	Config   *config.Config
	Store    *db.Store
	Sealer   *crypto.Sealer
	Proxy    *auth.ProxyConfig
	Sessions *auth.Manager
	Limiter  *auth.LoginLimiter
	Jobs     *jobs.Manager
	YouTube  *youtube.Service
	Library  svila.LibraryProvider
	Notify   *notify.Service
	SSE      *sse.Hub
	Logger   *slog.Logger
	Now      func() time.Time
}

type Server struct {
	cfg           *config.Config
	store         *db.Store
	sealer        *crypto.Sealer
	proxy         *auth.ProxyConfig
	sessions      *auth.Manager
	limiter       *auth.LoginLimiter
	jobs          *jobs.Manager
	youtube       *youtube.Service
	library       svila.LibraryProvider
	notify        *notify.Service
	sse           *sse.Hub
	logger        *slog.Logger
	now           func() time.Time
	router        chi.Router
	staticHandler http.Handler
	dummyHash     string

	libCacheMu sync.RWMutex
	libCache   map[string]libraryCacheEntry
}

func NewServer(deps Dependencies) (*Server, error) {
	if deps.Config == nil ||
		deps.Store == nil ||
		deps.Sealer == nil ||
		deps.Proxy == nil ||
		deps.Sessions == nil ||
		deps.Limiter == nil ||
		deps.Jobs == nil ||
		deps.Library == nil ||
		deps.SSE == nil ||
		deps.Logger == nil {
		return nil, errors.New("missing required web server dependencies")
	}

	dummyHash, err := crypto.HashPassword("svila-dummy-timing-guard")
	if err != nil {
		return nil, err
	}

	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	subFS, err := fs.Sub(StaticFS, "static")
	if err != nil {
		return nil, err
	}

	s := &Server{
		cfg:           deps.Config,
		store:         deps.Store,
		sealer:        deps.Sealer,
		proxy:         deps.Proxy,
		sessions:      deps.Sessions,
		limiter:       deps.Limiter,
		jobs:          deps.Jobs,
		youtube:       deps.YouTube,
		library:       deps.Library,
		notify:        deps.Notify,
		sse:           deps.SSE,
		logger:        deps.Logger,
		now:           nowFn,
		staticHandler: http.StripPrefix("/static/", http.FileServer(http.FS(subFS))),
		dummyHash:     dummyHash,
		libCache:      make(map[string]libraryCacheEntry),
	}

	s.jobs.SetEventHandler(s.handleJobEvent)
	s.router = s.routes()
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

func (s *Server) routes() chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(s.securityHeaders)
	r.Use(s.requestLogger)
	r.Use(auth.RequireSameOrigin)

	// Public operational & PWA install assets
	r.Get("/healthz", s.handleHealthz)
	r.Get("/favicon.ico", s.serveEmbeddedFile("static/icons/favicon.svg", "image/svg+xml", "public, max-age=3600"))
	r.Get("/manifest.json", s.serveEmbeddedFile("static/manifest.json", "application/manifest+json; charset=utf-8", "no-cache"))
	r.Get("/sw.js", s.handleServiceWorker)
	r.Get("/static/*", s.handleStatic)

	r.NotFound(s.handleNotFound)

	// Public login routes
	r.Get("/login", s.handleLoginGet)
	r.Post("/login", s.handleLoginPost)

	// Authenticated routes
	r.Group(func(authed chi.Router) {
		authed.Use(s.sessions.RequireAuth)

		authed.Get("/", s.handleDashboard)
		authed.Get("/partials/recommendations", s.handleRecommendationsPartial)
		authed.Get("/api/recommendations", s.handleRecommendationsAPI)
		authed.Post("/api/recommendations/start", s.handleRecommendationStart)
		authed.Post("/api/recommendations/dismiss", s.handleRecommendationDismiss)
		authed.Get("/library", s.handleLibrary)
		authed.Get("/partials/library", s.handleLibraryPartial)
		authed.Get("/api/library", s.handleLibraryAPI)
		authed.Post("/api/library/queue", s.handleLibraryQueue)
		authed.Get("/settings", s.handleSettingsGet)
		authed.Post("/settings", s.handleSettingsPost)
		authed.Post("/logout", s.handleLogout)

		authed.Get("/api/push/vapid-public-key", s.handlePushVAPIDPublicKey)
		authed.Post("/api/push/subscribe", s.handlePushSubscribe)
		authed.Post("/api/push/unsubscribe", s.handlePushUnsubscribe)
		authed.Delete("/api/push/subscribe", s.handlePushUnsubscribe)
		authed.Post("/api/push/test", s.handlePushTest)

		authed.Get("/api/events", s.handleEvents)
		authed.Get("/partials/jobs", s.handleJobsPartial)
		authed.Get("/partials/jobs/{id}", s.handleJobCardPartial)

		authed.Get("/api/jobs", s.handleListJobs)
		authed.Post("/api/jobs", s.handleCreateJob)
		authed.Get("/api/jobs/{id}", s.handleGetJob)
		authed.Patch("/api/jobs/{id}", s.handleEditJob)
		authed.Post("/api/jobs/{id}/cancel", s.handleCancelJob)
		authed.Post("/api/jobs/{id}/retry", s.handleRetryJob)
		authed.Post("/api/jobs/{id}/skip-missing", s.handleSkipMissing)
		authed.Post("/api/jobs/{id}/upload", s.handleQueueUpload)
		authed.Post("/api/jobs/{id}/retry-playlist", s.handleRetryPlaylist)
		authed.Delete("/api/jobs/{id}/mp4", s.handleDeleteJobMP4)
		authed.Post("/api/jobs/{id}/delete-mp4", s.handleDeleteJobMP4)
		authed.Delete("/api/jobs/{id}", s.handleDeleteJob)
		authed.Get("/api/jobs/{id}/video", s.handleJobVideo)
		authed.Head("/api/jobs/{id}/video", s.handleJobVideo)

		authed.Get("/api/youtube/connect", s.handleYouTubeConnect)
		authed.Post("/api/youtube/connect", s.handleYouTubeConnect)
		authed.Get("/api/youtube/callback", s.handleYouTubeCallback)
		authed.Post("/api/youtube/disconnect", s.handleYouTubeDisconnect)
		authed.Get("/api/youtube/playlists", s.handleYouTubePlaylists)
		authed.Get("/api/youtube/status", s.handleYouTubeStatus)
	})

	return r
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)
		s.logger.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", ww.Status(),
			"duration_ms", time.Since(start).Milliseconds(),
			"client_ip", s.proxy.ClientIP(r),
		)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		http.Error(w, "db unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/api/") || prefersJSON(r) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	if user, err := s.sessions.AuthenticateRequest(r); err == nil && user != nil {
		settings, sErr := s.store.GetUserSettings(r.Context(), user.ID)
		if sErr == nil && settings != nil {
			s.renderTempl(w, r, http.StatusNotFound, views.NotFoundPage(true, s.buildPageMeta("Not found", "", user, settings)))
			return
		}
	}
	s.renderTempl(w, r, http.StatusNotFound, views.NotFoundPage(false, views.PageMeta{Title: "Not found"}))
}

func (s *Server) serveEmbeddedFile(embeddedPath, contentType, cacheControl string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(StaticFS, embeddedPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", contentType)
		if cacheControl != "" {
			w.Header().Set("Cache-Control", cacheControl)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func (s *Server) handleServiceWorker(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(StaticFS, "static/sw.js")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	body := strings.ReplaceAll(string(data), "__ASSET_VERSION__", staticAssetVersion)
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Service-Worker-Allowed", "/")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimPrefix(chi.URLParam(r, "*"), "/")
	if relPath == "" || strings.HasSuffix(relPath, "/") {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(StaticFS, "static/"+relPath)
	if err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	if r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	s.staticHandler.ServeHTTP(w, r)
}

func (s *Server) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	next := auth.SanitizeNextURL(r.URL.Query().Get("next"))
	if user, err := s.sessions.AuthenticateRequest(r); err == nil && user != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	s.renderTempl(w, r, http.StatusOK, views.LoginPage(views.LoginData{
		Next: next,
	}))
}

func (s *Server) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	clientIP := s.proxy.ClientIP(r)
	allowed, wait := s.limiter.Allow(clientIP)
	if !allowed {
		retryAfter := int(math.Ceil(wait.Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		s.renderTempl(w, r, http.StatusTooManyRequests, views.LoginPage(views.LoginData{
			ErrorMsg:    "Too many login attempts. Please wait a moment and try again.",
			RateLimited: true,
		}))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	if err := r.ParseForm(); err != nil {
		s.renderTempl(w, r, http.StatusBadRequest, views.LoginPage(views.LoginData{
			ErrorMsg: "Invalid form submission.",
		}))
		return
	}

	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	next := auth.SanitizeNextURL(r.FormValue("next"))

	user, err := s.store.GetUserByUsername(r.Context(), username)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			_, _ = crypto.VerifyPassword(password, s.dummyHash)
			s.renderTempl(w, r, http.StatusUnauthorized, views.LoginPage(views.LoginData{
				Username: username,
				Next:     next,
				ErrorMsg: "Invalid username or password.",
			}))
			return
		}
		s.logger.Error("lookup user failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	ok, err := crypto.VerifyPassword(password, user.PasswordHash)
	if err != nil || !ok {
		s.renderTempl(w, r, http.StatusUnauthorized, views.LoginPage(views.LoginData{
			Username: username,
			Next:     next,
			ErrorMsg: "Invalid username or password.",
		}))
		return
	}

	if err := s.sessions.CreateSession(r.Context(), w, r, user.ID); err != nil {
		s.logger.Error("create session failed", "err", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.sessions.DestroySession(r.Context(), w, r); err != nil {
		s.logger.Error("destroy session failed", "err", err)
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings failed", "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	jobsList, err := s.store.ListJobsByUser(r.Context(), user.ID, 100)
	if err != nil {
		s.logger.Error("list jobs failed", "err", err)
		http.Error(w, "failed to load jobs", http.StatusInternalServerError)
		return
	}

	playlists, plErr := s.loadPlaylistOptions(r.Context(), user.ID, settings, true)
	active, history := partitionJobViewModels(jobsList, playlists)
	initialURL := extractShareURL(r.URL.Query().Get("url"), r.URL.Query().Get("text"))

	s.renderTempl(w, r, http.StatusOK, views.DashboardPage(views.DashboardData{
		Meta:            s.buildPageMeta("Transfers", "transfers", user, settings),
		InitialURL:      initialURL,
		SvilaConfigured: strings.TrimSpace(settings.SvilaEmail) != "" && len(settings.SvilaPasswordEnc) > 0,
		Settings:        *settings,
		Playlists:       playlists,
		PlaylistError:   plErr,
		ActiveJobs:      active,
		HistoryJobs:     history,
	}))
}

func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings failed", "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	ytTone, ytMsg := youtubeFlashBanner(r)
	s.renderSettings(w, r, http.StatusOK, user, settings, r.URL.Query().Get("saved") == "1", "", ytTone, ytMsg)
}

func (s *Server) handleSettingsPost(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	settings, err := s.store.GetUserSettings(r.Context(), user.ID)
	if err != nil {
		s.logger.Error("load user settings failed", "err", err)
		http.Error(w, "failed to load settings", http.StatusInternalServerError)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		s.renderSettings(w, r, http.StatusBadRequest, user, settings, false, "Invalid settings submission.", "", "")
		return
	}

	svilaChanged, validationErr, encErr := s.applySettingsForm(r, settings)
	if validationErr != "" {
		s.renderSettings(w, r, http.StatusBadRequest, user, settings, false, validationErr, "", "")
		return
	}
	if encErr != nil {
		s.logger.Error("encrypt svila password failed", "err", encErr)
		http.Error(w, "failed to encrypt password", http.StatusInternalServerError)
		return
	}

	if err := s.store.UpdateUserSettings(r.Context(), settings); err != nil {
		s.logger.Error("update user settings failed", "err", err)
		http.Error(w, "failed to save settings", http.StatusInternalServerError)
		return
	}

	if svilaChanged {
		s.invalidateLibraryCache(user.ID)
	}

	http.Redirect(w, r, "/settings?saved=1", http.StatusSeeOther)
}

func (s *Server) applySettingsForm(r *http.Request, settings *db.UserSettings) (svilaChanged bool, validationErr string, internalErr error) {
	titleTpl := strings.TrimSpace(r.FormValue("default_title_template"))
	if titleTpl == "" {
		return false, "Default title template cannot be empty.", nil
	}
	if len(titleTpl) > 200 {
		return false, "Default title template must be 200 characters or fewer.", nil
	}

	defaultDesc := r.FormValue("default_description")
	if len(defaultDesc) > 5000 {
		return false, "Default description must be 5000 characters or fewer.", nil
	}

	privacy := r.FormValue("default_privacy")
	switch privacy {
	case "private", "unlisted", "public":
	default:
		return false, "Invalid default privacy option.", nil
	}

	pushMode := r.FormValue("push_youtube_mode")
	switch pushMode {
	case "playable", "hd_ready", "both":
	default:
		return false, "Invalid YouTube push alert option.", nil
	}

	retMode := r.FormValue("mp4_retention_mode")
	switch retMode {
	case "keep", "after_upload", "days":
	default:
		return false, "Invalid MP4 retention mode.", nil
	}

	retDays, err := parseIntInRange(r.FormValue("mp4_retention_days"), 1, 3650)
	if err != nil {
		return false, "Retention days must be between 1 and 3650.", nil
	}

	minDiskGB, err := parseIntInRange(r.FormValue("min_free_disk_gb"), 0, 1000)
	if err != nil {
		return false, "Minimum free disk guard must be between 0 and 1000 GB.", nil
	}

	concurrency, err := parseIntInRange(r.FormValue("download_concurrency"), 1, 32)
	if err != nil {
		return false, "HLS workers must be between 1 and 32.", nil
	}

	maxMbps, err := parseIntInRange(r.FormValue("download_max_mbps"), 0, 10000)
	if err != nil {
		return false, "Bandwidth cap must be between 0 and 10000 Mbps.", nil
	}

	newSvilaEmail := strings.TrimSpace(r.FormValue("svila_email"))
	clearSvilaPass := r.FormValue("clear_svila_password") == "1"
	newSvilaPass := r.FormValue("svila_password")

	var svilaPassEnc []byte
	keepExistingPass := !clearSvilaPass && newSvilaPass == ""
	if !clearSvilaPass && newSvilaPass != "" {
		enc, encErr := s.sealer.EncryptString(newSvilaPass)
		if encErr != nil {
			return false, "", encErr
		}
		svilaPassEnc = enc
	}

	svilaChanged = newSvilaEmail != settings.SvilaEmail || clearSvilaPass || newSvilaPass != ""
	settings.SvilaEmail = newSvilaEmail
	if !keepExistingPass {
		settings.SvilaPasswordEnc = svilaPassEnc
	}
	settings.DefaultTitleTemplate = titleTpl
	settings.DefaultDescription = defaultDesc
	settings.DefaultPrivacy = privacy
	if r.PostForm.Has("default_playlist_id") {
		settings.DefaultPlaylistID = strings.TrimSpace(r.FormValue("default_playlist_id"))
	}
	settings.DefaultUploadEnabled = r.FormValue("default_upload_enabled") == "1"
	settings.YouTubeTestingModeWarn = r.FormValue("youtube_testing_mode_warn") == "1"
	settings.PushYouTubeMode = pushMode
	settings.MP4RetentionMode = retMode
	settings.MP4RetentionDays = retDays
	settings.MinFreeDiskGB = minDiskGB
	settings.DownloadConcurrency = concurrency
	settings.DownloadMaxMbps = maxMbps
	return svilaChanged, "", nil
}

func (s *Server) renderSettings(
	w http.ResponseWriter,
	r *http.Request,
	status int,
	user *db.User,
	settings *db.UserSettings,
	saved bool,
	errMsg string,
	ytFlashTone string,
	ytFlashMsg string,
) {
	du := jobs.MeasureDiskUsage(s.cfg.DataDir, s.cfg.JobsDir())
	belowGuard := du.Available && settings.MinFreeDiskGB > 0 && du.FreeBytes < (uint64(settings.MinFreeDiskGB)<<30)
	disk := views.DiskUsage{
		Available:     du.Available,
		DataDir:       du.DataDir,
		JobsBytes:     du.JobsBytes,
		FreeBytes:     du.FreeBytes,
		TotalBytes:    du.TotalBytes,
		LocalMP4Count: du.LocalMP4Count,
		MinGuardGB:    settings.MinFreeDiskGB,
		BelowGuard:    belowGuard,
		ErrorMessage:  du.ErrorMessage,
	}
	playlists, plErr := s.loadPlaylistOptions(r.Context(), user.ID, settings, true)
	ytView := s.buildYouTubeStatusView(settings)
	pushView := s.buildPushSettingsView(r.Context(), user.ID)
	s.renderTempl(w, r, status, views.SettingsPage(views.SettingsData{
		Meta:             s.buildPageMeta("Settings", "settings", user, settings),
		User:             *user,
		Settings:         *settings,
		HasSvilaPass:     len(settings.SvilaPasswordEnc) > 0,
		Disk:             disk,
		SavedBanner:      saved,
		ErrorMsg:         errMsg,
		YouTube:          ytView,
		YouTubeFlashTone: ytFlashTone,
		YouTubeFlashMsg:  ytFlashMsg,
		Playlists:        playlists,
		PlaylistError:    plErr,
		Push:             pushView,
	}))
}

func (s *Server) renderTempl(w http.ResponseWriter, r *http.Request, status int, component templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := component.Render(r.Context(), w); err != nil && !errors.Is(err, context.Canceled) {
		s.logger.Error("render template failed", "err", err)
	}
}

func extractShareURL(rawURL, rawText string) string {
	for _, candidate := range []string{rawURL, rawText} {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			continue
		}
		if match := shareURLPattern.FindString(trimmed); match != "" {
			return strings.TrimRight(match, ".,);]!?")
		}
	}
	return ""
}

func parseIntInRange(raw string, minVal, maxVal int) (int, error) {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || v < minVal || v > maxVal {
		return 0, errors.New("out of range")
	}
	return v, nil
}
