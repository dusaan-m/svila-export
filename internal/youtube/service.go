package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
	yt "google.golang.org/api/youtube/v3"

	"github.com/dusaan-m/svila-export/internal/crypto"
	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

type ServiceOptions struct {
	ClientID         string
	ClientSecret     string
	BaseURL          string
	Endpoint         *oauth2.Endpoint
	APIBaseURL       string
	HTTPClient       *http.Client
	UploadChunkSize  int
	PlaylistCacheTTL time.Duration
	Store            *db.Store
	Sealer           *crypto.Sealer
	Logger           *slog.Logger
	Now              func() time.Time
	OnAuthInvalid    func(userID string, err error)
}

type playlistCacheEntry struct {
	items     []Playlist
	expiresAt time.Time
}

type Service struct {
	clientID         string
	clientSecret     string
	redirectURL      string
	oauthConfig      oauth2.Config
	apiBaseURL       string
	httpClient       *http.Client
	uploadChunkSize  int
	playlistCacheTTL time.Duration
	store            *db.Store
	sealer           *crypto.Sealer
	logger           *slog.Logger
	now              func() time.Time
	onAuthInvalid    func(userID string, err error)

	cacheMu       sync.RWMutex
	playlistCache map[string]playlistCacheEntry
}

func NewService(opts ServiceOptions) *Service {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if baseURL == "" {
		baseURL = "http://localhost:8080"
	}
	redirectURL := baseURL + "/api/youtube/callback"

	endpoint := google.Endpoint
	if opts.Endpoint != nil {
		endpoint = *opts.Endpoint
	}

	chunkSize := opts.UploadChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultUploadChunkSize
	}
	cacheTTL := opts.PlaylistCacheTTL
	if cacheTTL <= 0 {
		cacheTTL = DefaultPlaylistCacheTTL
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	clientID := strings.TrimSpace(opts.ClientID)
	clientSecret := strings.TrimSpace(opts.ClientSecret)

	oauthCfg := oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirectURL,
		Scopes:       []string{ScopeForceSSL},
		Endpoint:     endpoint,
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext
		transport.TLSHandshakeTimeout = 15 * time.Second
		transport.ResponseHeaderTimeout = 60 * time.Second
		transport.IdleConnTimeout = 90 * time.Second
		httpClient = &http.Client{Transport: transport}
	}

	return &Service{
		clientID:         clientID,
		clientSecret:     clientSecret,
		redirectURL:      redirectURL,
		oauthConfig:      oauthCfg,
		apiBaseURL:       strings.TrimSpace(opts.APIBaseURL),
		httpClient:       httpClient,
		uploadChunkSize:  chunkSize,
		playlistCacheTTL: cacheTTL,
		store:            opts.Store,
		sealer:           opts.Sealer,
		logger:           logger,
		now:              nowFn,
		onAuthInvalid:    opts.OnAuthInvalid,
		playlistCache:    make(map[string]playlistCacheEntry),
	}
}

func (s *Service) Configured() bool {
	return s != nil && s.clientID != "" && s.clientSecret != ""
}

func (s *Service) RedirectURL() string {
	return s.redirectURL
}

func (s *Service) AuthCodeURL(state string) (string, error) {
	if !s.Configured() {
		return "", ErrNotConfigured
	}
	if strings.TrimSpace(state) == "" {
		return "", errors.New("oauth state must not be empty")
	}
	return s.oauthConfig.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
	), nil
}

func (s *Service) ConnectUser(ctx context.Context, userID, code string) error {
	if !s.Configured() {
		return ErrNotConfigured
	}
	if s.store == nil || s.sealer == nil {
		return errors.New("youtube service store or sealer unavailable")
	}
	trimmedCode := strings.TrimSpace(code)
	if trimmedCode == "" {
		return errors.New("authorization code is required")
	}

	tok, err := s.oauthConfig.Exchange(s.oauthContext(ctx), trimmedCode)
	if err != nil {
		return fmt.Errorf("exchange youtube oauth code: %w", err)
	}

	// Preserve any previously saved refresh token if Google omits refresh_token on reconnect.
	if tok.RefreshToken == "" {
		if existing, _, loadErr := s.loadToken(ctx, userID); loadErr == nil && existing.RefreshToken != "" {
			clone := *tok
			clone.RefreshToken = existing.RefreshToken
			tok = &clone
		}
	}

	enc, err := s.encryptToken(tok)
	if err != nil {
		return err
	}
	if err := s.store.SaveYouTubeTokens(ctx, userID, enc, s.now(), ScopeForceSSL); err != nil {
		return err
	}
	s.InvalidatePlaylists(userID)
	return nil
}

func (s *Service) DisconnectUser(ctx context.Context, userID string) error {
	if s.store == nil {
		return errors.New("youtube service store unavailable")
	}
	if err := s.store.DisconnectYouTube(ctx, userID); err != nil {
		return err
	}
	s.InvalidatePlaylists(userID)
	return nil
}

func (s *Service) ListPlaylists(ctx context.Context, userID string, forceRefresh bool) ([]Playlist, error) {
	if !forceRefresh {
		if cached, ok := s.CachedPlaylists(userID); ok {
			return cached, nil
		}
	}

	items, err := withYouTubeRetry(ctx, func(forceRefresh bool) ([]Playlist, error) {
		return s.fetchPlaylistsOnce(ctx, userID, forceRefresh)
	})
	if err != nil {
		return nil, err
	}

	s.cacheMu.Lock()
	s.playlistCache[userID] = playlistCacheEntry{
		items:     append([]Playlist(nil), items...),
		expiresAt: s.now().Add(s.playlistCacheTTL),
	}
	s.cacheMu.Unlock()

	return items, nil
}

func withYouTubeRetry[T any](ctx context.Context, fn func(forceRefresh bool) (T, error)) (T, error) {
	res, err := fn(false)
	if err != nil && isUnauthorizedError(err) {
		res, err = fn(true)
	}
	if err != nil {
		var zero T
		if errors.Is(err, jobs.ErrYouTubeAuthExpired) || errors.Is(err, jobs.ErrYouTubeNotConnected) || ctx.Err() != nil {
			return zero, err
		}
		return zero, errors.New(FormatAPIError(err))
	}
	return res, nil
}

func (s *Service) CachedPlaylists(userID string) ([]Playlist, bool) {
	if s == nil {
		return nil, false
	}
	s.cacheMu.RLock()
	entry, ok := s.playlistCache[userID]
	s.cacheMu.RUnlock()
	if !ok || !s.now().Before(entry.expiresAt) {
		return nil, false
	}
	return append([]Playlist(nil), entry.items...), true
}

func (s *Service) InvalidatePlaylists(userID string) {
	if s == nil {
		return
	}
	s.cacheMu.Lock()
	delete(s.playlistCache, userID)
	s.cacheMu.Unlock()
}

func (s *Service) fetchPlaylistsOnce(ctx context.Context, userID string, forceTokenRefresh bool) ([]Playlist, error) {
	svc, err := s.apiServiceForUser(ctx, userID, forceTokenRefresh)
	if err != nil {
		return nil, err
	}

	var playlists []Playlist
	pageToken := ""
	for range 5 {
		call := svc.Playlists.List([]string{"snippet", "status", "contentDetails"}).
			Mine(true).
			MaxResults(50).
			Context(ctx)
		if pageToken != "" {
			call = call.PageToken(pageToken)
		}
		resp, err := call.Do()
		if err != nil {
			return nil, err
		}
		for _, item := range resp.Items {
			pl := Playlist{ID: item.Id}
			if item.Snippet != nil {
				pl.Title = item.Snippet.Title
			}
			if item.Status != nil {
				pl.PrivacyStatus = item.Status.PrivacyStatus
			}
			if item.ContentDetails != nil {
				pl.ItemCount = item.ContentDetails.ItemCount
			}
			playlists = append(playlists, pl)
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}

	return playlists, nil
}

func (s *Service) oauthContext(ctx context.Context) context.Context {
	if s.httpClient != nil {
		return context.WithValue(ctx, oauth2.HTTPClient, s.httpClient)
	}
	return ctx
}

func (s *Service) loadToken(ctx context.Context, userID string) (*oauth2.Token, []byte, error) {
	if s.store == nil || s.sealer == nil {
		return nil, nil, errors.New("youtube service store or sealer unavailable")
	}
	settings, err := s.store.GetUserSettings(ctx, userID)
	if err != nil {
		return nil, nil, err
	}
	if len(settings.YouTubeTokensEnc) == 0 {
		if strings.TrimSpace(settings.YouTubeAuthError) != "" {
			return nil, nil, jobs.ErrYouTubeAuthExpired
		}
		return nil, nil, jobs.ErrYouTubeNotConnected
	}
	raw, err := s.sealer.Decrypt(settings.YouTubeTokensEnc)
	if err != nil {
		return nil, nil, fmt.Errorf("decrypt youtube tokens: %w", err)
	}
	var tok oauth2.Token
	if err := json.Unmarshal(raw, &tok); err != nil {
		return nil, nil, fmt.Errorf("decode youtube tokens: %w", err)
	}
	return &tok, settings.YouTubeTokensEnc, nil
}

func (s *Service) encryptToken(tok *oauth2.Token) ([]byte, error) {
	raw, err := json.Marshal(tok)
	if err != nil {
		return nil, fmt.Errorf("encode youtube token: %w", err)
	}
	enc, err := s.sealer.Encrypt(raw)
	if err != nil {
		return nil, fmt.Errorf("encrypt youtube token: %w", err)
	}
	return enc, nil
}

func (s *Service) apiServiceForUser(ctx context.Context, userID string, forceRefresh bool) (*yt.Service, error) {
	if !s.Configured() {
		return nil, ErrNotConfigured
	}
	stored, storedEnc, err := s.loadToken(ctx, userID)
	if err != nil {
		return nil, err
	}

	startTok := *stored
	if forceRefresh {
		// Clearing AccessToken and setting Expiry in the past forces oauth2 to exchange RefreshToken.
		startTok.AccessToken = ""
		startTok.Expiry = s.now().Add(-time.Hour)
	}

	oauthCtx := s.oauthContext(ctx)
	ts := &persistingTokenSource{
		service:    s,
		userID:     userID,
		last:       stored,
		currentEnc: storedEnc,
		base:       s.oauthConfig.TokenSource(oauthCtx, &startTok),
	}
	oauthClient := oauth2.NewClient(oauthCtx, ts)

	svcOpts := []option.ClientOption{option.WithHTTPClient(oauthClient)}
	if s.apiBaseURL != "" {
		svcOpts = append(svcOpts, option.WithEndpoint(s.apiBaseURL))
	}
	svc, err := yt.NewService(ctx, svcOpts...)
	if err != nil {
		return nil, fmt.Errorf("create youtube api client: %w", err)
	}
	return svc, nil
}

func (s *Service) persistRefreshedToken(userID string, expectedEnc []byte, tok *oauth2.Token) ([]byte, bool, error) {
	enc, err := s.encryptToken(tok)
	if err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, err := s.store.UpdateYouTubeTokensIfCurrent(ctx, userID, expectedEnc, enc)
	return enc, updated, err
}

func (s *Service) handleInvalidGrant(userID string, expectedEnc []byte, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	updated, markErr := s.store.MarkYouTubeAuthErrorIfCurrent(ctx, userID, expectedEnc, InvalidGrantUserMessage)
	if markErr != nil {
		s.logger.Warn("mark youtube invalid_grant failed", "user_id", userID, "err", markErr)
		return
	}
	if !updated {
		return
	}
	s.InvalidatePlaylists(userID)
	if s.onAuthInvalid != nil {
		s.onAuthInvalid(userID, err)
	}
}

type persistingTokenSource struct {
	service *Service
	userID  string

	mu         sync.Mutex
	last       *oauth2.Token
	currentEnc []byte
	base       oauth2.TokenSource
}

func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	tok, err := p.base.Token()
	if err != nil {
		if IsInvalidGrant(err) {
			p.service.handleInvalidGrant(p.userID, p.currentEnc, err)
			return nil, fmt.Errorf("%w: %v", jobs.ErrYouTubeAuthExpired, err)
		}
		return nil, err
	}

	if tok.RefreshToken == "" && p.last != nil && p.last.RefreshToken != "" {
		clone := *tok
		clone.RefreshToken = p.last.RefreshToken
		tok = &clone
	}

	changed := p.last == nil ||
		tok.AccessToken != p.last.AccessToken ||
		tok.RefreshToken != p.last.RefreshToken ||
		!tok.Expiry.Equal(p.last.Expiry)
	if changed {
		enc, updated, persistErr := p.service.persistRefreshedToken(p.userID, p.currentEnc, tok)
		if persistErr != nil {
			p.service.logger.Warn("persist refreshed youtube token failed", "user_id", p.userID, "err", persistErr)
		} else if updated {
			p.currentEnc = enc
		}
		clone := *tok
		p.last = &clone
	}

	return tok, nil
}
