package svila

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultFirebaseAPIKey = "AIzaSyCTLb0Lg8qqu-THh7voNFbUp1gpAbb5O2s"
	DefaultFirebaseProjectID = "smartcourt-server"
	DefaultIdentityBaseURL = "https://identitytoolkit.googleapis.com/v1"
	DefaultFirestoreBaseURL = "https://firestore.googleapis.com/v1"

	DefaultRequestTimeout = 30 * time.Second
	DefaultLibraryLimit   = 30
	MaxLibraryLimit       = 100
)

type Credentials struct {
	Email    string
	Password string
}

type AuthSession struct {
	IDToken      string
	UID          string
	Email        string
	RefreshToken string
	ExpiresAt    time.Time
}

type ResolveOptions struct {
	TitleTemplate string
	Location      *time.Location
	OnProgress    func(string)
}

type ResolvedVideo struct {
	VideoID      string
	CanonicalURL string
	PlaylistURL  string
	MatchDate    string
	Title        string
	Metadata     MatchMetadata
}

type LibraryItem struct {
	VideoID            string        `json:"videoId"`
	CanonicalURL       string        `json:"canonicalUrl"`
	PlaylistURL        string        `json:"playlistUrl,omitempty"`
	Playable           bool          `json:"playable"`
	MatchDate          string        `json:"matchDate"`
	Title              string        `json:"title"`
	ThumbnailURL       string        `json:"thumbnailUrl,omitempty"`
	ClubName           string        `json:"clubName,omitempty"`
	CourtName          string        `json:"courtName,omitempty"`
	DurationSeconds    float64       `json:"durationSeconds,omitempty"`
	Status             string        `json:"status,omitempty"`
	MediaStorageStatus string        `json:"mediaStorageStatus,omitempty"`
	StartTime          *time.Time    `json:"startTime,omitempty"`
	CreatedAt          *time.Time    `json:"createdAt,omitempty"`
	Shared             bool          `json:"shared"`
	Metadata           MatchMetadata `json:"metadata"`
}

func (i LibraryItem) IsColdArchived() bool {
	return isColdStorageStatus(i.MediaStorageStatus) || i.Metadata.IsColdArchived()
}

func (i LibraryItem) IsActiveRecording() bool {
	return strings.EqualFold(strings.TrimSpace(i.Status), "ACTIVE")
}

func (i LibraryItem) EffectiveTime() *time.Time {
	return effectiveItemTime(i)
}

type LibraryListOptions struct {
	Limit         int
	ExcludeShared bool
	IncludeActive bool
}

type LibraryResult struct {
	Items    []LibraryItem
	Warnings []string
}

type LibraryProvider interface {
	ListRecordings(ctx context.Context, creds Credentials, opts LibraryListOptions) (*LibraryResult, error)
}

type ClientOptions struct {
	APIKey           string
	ProjectID        string
	IdentityBaseURL  string
	FirestoreBaseURL string
	HTTPClient       *http.Client
	Now              func() time.Time
}

type Client struct {
	apiKey           string
	projectID        string
	identityBaseURL  string
	firestoreBaseURL string
	httpClient       *http.Client
	now              func() time.Time
}

var _ LibraryProvider = (*Client)(nil)

func NewClient(opts ClientOptions) *Client {
	apiKey := strings.TrimSpace(opts.APIKey)
	if apiKey == "" {
		apiKey = DefaultFirebaseAPIKey
	}
	projectID := strings.TrimSpace(opts.ProjectID)
	if projectID == "" {
		projectID = DefaultFirebaseProjectID
	}
	identityBase := strings.TrimRight(strings.TrimSpace(opts.IdentityBaseURL), "/")
	if identityBase == "" {
		identityBase = DefaultIdentityBaseURL
	}
	firestoreBase := strings.TrimRight(strings.TrimSpace(opts.FirestoreBaseURL), "/")
	if firestoreBase == "" {
		firestoreBase = DefaultFirestoreBaseURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: DefaultRequestTimeout}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	return &Client{
		apiKey:           apiKey,
		projectID:        projectID,
		identityBaseURL:  identityBase,
		firestoreBaseURL: firestoreBase,
		httpClient:       httpClient,
		now:              nowFn,
	}
}

type firebaseSignInRequest struct {
	Email             string `json:"email"`
	Password          string `json:"password"`
	ReturnSecureToken bool   `json:"returnSecureToken"`
}

type firebaseSignInResponse struct {
	IDToken      string `json:"idToken"`
	LocalID      string `json:"localId"`
	Email        string `json:"email"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    string `json:"expiresIn"`
	Error        *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type firestoreDocument struct {
	Name   string         `json:"name"`
	Fields map[string]any `json:"fields"`
	Error  *struct {
		Code    int    `json:"code"`
		Status  string `json:"status"`
		Message string `json:"message"`
	} `json:"error"`
}

type firestoreRunQueryRow struct {
	Document *firestoreDocument `json:"document"`
	ReadTime string             `json:"readTime"`
}

func (c *Client) SignIn(ctx context.Context, creds Credentials) (*AuthSession, error) {
	email := strings.TrimSpace(creds.Email)
	if email == "" || creds.Password == "" {
		return nil, ErrMissingCredentials
	}

	endpoint := fmt.Sprintf("%s/accounts:signInWithPassword?key=%s", c.identityBaseURL, url.QueryEscape(c.apiKey))
	reqBody, err := json.Marshal(firebaseSignInRequest{
		Email:             email,
		Password:          creds.Password,
		ReturnSecureToken: true,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal sign-in request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("build sign-in request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("svila sign-in request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read sign-in response: %w", err)
	}

	var parsed firebaseSignInResponse
	if err := json.Unmarshal(bodyBytes, &parsed); err != nil {
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%w: HTTP %d", ErrAuthFailed, resp.StatusCode)
		}
		return nil, fmt.Errorf("decode sign-in response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.IDToken == "" {
		if parsed.Error != nil && parsed.Error.Message != "" {
			return nil, fmt.Errorf("%w: %s", ErrAuthFailed, parsed.Error.Message)
		}
		return nil, ErrAuthFailed
	}

	var expiresAt time.Time
	if secs, err := strconv.Atoi(strings.TrimSpace(parsed.ExpiresIn)); err == nil && secs > 0 {
		expiresAt = c.now().Add(time.Duration(secs) * time.Second)
	}

	return &AuthSession{
		IDToken:      parsed.IDToken,
		UID:          strings.TrimSpace(parsed.LocalID),
		Email:        strings.TrimSpace(parsed.Email),
		RefreshToken: parsed.RefreshToken,
		ExpiresAt:    expiresAt,
	}, nil
}

func (c *Client) ResolveVideo(ctx context.Context, creds Credentials, inputURL string, opts ResolveOptions) (*ResolvedVideo, error) {
	notifyProgress(opts.OnProgress, "Validating the Svila video link…")
	parsedURL, err := ParseVideoURL(inputURL)
	if err != nil {
		return nil, err
	}

	notifyProgress(opts.OnProgress, "Signing in to Svila…")
	session, err := c.SignIn(ctx, creds)
	if err != nil {
		return nil, err
	}

	notifyProgress(opts.OnProgress, "Signed in. Requesting the recording metadata from Svila…")
	endpoint := fmt.Sprintf(
		"%s/projects/%s/databases/(default)/documents/recordingSessions/%s",
		c.firestoreBaseURL,
		url.PathEscape(c.projectID),
		url.PathEscape(parsedURL.VideoID),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build firestore document request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+session.IDToken)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch firestore recording: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrVideoNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrAccessDenied
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("firestore returned HTTP %d", resp.StatusCode)
	}

	var doc firestoreDocument
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode firestore recording document: %w", err)
	}

	notifyProgress(opts.OnProgress, "Recording found. Locating the playable HLS playlist…")
	record := DecodeFirestoreFields(doc.Fields)
	meta := ExtractMetadata(parsedURL.VideoID, record)
	if meta.IsColdArchived() {
		return nil, ErrColdArchived
	}
	if strings.EqualFold(strings.TrimSpace(meta.Status), "ACTIVE") {
		return nil, ErrRecordingActive
	}
	playlistURL, err := FindPlaylistURL(record)
	if err != nil {
		return nil, err
	}

	matchDate := ExtractMatchDate(playlistURL, meta, c.now())
	title := RenderTitleFromMetadata(opts.TitleTemplate, matchDate, meta, opts.Location)
	notifyProgress(opts.OnProgress, "Playlist located. Preparing the transfer…")

	return &ResolvedVideo{
		VideoID:      parsedURL.VideoID,
		CanonicalURL: parsedURL.CanonicalURL,
		PlaylistURL:  playlistURL,
		MatchDate:    matchDate,
		Title:        title,
		Metadata:     meta,
	}, nil
}

func (c *Client) ListRecordings(ctx context.Context, creds Credentials, opts LibraryListOptions) (*LibraryResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultLibraryLimit
	}
	if limit > MaxLibraryLimit {
		limit = MaxLibraryLimit
	}

	session, err := c.SignIn(ctx, creds)
	if err != nil {
		return nil, err
	}
	if session.UID == "" {
		return nil, fmt.Errorf("%w: missing localId in Firebase auth response", ErrAuthFailed)
	}

	ownedDocs, err := c.queryOwnedRecordings(ctx, session.IDToken, session.UID, limit, opts.IncludeActive)
	if err != nil {
		return nil, err
	}

	result := &LibraryResult{}
	itemsByID := make(map[string]LibraryItem, len(ownedDocs))
	for _, doc := range ownedDocs {
		item, ok := c.buildLibraryItem(doc, false)
		if !ok || isExcludedOwnedStatus(item.Status, opts.IncludeActive) {
			continue
		}
		itemsByID[item.VideoID] = item
	}

	if !opts.ExcludeShared {
		sharedDocs, sharedErr := c.querySharedRecordings(ctx, session.IDToken, session.UID, limit)
		if sharedErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not load recordings shared with you: %v", sharedErr))
		} else {
			for _, doc := range sharedDocs {
				item, ok := c.buildLibraryItem(doc, true)
				if !ok || isExcludedSharedStatus(item.Status, opts.IncludeActive) {
					continue
				}
				if _, exists := itemsByID[item.VideoID]; !exists {
					itemsByID[item.VideoID] = item
				}
			}
		}
	}

	items := make([]LibraryItem, 0, len(itemsByID))
	for _, item := range itemsByID {
		items = append(items, item)
	}
	sortLibraryItems(items)
	if len(items) > limit {
		items = items[:limit]
	}
	result.Items = items
	return result, nil
}

type firestoreRunQueryError struct {
	StatusCode int
	Status     string
	Message    string
}

func (e *firestoreRunQueryError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("firestore runQuery failed (%d %s): %s", e.StatusCode, e.Status, e.Message)
	}
	return fmt.Sprintf("firestore runQuery failed with HTTP %d", e.StatusCode)
}

func (e *firestoreRunQueryError) isPreconditionFailure() bool {
	return e.StatusCode == http.StatusBadRequest || strings.EqualFold(e.Status, "FAILED_PRECONDITION")
}

func (c *Client) queryOwnedRecordings(ctx context.Context, idToken, uid string, limit int, includeActive bool) ([]firestoreDocument, error) {
	historyThroughMs := c.now().Add(24 * time.Hour).UnixMilli()
	excludedValues := []map[string]any{
		{"stringValue": "DELETED"},
		{"stringValue": "UPCOMING"},
	}
	if !includeActive {
		excludedValues = []map[string]any{
			{"stringValue": "DELETED"},
			{"stringValue": "ACTIVE"},
			{"stringValue": "UPCOMING"},
		}
	}
	primaryQuery := map[string]any{
		"structuredQuery": map[string]any{
			"from": []map[string]any{{"collectionId": "recordingSessions"}},
			"where": map[string]any{
				"compositeFilter": map[string]any{
					"op": "AND",
					"filters": []map[string]any{
						fieldFilter("userId", "EQUAL", map[string]any{"stringValue": uid}),
						fieldFilter("status", "NOT_IN", map[string]any{
							"arrayValue": map[string]any{
								"values": excludedValues,
							},
						}),
						fieldFilter("createdAt", "LESS_THAN_OR_EQUAL", map[string]any{
							"integerValue": strconv.FormatInt(historyThroughMs, 10),
						}),
					},
				},
			},
			"orderBy": []map[string]any{
				orderByField("createdAt", "DESCENDING"),
				orderByField("status", "DESCENDING"),
				orderByField("__name__", "DESCENDING"),
			},
			"limit": limit,
		},
	}

	docs, err := c.runQuery(ctx, idToken, primaryQuery)
	if err == nil {
		return docs, nil
	}

	var rqErr *firestoreRunQueryError
	if !errors.As(err, &rqErr) || !rqErr.isPreconditionFailure() {
		return nil, err
	}

	fallbackLimit := limit * 2
	if fallbackLimit > MaxLibraryLimit {
		fallbackLimit = MaxLibraryLimit
	}
	fallbackQuery := map[string]any{
		"structuredQuery": map[string]any{
			"from": []map[string]any{{"collectionId": "recordingSessions"}},
			"where": fieldFilter("userId", "EQUAL", map[string]any{
				"stringValue": uid,
			}),
			"orderBy": []map[string]any{
				orderByField("createdAt", "DESCENDING"),
			},
			"limit": fallbackLimit,
		},
	}
	return c.runQuery(ctx, idToken, fallbackQuery)
}

func (c *Client) querySharedRecordings(ctx context.Context, idToken, uid string, limit int) ([]firestoreDocument, error) {
	sharedQuery := map[string]any{
		"structuredQuery": map[string]any{
			"from": []map[string]any{{"collectionId": "recordingSessions"}},
			"where": map[string]any{
				"compositeFilter": map[string]any{
					"op": "AND",
					"filters": []map[string]any{
						fieldFilter("sharedWith", "ARRAY_CONTAINS", map[string]any{"stringValue": uid}),
						fieldFilter("status", "NOT_EQUAL", map[string]any{"stringValue": "DELETED"}),
					},
				},
			},
			"orderBy": []map[string]any{
				orderByField("endTime", "DESCENDING"),
			},
			"limit": limit,
		},
	}
	return c.runQuery(ctx, idToken, sharedQuery)
}

func (c *Client) runQuery(ctx context.Context, idToken string, queryBody map[string]any) ([]firestoreDocument, error) {
	endpoint := fmt.Sprintf(
		"%s/projects/%s/databases/(default)/documents:runQuery",
		c.firestoreBaseURL,
		url.PathEscape(c.projectID),
	)

	payload, err := json.Marshal(queryBody)
	if err != nil {
		return nil, fmt.Errorf("marshal firestore runQuery: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build firestore runQuery request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+idToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("firestore runQuery request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read firestore runQuery response: %w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, ErrAccessDenied
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rqErr := &firestoreRunQueryError{StatusCode: resp.StatusCode}
		type firestoreErrorEnvelope struct {
			Error *struct {
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"error"`
		}
		var errPayload firestoreErrorEnvelope
		if json.Unmarshal(bodyBytes, &errPayload) == nil && errPayload.Error != nil {
			rqErr.Status = errPayload.Error.Status
			rqErr.Message = errPayload.Error.Message
		} else {
			var errArray []firestoreErrorEnvelope
			if json.Unmarshal(bodyBytes, &errArray) == nil && len(errArray) > 0 && errArray[0].Error != nil {
				rqErr.Status = errArray[0].Error.Status
				rqErr.Message = errArray[0].Error.Message
			}
		}
		return nil, rqErr
	}

	dec := json.NewDecoder(bytes.NewReader(bodyBytes))
	dec.UseNumber()
	var rows []firestoreRunQueryRow
	if err := dec.Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode firestore runQuery rows: %w", err)
	}

	docs := make([]firestoreDocument, 0, len(rows))
	for _, row := range rows {
		if row.Document != nil {
			docs = append(docs, *row.Document)
		}
	}
	return docs, nil
}

func (c *Client) buildLibraryItem(doc firestoreDocument, shared bool) (LibraryItem, bool) {
	videoID := path.Base(strings.TrimSpace(doc.Name))
	if videoID == "" || videoID == "." || videoID == "/" {
		return LibraryItem{}, false
	}

	record := DecodeFirestoreFields(doc.Fields)
	meta := ExtractMetadata(videoID, record)
	playlistURL, err := FindPlaylistURL(record)
	playable := err == nil && !meta.IsColdArchived() && !strings.EqualFold(strings.TrimSpace(meta.Status), "ACTIVE")
	if !playable {
		playlistURL = ""
	}

	dateSourceURL := playlistURL
	if dateSourceURL == "" {
		dateSourceURL = stringField(record, "recordingSessionUrl")
	}
	matchDate := ExtractMatchDate(dateSourceURL, meta, c.now())
	title := meta.SessionName
	if title == "" {
		title = RenderTitleFromMetadata(DefaultTitleTemplate, matchDate, meta, nil)
	}

	return LibraryItem{
		VideoID:            videoID,
		CanonicalURL:       fmt.Sprintf("https://app.svila.ai/videos/%s", videoID),
		PlaylistURL:        playlistURL,
		Playable:           playable,
		MatchDate:          matchDate,
		Title:              title,
		ThumbnailURL:       meta.ThumbnailURL,
		ClubName:           meta.ClubName,
		CourtName:          meta.CourtDisplay(),
		DurationSeconds:    meta.DurationSeconds,
		Status:             meta.Status,
		MediaStorageStatus: meta.MediaStorageStatus,
		StartTime:          meta.StartTime,
		CreatedAt:          meta.CreatedAt,
		Shared:             shared,
		Metadata:           meta,
	}, true
}

func isExcludedOwnedStatus(status string, includeActive bool) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETED", "UPCOMING":
		return true
	case "ACTIVE":
		return !includeActive
	default:
		return false
	}
}

func isExcludedSharedStatus(status string, includeActive bool) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETED", "UPCOMING":
		return true
	case "ACTIVE":
		return !includeActive
	default:
		return false
	}
}

func sortLibraryItems(items []LibraryItem) {
	sort.Slice(items, func(i, j int) bool {
		ti := effectiveItemTime(items[i])
		tj := effectiveItemTime(items[j])
		if ti != nil && tj != nil {
			if !ti.Equal(*tj) {
				return ti.After(*tj)
			}
		} else if ti != nil || tj != nil {
			return ti != nil
		}
		return items[i].VideoID > items[j].VideoID
	})
}

func effectiveItemTime(item LibraryItem) *time.Time {
	if item.StartTime != nil {
		return item.StartTime
	}
	if item.CreatedAt != nil {
		return item.CreatedAt
	}
	return item.Metadata.EndTime
}

func fieldFilter(fieldPath, op string, value map[string]any) map[string]any {
	return map[string]any{
		"fieldFilter": map[string]any{
			"field": map[string]any{"fieldPath": fieldPath},
			"op":    op,
			"value": value,
		},
	}
}

func orderByField(fieldPath, direction string) map[string]any {
	return map[string]any{
		"field":     map[string]any{"fieldPath": fieldPath},
		"direction": direction,
	}
}

func notifyProgress(fn func(string), msg string) {
	if fn != nil {
		fn(msg)
	}
}
