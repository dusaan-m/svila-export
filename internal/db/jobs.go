package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

var ErrInvalidJobState = errors.New("job state does not allow this operation")

type DuplicateJobError struct {
	Active   bool
	Existing Job
}

func (e *DuplicateJobError) Error() string {
	if e.Active {
		return fmt.Sprintf("svila video %s already has an active transfer (%s)", e.Existing.SvilaVideoID, e.Existing.ID)
	}
	return fmt.Sprintf("svila video %s was already transferred (%s)", e.Existing.SvilaVideoID, e.Existing.ID)
}

type CreateJobParams struct {
	UserID           string
	SourceURL        string
	SvilaVideoID     string
	Title            string
	Description      string
	PrivacyStatus    string
	TargetPlaylistID string
	UploadEnabled    bool
	WaitForSvila     bool
	Message          string
}

type RequeueJobOptions struct {
	AllowedStatuses  []string
	Message          string
	ClearMissing     bool
	SetSkipped       bool
	SkippedSegments  string
	SegmentCount     *int
	DurationSeconds  *float64
	ClearMP4         bool
	ClearYouTube     bool
	SetUploadEnabled *bool
	ClearCompletedAt bool
}

type RecoveryResult struct {
	RequeuedCount          int
	ReadyCount             int
	FailedCount            int
	ResumeYouTubeJobs      []Job
	ResumeWaitingSvilaJobs []Job
}

const jobSelectCols = `
	id, user_id, source_url, svila_video_id, playlist_url, match_date,
	svila_meta_json, title, description, privacy_status, target_playlist_id,
	upload_enabled, status, queue_position, message, progress_json,
	missing_segments, skipped_segments, duration_seconds, segment_count,
	output_bytes, segments_state, mp4_state, mp4_deleted_at,
	youtube_video_id, youtube_url, playlist_added, playlist_error,
	yt_processing_json, created_at, updated_at, completed_at
`

type rowScanner interface {
	Scan(dest ...any) error
}

type queryExecutor interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanJob(scanner rowScanner) (Job, error) {
	var j Job
	var playlistURL, matchDate, metaJSON, missingSeg, skippedSeg sql.NullString
	var mp4DeletedAt, ytVideoID, ytURL, ytProcJSON, completedAt sql.NullString
	var queuePos, segCount sql.NullInt64
	var durationSec sql.NullFloat64
	var outputBytes sql.NullInt64
	var uploadEnabled, playlistAdded int
	var createdStr, updatedStr string

	err := scanner.Scan(
		&j.ID, &j.UserID, &j.SourceURL, &j.SvilaVideoID, &playlistURL, &matchDate,
		&metaJSON, &j.Title, &j.Description, &j.PrivacyStatus, &j.TargetPlaylistID,
		&uploadEnabled, &j.Status, &queuePos, &j.Message, &j.ProgressJSON,
		&missingSeg, &skippedSeg, &durationSec, &segCount,
		&outputBytes, &j.SegmentsState, &j.MP4State, &mp4DeletedAt,
		&ytVideoID, &ytURL, &playlistAdded, &j.PlaylistError,
		&ytProcJSON, &createdStr, &updatedStr, &completedAt,
	)
	if err != nil {
		return Job{}, err
	}

	j.PlaylistURL = playlistURL.String
	j.MatchDate = matchDate.String
	j.SvilaMetaJSON = metaJSON.String
	j.MissingSegments = missingSeg.String
	j.SkippedSegments = skippedSeg.String
	j.UploadEnabled = uploadEnabled == 1
	j.PlaylistAdded = playlistAdded == 1
	j.YouTubeVideoID = ytVideoID.String
	j.YouTubeURL = ytURL.String
	j.YTProcessingJSON = ytProcJSON.String

	if queuePos.Valid {
		v := int(queuePos.Int64)
		j.QueuePosition = &v
	}
	if segCount.Valid {
		v := int(segCount.Int64)
		j.SegmentCount = &v
	}
	if durationSec.Valid {
		v := durationSec.Float64
		j.DurationSeconds = &v
	}
	if outputBytes.Valid {
		v := outputBytes.Int64
		j.OutputBytes = &v
	}
	if j.MP4DeletedAt, err = parseOptionalTime(mp4DeletedAt, "job mp4_deleted_at"); err != nil {
		return Job{}, err
	}
	if j.CompletedAt, err = parseOptionalTime(completedAt, "job completed_at"); err != nil {
		return Job{}, err
	}

	createdAt, err := ParseTime(createdStr)
	if err != nil {
		return Job{}, fmt.Errorf("parse job created_at: %w", err)
	}
	updatedAt, err := ParseTime(updatedStr)
	if err != nil {
		return Job{}, fmt.Errorf("parse job updated_at: %w", err)
	}
	j.CreatedAt = createdAt
	j.UpdatedAt = updatedAt
	return j, nil
}

func getJobExec(ctx context.Context, exec queryExecutor, id string) (*Job, error) {
	row := exec.QueryRowContext(ctx, `SELECT `+jobSelectCols+` FROM jobs WHERE id = ?`, id)
	j, err := scanJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("query job %q: %w", id, err)
	}
	return &j, nil
}

func getJobForUserExec(ctx context.Context, exec queryExecutor, userID, id string) (*Job, error) {
	row := exec.QueryRowContext(ctx, `SELECT `+jobSelectCols+` FROM jobs WHERE id = ? AND user_id = ?`, id, userID)
	j, err := scanJob(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("query job %q for user: %w", id, err)
	}
	return &j, nil
}

func queryJobsList(ctx context.Context, exec queryExecutor, query string, args ...any) ([]Job, error) {
	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var jobs []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("scan job: %w", err)
		}
		jobs = append(jobs, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate jobs: %w", err)
	}
	return jobs, nil
}

func reindexQueueTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id
		FROM jobs
		WHERE status = ?
		ORDER BY COALESCE(queue_position, 2147483647) ASC, created_at ASC, id ASC
	`, JobStatusQueued)
	if err != nil {
		return fmt.Errorf("query queued jobs for reindex: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan queued job id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate queued jobs for reindex: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close queued jobs cursor: %w", err)
	}

	for idx, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET queue_position = ? WHERE id = ?`, idx+1, id); err != nil {
			return fmt.Errorf("update queue position for %q: %w", id, err)
		}
	}
	return nil
}

func nextQueuePositionTx(ctx context.Context, tx *sql.Tx) (int, error) {
	var maxPos sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(queue_position) FROM jobs WHERE status = ?`, JobStatusQueued).Scan(&maxPos); err != nil {
		return 0, fmt.Errorf("query max queue position: %w", err)
	}
	if !maxPos.Valid || maxPos.Int64 < 0 {
		return 1, nil
	}
	return int(maxPos.Int64) + 1, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (*Job, error) {
	return getJobExec(ctx, s.db, id)
}

func (s *Store) GetJobForUser(ctx context.Context, userID, id string) (*Job, error) {
	return getJobForUserExec(ctx, s.db, userID, id)
}

// ListJobsByUser includes all active jobs and limits only the most recent history.
func (s *Store) ListJobsByUser(ctx context.Context, userID string, historyLimit int) ([]Job, error) {
	if historyLimit <= 0 {
		historyLimit = 100
	}

	activeStatuses := []string{
		JobStatusWaitingSvila,
		JobStatusQueued,
		JobStatusResolving,
		JobStatusDownloading,
		JobStatusAssembling,
		JobStatusUploading,
		JobStatusYouTubeProcessing,
	}
	statusPlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(activeStatuses)), ",")
	query := `
		WITH active_jobs AS (
			SELECT ` + jobSelectCols + ` FROM jobs
			WHERE user_id = ? AND status IN (` + statusPlaceholders + `)
		), recent_history AS (
			SELECT ` + jobSelectCols + ` FROM jobs
			WHERE user_id = ? AND status NOT IN (` + statusPlaceholders + `)
			ORDER BY created_at DESC, id DESC
			LIMIT ?
		)
		SELECT * FROM active_jobs
		UNION ALL
		SELECT * FROM recent_history
		ORDER BY created_at DESC, id DESC
	`
	args := make([]any, 0, len(activeStatuses)*2+3)
	args = append(args, userID)
	for _, status := range activeStatuses {
		args = append(args, status)
	}
	args = append(args, userID)
	for _, status := range activeStatuses {
		args = append(args, status)
	}
	args = append(args, historyLimit)

	jobs, err := queryJobsList(ctx, s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list dashboard jobs: %w", err)
	}
	return jobs, nil
}

func (s *Store) ListJobsByUserAndSvilaIDs(ctx context.Context, userID string, videoIDs []string) ([]Job, error) {
	seen := make(map[string]struct{}, len(videoIDs))
	unique := make([]string, 0, len(videoIDs))
	for _, raw := range videoIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}

	placeholders := strings.Repeat("?,", len(unique))
	placeholders = strings.TrimSuffix(placeholders, ",")

	args := make([]any, 0, len(unique)+1)
	args = append(args, userID)
	for _, id := range unique {
		args = append(args, id)
	}

	query := `SELECT ` + jobSelectCols + ` FROM jobs WHERE user_id = ? AND svila_video_id IN (` + placeholders + `) ORDER BY created_at DESC`
	jobs, err := queryJobsList(ctx, s.db, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list jobs by svila video IDs: %w", err)
	}
	return jobs, nil
}

func (s *Store) CreateJobChecked(ctx context.Context, params CreateJobParams, force bool) (*Job, error) {
	var created *Job
	err := s.withTx(ctx, "create job", func(tx *sql.Tx) error {
		existing, err := queryJobsList(ctx, tx,
			`SELECT `+jobSelectCols+` FROM jobs WHERE user_id = ? AND svila_video_id = ? ORDER BY created_at DESC`,
			params.UserID, params.SvilaVideoID,
		)
		if err != nil {
			return fmt.Errorf("check duplicate jobs: %w", err)
		}

		for _, j := range existing {
			if j.IsInFlightTransfer() {
				return &DuplicateJobError{Active: true, Existing: j}
			}
		}
		if !force {
			for _, j := range existing {
				if j.IsSoftDuplicateStatus() {
					return &DuplicateJobError{Active: false, Existing: j}
				}
			}
		}

		jobID, err := newUUIDv7()
		if err != nil {
			return err
		}

		initialStatus := JobStatusQueued
		var posArg any
		if params.WaitForSvila {
			initialStatus = JobStatusWaitingSvila
			posArg = nil
		} else {
			pos, err := nextQueuePositionTx(ctx, tx)
			if err != nil {
				return err
			}
			posArg = pos
		}

		nowStr := FormatTime(time.Now().UTC())
		privacy := strings.TrimSpace(params.PrivacyStatus)
		if privacy == "" {
			privacy = "private"
		}
		message := params.Message
		if message == "" {
			if params.WaitForSvila {
				message = "Waiting for Svila to finish processing…"
			} else {
				message = "Waiting in transfer queue…"
			}
		}

		_, err = tx.ExecContext(ctx, `
			INSERT INTO jobs (
				id, user_id, source_url, svila_video_id,
				title, description, privacy_status, target_playlist_id, upload_enabled,
				status, queue_position, message, progress_json,
				segments_state, mp4_state, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '{}', ?, ?, ?, ?)
		`,
			jobID, params.UserID, params.SourceURL, params.SvilaVideoID,
			params.Title, params.Description, privacy, params.TargetPlaylistID, boolToInt(params.UploadEnabled),
			initialStatus, posArg, message,
			ArtifactStatePending, ArtifactStatePending, nowStr, nowStr,
		)
		if err != nil {
			return fmt.Errorf("insert job: %w", err)
		}

		if initialStatus == JobStatusQueued {
			if err := reindexQueueTx(ctx, tx); err != nil {
				return err
			}
		}

		created, err = getJobExec(ctx, tx, jobID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

func (s *Store) ClaimNextQueuedJob(ctx context.Context, determineStartStatus func(Job) (status, message string)) (*Job, error) {
	var claimed *Job
	err := s.withTx(ctx, "claim job", func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT `+jobSelectCols+`
			FROM jobs
			WHERE status = ?
			ORDER BY COALESCE(queue_position, 2147483647) ASC, created_at ASC, id ASC
			LIMIT 1
		`, JobStatusQueued)
		j, err := scanJob(row)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("select next queued job: %w", err)
		}

		startStatus := JobStatusResolving
		startMessage := "Starting transfer…"
		if determineStartStatus != nil {
			st, msg := determineStartStatus(j)
			if st != "" {
				startStatus = st
			}
			if msg != "" {
				startMessage = msg
			}
		}

		nowStr := FormatTime(time.Now().UTC())
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = ?, queue_position = NULL, message = ?, updated_at = ?
			WHERE id = ? AND status = ?
		`, startStatus, startMessage, nowStr, j.ID, JobStatusQueued)
		if err != nil {
			return fmt.Errorf("claim queued job %q: %w", j.ID, err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("claim queued job rows affected: %w", err)
		}
		if affected == 0 {
			return ErrNotFound
		}

		if err := reindexQueueTx(ctx, tx); err != nil {
			return err
		}

		claimed, err = getJobExec(ctx, tx, j.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// UpdateJobResolved persists Svila playlist resolution results while preserving any concurrent
// inline title edits via renderTitle(currentTitle).
func (s *Store) UpdateJobResolved(
	ctx context.Context,
	id string,
	playlistURL string,
	matchDate string,
	metaJSON string,
	durationSec *float64,
	renderTitle func(currentTitle string) string,
) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "resolve update", func(tx *sql.Tx) error {
		current, err := getJobExec(ctx, tx, id)
		if err != nil {
			return err
		}

		title := current.Title
		if renderTitle != nil {
			title = renderTitle(current.Title)
		}

		dur := current.DurationSeconds
		if dur == nil && durationSec != nil && *durationSec > 0 {
			v := *durationSec
			dur = &v
		}

		nowStr := FormatTime(time.Now().UTC())
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET playlist_url = ?, match_date = ?, svila_meta_json = ?, title = ?, duration_seconds = ?, updated_at = ?
			WHERE id = ?
		`, playlistURL, matchDate, metaJSON, title, dur, nowStr, id); err != nil {
			return fmt.Errorf("update resolved job %q: %w", id, err)
		}

		updated, err = getJobExec(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) UpdateJobProgress(ctx context.Context, id, message, progressJSON string, durationSec *float64, segmentCount *int) error {
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectRow(ctx, fmt.Sprintf("update job progress %q", id), `
		UPDATE jobs
		SET message = ?,
			progress_json = ?,
			duration_seconds = COALESCE(?, duration_seconds),
			segment_count = COALESCE(?, segment_count),
			updated_at = ?
		WHERE id = ?
	`, message, defaultProgressJSON(progressJSON), durationSec, segmentCount, nowStr, id)
}

func (s *Store) UpdateJobStage(ctx context.Context, id, status, message, progressJSON string, markCompleted bool) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	var completedAt sql.NullString
	if markCompleted {
		completedAt = nullString(nowStr)
	}

	return s.execExpectJob(ctx, id, fmt.Sprintf("update job stage %q", id), `
		UPDATE jobs
		SET status = ?,
			queue_position = CASE WHEN ? = 'queued' THEN queue_position ELSE NULL END,
			message = ?,
			progress_json = ?,
			updated_at = ?,
			completed_at = COALESCE(?, completed_at)
		WHERE id = ?
	`, status, status, message, defaultProgressJSON(progressJSON), nowStr, completedAt, id)
}

func (s *Store) UpdateJobDownloadComplete(ctx context.Context, id string, durationSec float64, segmentCount int, progressJSON string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectJob(ctx, id, fmt.Sprintf("update job download complete %q", id), `
		UPDATE jobs
		SET segments_state = ?,
			missing_segments = NULL,
			duration_seconds = ?,
			segment_count = ?,
			progress_json = ?,
			updated_at = ?
		WHERE id = ?
	`, ArtifactStateAvailable, durationSec, segmentCount, defaultProgressJSON(progressJSON), nowStr, id)
}

func (s *Store) UpdateJobMissingSegments(ctx context.Context, id, missingJSON, segmentsState, message, progressJSON string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	if segmentsState == "" {
		segmentsState = ArtifactStatePending
	}
	return s.execExpectJob(ctx, id, fmt.Sprintf("update job missing segments %q", id), `
		UPDATE jobs
		SET status = ?,
			queue_position = NULL,
			missing_segments = ?,
			segments_state = ?,
			message = ?,
			progress_json = ?,
			updated_at = ?
		WHERE id = ?
	`, JobStatusFailed, missingJSON, segmentsState, message, defaultProgressJSON(progressJSON), nowStr, id)
}

func (s *Store) UpdateJobAssemblyComplete(ctx context.Context, id string, outputBytes int64, progressJSON string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectJob(ctx, id, fmt.Sprintf("update job assembly complete %q", id), `
		UPDATE jobs
		SET mp4_state = ?,
			mp4_deleted_at = NULL,
			output_bytes = ?,
			progress_json = ?,
			updated_at = ?
		WHERE id = ?
	`, ArtifactStateAvailable, outputBytes, defaultProgressJSON(progressJSON), nowStr, id)
}

func (s *Store) MarkJobSegmentsDeleted(ctx context.Context, id string) error {
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectRow(ctx, fmt.Sprintf("mark job segments deleted %q", id), `
		UPDATE jobs
		SET segments_state = ?, updated_at = ?
		WHERE id = ?
	`, ArtifactStateDeleted, nowStr, id)
}

// UpdateJobMetadata applies pre-upload title, description, privacy, and playlist edits.
// Edits are strictly blocked once a job enters uploading or terminal states.
func (s *Store) UpdateJobMetadata(ctx context.Context, userID, id, title, description, privacy, targetPlaylistID string) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "update job metadata", func(tx *sql.Tx) error {
		current, err := getJobForUserExec(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if !current.IsEditable() {
			return ErrInvalidJobState
		}

		nowStr := FormatTime(time.Now().UTC())
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET title = ?, description = ?, privacy_status = ?, target_playlist_id = ?, updated_at = ?
			WHERE id = ? AND user_id = ? AND status IN (?, ?, ?, ?, ?, ?)
		`,
			title, description, privacy, targetPlaylistID, nowStr,
			id, userID,
			JobStatusWaitingSvila, JobStatusQueued, JobStatusResolving, JobStatusDownloading, JobStatusAssembling, JobStatusReady,
		)
		if err != nil {
			return fmt.Errorf("update job metadata %q: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("update job metadata rows affected: %w", err)
		}
		if n == 0 {
			return ErrInvalidJobState
		}

		updated, err = getJobForUserExec(ctx, tx, userID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) RequeueJob(ctx context.Context, userID, id string, opts RequeueJobOptions) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "requeue job", func(tx *sql.Tx) error {
		current, err := getJobForUserExec(ctx, tx, userID, id)
		if err != nil {
			return err
		}

		if len(opts.AllowedStatuses) > 0 && !slices.Contains(opts.AllowedStatuses, current.Status) {
			return ErrInvalidJobState
		}

		pos, err := nextQueuePositionTx(ctx, tx)
		if err != nil {
			return err
		}

		nowStr := FormatTime(time.Now().UTC())
		message := opts.Message
		if message == "" {
			message = "Waiting in transfer queue…"
		}

		missingArg := nullString(current.MissingSegments)
		if opts.ClearMissing {
			missingArg = sql.NullString{}
		}

		skippedArg := nullString(current.SkippedSegments)
		if opts.SetSkipped {
			skippedArg = nullString(opts.SkippedSegments)
		}

		segCount := current.SegmentCount
		if opts.SegmentCount != nil {
			v := *opts.SegmentCount
			segCount = &v
		}

		durSec := current.DurationSeconds
		if opts.DurationSeconds != nil {
			v := *opts.DurationSeconds
			durSec = &v
		}

		mp4State := current.MP4State
		mp4DeletedAt := nullTime(current.MP4DeletedAt)
		outputBytes := current.OutputBytes
		if opts.ClearMP4 {
			mp4State = ArtifactStatePending
			mp4DeletedAt = sql.NullString{}
			outputBytes = nil
		}

		uploadEnabled := current.UploadEnabled
		if opts.SetUploadEnabled != nil {
			uploadEnabled = *opts.SetUploadEnabled
		}

		var completedAt sql.NullString
		if !opts.ClearCompletedAt {
			completedAt = nullTime(current.CompletedAt)
		}

		var ytVideoID, ytURL, ytProcJSON sql.NullString
		if !opts.ClearYouTube {
			ytVideoID = nullString(current.YouTubeVideoID)
			ytURL = nullString(current.YouTubeURL)
			ytProcJSON = nullString(current.YTProcessingJSON)
		}
		playlistAdded := current.PlaylistAdded
		playlistError := current.PlaylistError
		if opts.ClearYouTube {
			playlistAdded = false
			playlistError = ""
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = ?,
				queue_position = ?,
				message = ?,
				missing_segments = ?,
				skipped_segments = ?,
				segment_count = ?,
				duration_seconds = ?,
				mp4_state = ?,
				mp4_deleted_at = ?,
				output_bytes = ?,
				upload_enabled = ?,
				youtube_video_id = ?,
				youtube_url = ?,
				playlist_added = ?,
				playlist_error = ?,
				yt_processing_json = ?,
				completed_at = ?,
				updated_at = ?
			WHERE id = ? AND user_id = ?
		`,
			JobStatusQueued, pos, message,
			missingArg, skippedArg, segCount, durSec,
			mp4State, mp4DeletedAt, outputBytes,
			boolToInt(uploadEnabled),
			ytVideoID, ytURL, boolToInt(playlistAdded), playlistError, ytProcJSON,
			completedAt, nowStr,
			id, userID,
		); err != nil {
			return fmt.Errorf("requeue job %q: %w", id, err)
		}

		if err := reindexQueueTx(ctx, tx); err != nil {
			return err
		}

		updated, err = getJobForUserExec(ctx, tx, userID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) CancelQueuedJob(ctx context.Context, userID, id, message string) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "cancel queued job", func(tx *sql.Tx) error {
		current, err := getJobForUserExec(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if current.Status != JobStatusQueued {
			return ErrInvalidJobState
		}

		if message == "" {
			message = "Cancelled by user."
		}
		nowStr := FormatTime(time.Now().UTC())
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = ?, queue_position = NULL, message = ?, updated_at = ?
			WHERE id = ? AND user_id = ? AND status = ?
		`, JobStatusCancelled, message, nowStr, id, userID, JobStatusQueued)
		if err != nil {
			return fmt.Errorf("cancel queued job %q: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("cancel queued job rows affected: %w", err)
		}
		if n == 0 {
			return ErrInvalidJobState
		}

		if err := reindexQueueTx(ctx, tx); err != nil {
			return err
		}

		updated, err = getJobForUserExec(ctx, tx, userID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) CancelWaitingSvilaJob(ctx context.Context, userID, id, message string) (*Job, error) {
	if message == "" {
		message = "Cancelled by user."
	}
	nowStr := FormatTime(time.Now().UTC())
	return s.execGuardedJob(ctx, id, fmt.Sprintf("cancel waiting_svila job %q", id), `
		UPDATE jobs
		SET status = ?, queue_position = NULL, message = ?, updated_at = ?
		WHERE id = ? AND user_id = ? AND status = ?
	`, JobStatusCancelled, message, nowStr, id, userID, JobStatusWaitingSvila)
}

func (s *Store) UpdateWaitingSvilaMessage(ctx context.Context, id, message string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	return s.execGuardedJob(ctx, id, fmt.Sprintf("update waiting_svila message %q", id), `
		UPDATE jobs
		SET message = ?, updated_at = ?
		WHERE id = ? AND status = ?
	`, message, nowStr, id, JobStatusWaitingSvila)
}

func (s *Store) FailWaitingSvilaJob(ctx context.Context, id, message string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	return s.execGuardedJob(ctx, id, fmt.Sprintf("fail waiting_svila job %q", id), `
		UPDATE jobs
		SET status = ?, queue_position = NULL, message = ?, updated_at = ?
		WHERE id = ? AND status = ?
	`, JobStatusFailed, message, nowStr, id, JobStatusWaitingSvila)
}

func (s *Store) TransitionWaitingSvilaToQueued(
	ctx context.Context,
	id string,
	playlistURL string,
	matchDate string,
	metaJSON string,
	durationSec *float64,
	renderTitle func(currentTitle string) string,
	message string,
) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "transition waiting_svila to queued", func(tx *sql.Tx) error {
		current, err := getJobExec(ctx, tx, id)
		if err != nil {
			return err
		}
		if current.Status != JobStatusWaitingSvila {
			return ErrInvalidJobState
		}

		title := current.Title
		if renderTitle != nil {
			title = renderTitle(current.Title)
		}

		dur := current.DurationSeconds
		if dur == nil && durationSec != nil && *durationSec > 0 {
			v := *durationSec
			dur = &v
		}

		pos, err := nextQueuePositionTx(ctx, tx)
		if err != nil {
			return err
		}

		if message == "" {
			message = "Svila recording ready — queued for download…"
		}

		nowStr := FormatTime(time.Now().UTC())
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET playlist_url = ?,
				match_date = ?,
				svila_meta_json = ?,
				title = ?,
				duration_seconds = ?,
				status = ?,
				queue_position = ?,
				message = ?,
				updated_at = ?
			WHERE id = ? AND status = ?
		`, playlistURL, matchDate, metaJSON, title, dur, JobStatusQueued, pos, message, nowStr, id, JobStatusWaitingSvila)
		if err != nil {
			return fmt.Errorf("transition waiting_svila job %q: %w", id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("transition waiting_svila rows affected: %w", err)
		}
		if n == 0 {
			return ErrInvalidJobState
		}

		if err := reindexQueueTx(ctx, tx); err != nil {
			return err
		}

		updated, err = getJobExec(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) MarkJobCancelled(ctx context.Context, id, message string) (*Job, error) {
	if message == "" {
		message = "Cancelled by user."
	}
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectJob(ctx, id, fmt.Sprintf("mark job cancelled %q", id), `
		UPDATE jobs
		SET status = ?, queue_position = NULL, message = ?, updated_at = ?
		WHERE id = ?
	`, JobStatusCancelled, message, nowStr, id)
}

func (s *Store) MarkJobMP4Deleted(ctx context.Context, userID, id string, now time.Time) (*Job, error) {
	var updated *Job
	err := s.withTx(ctx, "mark mp4 deleted", func(tx *sql.Tx) error {
		current, err := getJobForUserExec(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if current.IsInFlightTransfer() {
			return ErrInvalidJobState
		}

		nowStr := FormatTime(now.UTC())
		newStatus := current.Status
		newMessage := current.Message
		if current.Status == JobStatusReady {
			newStatus = JobStatusCancelled
			newMessage = "Local MP4 deleted — tap Retry to re-download."
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET mp4_state = ?, mp4_deleted_at = ?, status = ?, message = ?, updated_at = ?
			WHERE id = ? AND user_id = ?
		`, ArtifactStateDeleted, nowStr, newStatus, newMessage, nowStr, id, userID); err != nil {
			return fmt.Errorf("mark job %q mp4 deleted: %w", id, err)
		}

		updated, err = getJobForUserExec(ctx, tx, userID, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (s *Store) DeleteJob(ctx context.Context, userID, id string) (*Job, error) {
	var current *Job
	err := s.withTx(ctx, "delete job", func(tx *sql.Tx) error {
		var err error
		current, err = getJobForUserExec(ctx, tx, userID, id)
		if err != nil {
			return err
		}
		if current.IsRunningTransfer() {
			return ErrInvalidJobState
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ? AND user_id = ?`, id, userID); err != nil {
			return fmt.Errorf("delete job %q: %w", id, err)
		}

		if current.Status == JobStatusQueued {
			if err := reindexQueueTx(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return current, nil
}

// RecoverInProgressJobs performs startup crash recovery:
//   - resolving/downloading/assembling -> queued at front of FIFO queue (cleaning partial MP4s)
//   - uploading with verified match.mp4 -> ready (avoiding duplicate YouTube uploads)
//   - uploading without match.mp4 -> failed
//   - youtube_processing -> returned for async monitor resumption
func (s *Store) RecoverInProgressJobs(
	ctx context.Context,
	verifyMP4 func(job Job) (size int64, ok bool),
	cleanupPartialMP4 func(jobID string),
) (RecoveryResult, error) {
	var result RecoveryResult
	var partialMP4IDs []string

	uploading, err := queryJobsList(ctx, s.db, `
		SELECT `+jobSelectCols+`
		FROM jobs
		WHERE status = ?
		ORDER BY created_at ASC, id ASC
	`, JobStatusUploading)
	if err != nil {
		return RecoveryResult{}, fmt.Errorf("query interrupted uploading jobs: %w", err)
	}
	verifiedMP4s := make(map[string]int64, len(uploading))
	for _, job := range uploading {
		if verifyMP4 != nil {
			if size, ok := verifyMP4(job); ok {
				verifiedMP4s[job.ID] = size
			}
		}
	}

	err = s.withTx(ctx, "recovery", func(tx *sql.Tx) error {
		nowStr := FormatTime(time.Now().UTC())

		inProgress, err := queryJobsList(ctx, tx, `
			SELECT `+jobSelectCols+`
			FROM jobs
			WHERE status IN (?, ?, ?)
			ORDER BY created_at ASC, id ASC
		`, JobStatusResolving, JobStatusDownloading, JobStatusAssembling)
		if err != nil {
			return fmt.Errorf("query interrupted jobs: %w", err)
		}

		baseFrontPos := -len(inProgress) - 10
		for i, j := range inProgress {
			if j.Status == JobStatusAssembling && j.MP4State != ArtifactStateAvailable {
				partialMP4IDs = append(partialMP4IDs, j.ID)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = ?, queue_position = ?, message = ?, updated_at = ?
				WHERE id = ?
			`, JobStatusQueued, baseFrontPos+i, "Resumed in queue after server restart.", nowStr, j.ID); err != nil {
				return fmt.Errorf("requeue interrupted job %q: %w", j.ID, err)
			}
			result.RequeuedCount++
		}

		for _, j := range uploading {
			size, ok := verifiedMP4s[j.ID]
			if ok {
				if _, err := tx.ExecContext(ctx, `
					UPDATE jobs
					SET status = ?, queue_position = NULL, mp4_state = ?, output_bytes = ?, message = ?, updated_at = ?
					WHERE id = ?
				`,
					JobStatusReady,
					ArtifactStateAvailable,
					size,
					"Upload interrupted by server restart — tap Retry upload if it didn't finish on YouTube",
					nowStr,
					j.ID,
				); err != nil {
					return fmt.Errorf("recover uploading job %q to ready: %w", j.ID, err)
				}
				result.ReadyCount++
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE jobs
					SET status = ?, queue_position = NULL, mp4_state = ?, message = ?, updated_at = ?
					WHERE id = ?
				`,
					JobStatusFailed,
					ArtifactStateDeleted,
					"Upload interrupted by server restart and local MP4 is missing or invalid — tap Retry to re-download.",
					nowStr,
					j.ID,
				); err != nil {
					return fmt.Errorf("recover uploading job %q to failed: %w", j.ID, err)
				}
				result.FailedCount++
			}
		}

		ytJobs, err := queryJobsList(ctx, tx, `
			SELECT `+jobSelectCols+`
			FROM jobs
			WHERE status = ?
			ORDER BY created_at ASC, id ASC
		`, JobStatusYouTubeProcessing)
		if err != nil {
			return fmt.Errorf("query youtube_processing jobs: %w", err)
		}
		result.ResumeYouTubeJobs = ytJobs

		waitingSvilaJobs, err := queryJobsList(ctx, tx, `
			SELECT `+jobSelectCols+`
			FROM jobs
			WHERE status = ?
			ORDER BY created_at ASC, id ASC
		`, JobStatusWaitingSvila)
		if err != nil {
			return fmt.Errorf("query waiting_svila jobs: %w", err)
		}
		result.ResumeWaitingSvilaJobs = waitingSvilaJobs

		return reindexQueueTx(ctx, tx)
	})
	if err != nil {
		return RecoveryResult{}, err
	}

	if cleanupPartialMP4 != nil {
		for _, id := range partialMP4IDs {
			cleanupPartialMP4(id)
		}
	}

	return result, nil
}

func (s *Store) UpdateJobUploadComplete(
	ctx context.Context,
	id, videoID, videoURL string,
	playlistAdded bool,
	playlistError, message, progressJSON, ytProcessingJSON string,
) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	return s.execExpectJob(ctx, id, fmt.Sprintf("update job upload complete %q", id), `
		UPDATE jobs
		SET status = ?,
			queue_position = NULL,
			youtube_video_id = ?,
			youtube_url = ?,
			playlist_added = ?,
			playlist_error = ?,
			yt_processing_json = ?,
			message = ?,
			progress_json = ?,
			updated_at = ?
		WHERE id = ?
	`,
		JobStatusYouTubeProcessing,
		videoID,
		videoURL,
		boolToInt(playlistAdded),
		playlistError,
		nullString(ytProcessingJSON),
		message,
		defaultProgressJSON(progressJSON),
		nowStr,
		id,
	)
}

// UpdateJobYouTubeProcessing updates YouTube SD/HD processing state for a job currently in youtube_processing.
// It guards the update with WHERE status = 'youtube_processing' so concurrent deletion or retry is never clobbered.
func (s *Store) UpdateJobYouTubeProcessing(
	ctx context.Context,
	id, status, message, ytProcessingJSON string,
	markCompleted bool,
) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	var completedAt sql.NullString
	if markCompleted {
		completedAt = nullString(nowStr)
	}

	return s.execGuardedJob(ctx, id, fmt.Sprintf("update job youtube processing %q", id), `
		UPDATE jobs
		SET status = ?,
			queue_position = NULL,
			message = ?,
			yt_processing_json = ?,
			updated_at = ?,
			completed_at = COALESCE(?, completed_at)
		WHERE id = ? AND status = ?
	`, status, message, nullString(ytProcessingJSON), nowStr, completedAt, id, JobStatusYouTubeProcessing)
}

func (s *Store) UpdateJobPlaylistResult(ctx context.Context, userID, id string, playlistAdded bool, playlistError string) (*Job, error) {
	nowStr := FormatTime(time.Now().UTC())
	if err := s.execExpectRow(ctx, fmt.Sprintf("update job playlist result %q", id), `
		UPDATE jobs
		SET playlist_added = ?,
			playlist_error = ?,
			updated_at = ?
		WHERE id = ? AND user_id = ?
	`, boolToInt(playlistAdded), playlistError, nowStr, id, userID); err != nil {
		return nil, err
	}
	return s.GetJobForUser(ctx, userID, id)
}

func (s *Store) ListJobsWithAvailableMP4(ctx context.Context, userID string) ([]Job, error) {
	jobs, err := queryJobsList(ctx, s.db,
		`SELECT `+jobSelectCols+` FROM jobs WHERE user_id = ? AND mp4_state = ? ORDER BY created_at ASC`,
		userID, ArtifactStateAvailable,
	)
	if err != nil {
		return nil, fmt.Errorf("list jobs with available mp4: %w", err)
	}
	return jobs, nil
}

func (s *Store) MarkJobMP4Swept(ctx context.Context, id string, now time.Time) (*Job, error) {
	nowStr := FormatTime(now.UTC())
	return s.execGuardedJob(ctx, id, fmt.Sprintf("mark job %q mp4 swept", id), `
		UPDATE jobs
		SET mp4_state = ?,
			mp4_deleted_at = ?,
			updated_at = ?
		WHERE id = ?
			AND mp4_state = ?
			AND status NOT IN (?, ?, ?, ?, ?, ?)
	`,
		ArtifactStateDeleted,
		nowStr,
		nowStr,
		id,
		ArtifactStateAvailable,
		JobStatusWaitingSvila,
		JobStatusQueued,
		JobStatusResolving,
		JobStatusDownloading,
		JobStatusAssembling,
		JobStatusUploading,
	)
}
