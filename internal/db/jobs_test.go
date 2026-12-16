package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

func openTestDBWithUsers(t *testing.T) (*Store, *User, *User) {
	t.Helper()
	ctx := context.Background()
	store, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open memory db: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	owner, err := store.CreateUser(ctx, "owner", "hash-1", true)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	other, err := store.CreateUser(ctx, "other", "hash-2", false)
	if err != nil {
		t.Fatalf("CreateUser other: %v", err)
	}
	return store, owner, other
}

func TestCreateJobCheckedDuplicatesAndFIFOQueue(t *testing.T) {
	ctx := context.Background()
	store, owner, other := openTestDBWithUsers(t)

	j1, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid00001",
		SvilaVideoID:  "vid00001",
		Title:         "Match 1",
		PrivacyStatus: "private",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked j1: %v", err)
	}
	if j1.Status != JobStatusQueued || j1.QueuePosition == nil || *j1.QueuePosition != 1 {
		t.Fatalf("expected queued #1, got status=%s pos=%v", j1.Status, j1.QueuePosition)
	}

	j2, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid00002",
		SvilaVideoID:  "vid00002",
		Title:         "Match 2",
		PrivacyStatus: "unlisted",
		UploadEnabled: false,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked j2: %v", err)
	}
	if j2.QueuePosition == nil || *j2.QueuePosition != 2 {
		t.Fatalf("expected queued #2, got pos=%v", j2.QueuePosition)
	}

	// Hard active duplicate even with force=true
	_, err = store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vid00001",
		SvilaVideoID: "vid00001",
	}, true)
	var dupErr *DuplicateJobError
	if !errors.As(err, &dupErr) || !dupErr.Active || dupErr.Existing.ID != j1.ID {
		t.Fatalf("expected active DuplicateJobError for vid00001, got %v", err)
	}

	// Other user is isolated and can submit the same video ID independently.
	otherJob, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       other.ID,
		SourceURL:    "https://app.svila.ai/videos/vid00001",
		SvilaVideoID: "vid00001",
	}, false)
	if err != nil {
		t.Fatalf("expected isolated duplicate check for other user, got %v", err)
	}
	if _, err := store.GetJobForUser(ctx, owner.ID, otherJob.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-user GetJobForUser, got %v", err)
	}
	// Remove other user's job so owner's FIFO claim assertions stay crisp.
	if _, err := store.DeleteJob(ctx, other.ID, otherJob.ID); err != nil {
		t.Fatalf("DeleteJob otherJob: %v", err)
	}

	// Claim first FIFO job -> j1 claimed, j2 shifts to queue_position = 1.
	claimed1, err := store.ClaimNextQueuedJob(ctx, func(j Job) (string, string) {
		return JobStatusResolving, "Resolving…"
	})
	if err != nil {
		t.Fatalf("ClaimNextQueuedJob 1: %v", err)
	}
	if claimed1.ID != j1.ID || claimed1.Status != JobStatusResolving || claimed1.QueuePosition != nil {
		t.Fatalf("unexpected claimed1: %+v", claimed1)
	}

	j2After, err := store.GetJob(ctx, j2.ID)
	if err != nil {
		t.Fatalf("GetJob j2: %v", err)
	}
	if j2After.QueuePosition == nil || *j2After.QueuePosition != 1 {
		t.Fatalf("expected j2 shifted to queue_position=1, got %v", j2After.QueuePosition)
	}

	// Complete j1 -> soft duplicate blocked without force, allowed with force=true.
	if _, err := store.UpdateJobStage(ctx, j1.ID, JobStatusCompleted, "Done", "{}", true); err != nil {
		t.Fatalf("UpdateJobStage completed: %v", err)
	}
	_, err = store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vid00001",
		SvilaVideoID: "vid00001",
	}, false)
	var softDup *DuplicateJobError
	if !errors.As(err, &softDup) || softDup.Active || softDup.Existing.ID != j1.ID {
		t.Fatalf("expected soft DuplicateJobError, got %v", err)
	}

	j3Forced, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vid00001",
		SvilaVideoID: "vid00001",
		Title:        "Forced duplicate",
	}, true)
	if err != nil {
		t.Fatalf("CreateJobChecked force=true: %v", err)
	}
	if j3Forced.QueuePosition == nil || *j3Forced.QueuePosition != 2 {
		t.Fatalf("expected forced job at #2, got %v", j3Forced.QueuePosition)
	}
}

func TestMetadataEditCancelRequeueMP4DeleteAndDeleteGuards(t *testing.T) {
	ctx := context.Background()
	store, owner, other := openTestDBWithUsers(t)

	j1, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid00011",
		SvilaVideoID:  "vid00011",
		Title:         "Initial",
		PrivacyStatus: "private",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked j1: %v", err)
	}
	j2, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid00012",
		SvilaVideoID:  "vid00012",
		Title:         "Second",
		PrivacyStatus: "private",
		UploadEnabled: true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked j2: %v", err)
	}

	// Pre-upload edit succeeds while queued.
	edited, err := store.UpdateJobMetadata(ctx, owner.ID, j1.ID, "Edited Title", "Desc", "unlisted", "PL123")
	if err != nil {
		t.Fatalf("UpdateJobMetadata queued: %v", err)
	}
	if edited.Title != "Edited Title" || edited.PrivacyStatus != "unlisted" || edited.TargetPlaylistID != "PL123" {
		t.Fatalf("unexpected edited job: %+v", edited)
	}
	if _, err := store.UpdateJobMetadata(ctx, other.ID, j1.ID, "Hack", "", "private", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-user edit, got %v", err)
	}

	// Cancel queued j1 -> j2 becomes #1.
	cancelled, err := store.CancelQueuedJob(ctx, owner.ID, j1.ID, "Cancelled in test")
	if err != nil {
		t.Fatalf("CancelQueuedJob: %v", err)
	}
	if cancelled.Status != JobStatusCancelled || cancelled.QueuePosition != nil {
		t.Fatalf("unexpected cancelled job: %+v", cancelled)
	}
	j2Now, _ := store.GetJob(ctx, j2.ID)
	if j2Now.QueuePosition == nil || *j2Now.QueuePosition != 1 {
		t.Fatalf("expected j2 at #1 after cancelling j1, got %v", j2Now.QueuePosition)
	}

	// Requeue cancelled j1 -> placed at back of FIFO queue (#2 behind j2).
	requeued, err := store.RequeueJob(ctx, owner.ID, j1.ID, RequeueJobOptions{
		AllowedStatuses: []string{JobStatusFailed, JobStatusCancelled, JobStatusReady},
		ClearMissing:    true,
		Message:         "Requeued",
	})
	if err != nil {
		t.Fatalf("RequeueJob: %v", err)
	}
	if requeued.Status != JobStatusQueued || requeued.QueuePosition == nil || *requeued.QueuePosition != 2 {
		t.Fatalf("expected requeued job at #2, got status=%s pos=%v", requeued.Status, requeued.QueuePosition)
	}

	// Claim j2 -> running transfer cannot be deleted or MP4-deleted.
	if _, err := store.ClaimNextQueuedJob(ctx, func(j Job) (string, string) {
		return JobStatusDownloading, "Downloading"
	}); err != nil {
		t.Fatalf("ClaimNextQueuedJob j2: %v", err)
	}
	if _, err := store.DeleteJob(ctx, owner.ID, j2.ID); !errors.Is(err, ErrInvalidJobState) {
		t.Fatalf("expected ErrInvalidJobState deleting running job, got %v", err)
	}
	if _, err := store.MarkJobMP4Deleted(ctx, owner.ID, j2.ID, time.Now().UTC()); !errors.Is(err, ErrInvalidJobState) {
		t.Fatalf("expected ErrInvalidJobState deleting MP4 on running job, got %v", err)
	}

	// Move j2 to uploading -> metadata edits are blocked.
	if _, err := store.UpdateJobStage(ctx, j2.ID, JobStatusUploading, "Uploading", "{}", false); err != nil {
		t.Fatalf("UpdateJobStage uploading: %v", err)
	}
	if _, err := store.UpdateJobMetadata(ctx, owner.ID, j2.ID, "Too Late", "", "private", ""); !errors.Is(err, ErrInvalidJobState) {
		t.Fatalf("expected ErrInvalidJobState editing uploading job, got %v", err)
	}

	// Move j2 to ready with available MP4 -> editable again, and MarkJobMP4Deleted transitions ready -> cancelled while preserving row.
	if _, err := store.UpdateJobAssemblyComplete(ctx, j2.ID, 4096, "{}"); err != nil {
		t.Fatalf("UpdateJobAssemblyComplete: %v", err)
	}
	if _, err := store.UpdateJobStage(ctx, j2.ID, JobStatusReady, "Ready", "{}", false); err != nil {
		t.Fatalf("UpdateJobStage ready: %v", err)
	}
	if _, err := store.UpdateJobMetadata(ctx, owner.ID, j2.ID, "Ready Edit", "", "public", ""); err != nil {
		t.Fatalf("UpdateJobMetadata ready: %v", err)
	}

	afterMP4Del, err := store.MarkJobMP4Deleted(ctx, owner.ID, j2.ID, time.Now().UTC())
	if err != nil {
		t.Fatalf("MarkJobMP4Deleted: %v", err)
	}
	if afterMP4Del.MP4State != ArtifactStateDeleted || afterMP4Del.Status != JobStatusCancelled || afterMP4Del.MP4DeletedAt == nil {
		t.Fatalf("unexpected state after MarkJobMP4Deleted: %+v", afterMP4Del)
	}

	// Cancelled j2 can now be deleted cleanly.
	deleted, err := store.DeleteJob(ctx, owner.ID, j2.ID)
	if err != nil || deleted.ID != j2.ID {
		t.Fatalf("DeleteJob j2 failed: deleted=%+v err=%v", deleted, err)
	}
	if _, err := store.GetJob(ctx, j2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DeleteJob, got %v", err)
	}
}

func TestRecoverInProgressJobs(t *testing.T) {
	ctx := context.Background()
	store, owner, _ := openTestDBWithUsers(t)

	insertAtStatus := func(vid, status, mp4State string) *Job {
		t.Helper()
		j, err := store.CreateJobChecked(ctx, CreateJobParams{
			UserID:        owner.ID,
			SourceURL:     "https://app.svila.ai/videos/" + vid,
			SvilaVideoID:  vid,
			Title:         vid,
			PrivacyStatus: "private",
			UploadEnabled: true,
		}, true)
		if err != nil {
			t.Fatalf("CreateJobChecked %s: %v", vid, err)
		}
		if status != JobStatusQueued {
			if _, err := store.UpdateJobStage(ctx, j.ID, status, "in "+status, "{}", false); err != nil {
				t.Fatalf("UpdateJobStage %s: %v", vid, err)
			}
		}
		if mp4State == ArtifactStateAvailable {
			if _, err := store.UpdateJobAssemblyComplete(ctx, j.ID, 12345, "{}"); err != nil {
				t.Fatalf("UpdateJobAssemblyComplete %s: %v", vid, err)
			}
		}
		out, _ := store.GetJob(ctx, j.ID)
		return out
	}

	jResolving := insertAtStatus("vid_res01", JobStatusResolving, ArtifactStatePending)
	jAssembling := insertAtStatus("vid_asm01", JobStatusAssembling, ArtifactStatePending)
	jQueued := insertAtStatus("vid_que01", JobStatusQueued, ArtifactStatePending)
	jUploadingWithMP4 := insertAtStatus("vid_upok1", JobStatusUploading, ArtifactStateAvailable)
	jUploadingNoMP4 := insertAtStatus("vid_upno1", JobStatusUploading, ArtifactStatePending)
	jYT := insertAtStatus("vid_yt001", JobStatusYouTubeProcessing, ArtifactStateAvailable)

	var cleanedPartial []string
	summary, err := store.RecoverInProgressJobs(
		ctx,
		func(job Job) (int64, bool) {
			if job.ID == jUploadingWithMP4.ID {
				if _, err := store.GetJob(ctx, job.ID); err != nil {
					t.Fatalf("verification callback should run outside recovery transaction: %v", err)
				}
				return 99999, true
			}
			return 0, false
		},
		func(jobID string) {
			cleanedPartial = append(cleanedPartial, jobID)
		},
	)
	if err != nil {
		t.Fatalf("RecoverInProgressJobs: %v", err)
	}

	if summary.RequeuedCount != 2 || summary.ReadyCount != 1 || summary.FailedCount != 1 || len(summary.ResumeYouTubeJobs) != 1 {
		t.Fatalf("unexpected recovery summary: %+v", summary)
	}
	if summary.ResumeYouTubeJobs[0].ID != jYT.ID {
		t.Fatalf("unexpected youtube resume job: %+v", summary.ResumeYouTubeJobs)
	}
	if !slices.Equal(cleanedPartial, []string{jAssembling.ID}) {
		t.Fatalf("expected partial MP4 cleanup for assembling job %s, got %v", jAssembling.ID, cleanedPartial)
	}

	gotRes, _ := store.GetJob(ctx, jResolving.ID)
	gotAsm, _ := store.GetJob(ctx, jAssembling.ID)
	gotQue, _ := store.GetJob(ctx, jQueued.ID)
	if gotRes.Status != JobStatusQueued || gotAsm.Status != JobStatusQueued {
		t.Fatalf("expected resolving/assembling reset to queued: res=%s asm=%s", gotRes.Status, gotAsm.Status)
	}
	if *gotRes.QueuePosition != 1 || *gotAsm.QueuePosition != 2 || *gotQue.QueuePosition != 3 {
		t.Fatalf("expected recovered jobs ahead of previously queued job: res=%v asm=%v que=%v",
			gotRes.QueuePosition, gotAsm.QueuePosition, gotQue.QueuePosition)
	}

	gotUpOK, _ := store.GetJob(ctx, jUploadingWithMP4.ID)
	if gotUpOK.Status != JobStatusReady || gotUpOK.OutputBytes == nil || *gotUpOK.OutputBytes != 99999 {
		t.Fatalf("expected uploading job with MP4 recovered to ready, got %+v", gotUpOK)
	}
	gotUpNo, _ := store.GetJob(ctx, jUploadingNoMP4.ID)
	if gotUpNo.Status != JobStatusFailed || gotUpNo.MP4State != ArtifactStateDeleted {
		t.Fatalf("expected uploading job without MP4 recovered to failed, got %+v", gotUpNo)
	}
}

func TestYouTubeJobLifecycleAndRetentionMethods(t *testing.T) {
	ctx := context.Background()
	store, owner, other := openTestDBWithUsers(t)

	job, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:           owner.ID,
		SourceURL:        "https://app.svila.ai/videos/vidyt1",
		SvilaVideoID:     "vidyt1",
		Title:            "Padel YT Test",
		PrivacyStatus:    "unlisted",
		TargetPlaylistID: "PL_TEST",
		UploadEnabled:    true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked: %v", err)
	}
	if _, err := store.UpdateJobAssemblyComplete(ctx, job.ID, 2048, "{}"); err != nil {
		t.Fatalf("UpdateJobAssemblyComplete: %v", err)
	}
	if _, err := store.UpdateJobStage(ctx, job.ID, JobStatusUploading, "Uploading", "{}", false); err != nil {
		t.Fatalf("UpdateJobStage uploading: %v", err)
	}

	uploaded, err := store.UpdateJobUploadComplete(
		ctx,
		job.ID,
		"yt_vid_123",
		"https://www.youtube.com/watch?v=yt_vid_123",
		false,
		"playlist not found",
		"Uploaded; playlist failed",
		`{"stage":"youtube_processing"}`,
		`{"processingStatus":"processing"}`,
	)
	if err != nil {
		t.Fatalf("UpdateJobUploadComplete: %v", err)
	}
	if uploaded.Status != JobStatusYouTubeProcessing || uploaded.YouTubeVideoID != "yt_vid_123" || uploaded.PlaylistAdded || uploaded.PlaylistError != "playlist not found" {
		t.Fatalf("unexpected uploaded job: %+v", uploaded)
	}

	// Retry playlist update scoped by user
	if _, err := store.UpdateJobPlaylistResult(ctx, other.ID, job.ID, true, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-user playlist result update, got %v", err)
	}
	plUpdated, err := store.UpdateJobPlaylistResult(ctx, owner.ID, job.ID, true, "")
	if err != nil {
		t.Fatalf("UpdateJobPlaylistResult: %v", err)
	}
	if !plUpdated.PlaylistAdded || plUpdated.PlaylistError != "" {
		t.Fatalf("expected playlist added and error cleared, got %+v", plUpdated)
	}

	// Processing update while in youtube_processing -> completed
	completed, err := store.UpdateJobYouTubeProcessing(
		ctx,
		job.ID,
		JobStatusCompleted,
		"Available on YouTube in HD.",
		`{"playable":true,"hdReady":true}`,
		true,
	)
	if err != nil {
		t.Fatalf("UpdateJobYouTubeProcessing completed: %v", err)
	}
	if completed.Status != JobStatusCompleted || completed.CompletedAt == nil {
		t.Fatalf("expected completed with completed_at set, got %+v", completed)
	}

	// Guard against clobbering once no longer in youtube_processing
	if _, err := store.UpdateJobYouTubeProcessing(ctx, job.ID, JobStatusCompleted, "stale", `{}`, true); !errors.Is(err, ErrInvalidJobState) {
		t.Fatalf("expected ErrInvalidJobState updating non-youtube_processing job, got %v", err)
	}

	// ListJobsWithAvailableMP4 & MarkJobMP4Swept
	avail, err := store.ListJobsWithAvailableMP4(ctx, owner.ID)
	if err != nil || len(avail) != 1 || avail[0].ID != job.ID {
		t.Fatalf("ListJobsWithAvailableMP4 got %+v, err=%v", avail, err)
	}
	sweepTime := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	swept, err := store.MarkJobMP4Swept(ctx, job.ID, sweepTime)
	if err != nil {
		t.Fatalf("MarkJobMP4Swept: %v", err)
	}
	if swept.MP4State != ArtifactStateDeleted || swept.MP4DeletedAt == nil || !swept.MP4DeletedAt.Equal(sweepTime) || swept.Status != JobStatusCompleted {
		t.Fatalf("unexpected swept job: %+v", swept)
	}

	// Verify ClearYouTube in RequeueJob clears youtube columns when retrying a failed job
	if _, err := store.UpdateJobStage(ctx, job.ID, JobStatusFailed, "failed", "{}", false); err != nil {
		t.Fatalf("UpdateJobStage failed: %v", err)
	}
	requeued, err := store.RequeueJob(ctx, owner.ID, job.ID, RequeueJobOptions{
		AllowedStatuses:  []string{JobStatusFailed},
		Message:          "Retry",
		ClearYouTube:     true,
		ClearCompletedAt: true,
	})
	if err != nil {
		t.Fatalf("RequeueJob ClearYouTube: %v", err)
	}
	if requeued.YouTubeVideoID != "" || requeued.YouTubeURL != "" || requeued.PlaylistAdded || requeued.PlaylistError != "" || requeued.YTProcessingJSON != "" || requeued.CompletedAt != nil {
		t.Fatalf("expected youtube fields cleared on requeue, got %+v", requeued)
	}
}

func TestListJobsByUserAndSvilaIDs(t *testing.T) {
	ctx := context.Background()
	store, owner, other := openTestDBWithUsers(t)

	empty, err := store.ListJobsByUserAndSvilaIDs(ctx, owner.ID, []string{"", "   "})
	if err != nil || len(empty) != 0 {
		t.Fatalf("expected empty slice for empty IDs, got %+v, err=%v", empty, err)
	}

	j1, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vidA00001",
		SvilaVideoID: "vidA00001",
		Title:        "Match A",
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked j1: %v", err)
	}
	if _, err := store.UpdateJobStage(ctx, j1.ID, JobStatusCompleted, "Done", "{}", true); err != nil {
		t.Fatalf("UpdateJobStage j1: %v", err)
	}
	j2, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vidA00001",
		SvilaVideoID: "vidA00001",
		Title:        "Match A2",
	}, true)
	if err != nil {
		t.Fatalf("CreateJobChecked j2: %v", err)
	}
	if _, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vidB00002",
		SvilaVideoID: "vidB00002",
		Title:        "Match B",
	}, false); err != nil {
		t.Fatalf("CreateJobChecked B: %v", err)
	}
	// Other user's job with same video ID must not leak.
	if _, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       other.ID,
		SourceURL:    "https://app.svila.ai/videos/vidA00001",
		SvilaVideoID: "vidA00001",
		Title:        "Other user",
	}, false); err != nil {
		t.Fatalf("CreateJobChecked other: %v", err)
	}

	found, err := store.ListJobsByUserAndSvilaIDs(ctx, owner.ID, []string{"vidA00001", "vidA00001", "vidMissing"})
	if err != nil {
		t.Fatalf("ListJobsByUserAndSvilaIDs: %v", err)
	}
	if len(found) != 2 {
		t.Fatalf("expected 2 jobs for owner vidA00001, got %d", len(found))
	}
	for _, j := range found {
		if j.UserID != owner.ID || j.SvilaVideoID != "vidA00001" {
			t.Fatalf("unexpected job returned: %+v", j)
		}
		if j.ID != j1.ID && j.ID != j2.ID {
			t.Fatalf("unexpected job ID %q", j.ID)
		}
	}
}

func TestListJobsByUserKeepsActiveJobsOutsideHistoryLimit(t *testing.T) {
	ctx := context.Background()
	store, owner, _ := openTestDBWithUsers(t)

	active, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/active-old",
		SvilaVideoID: "active-old",
		Title:        "Active job",
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked active: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE jobs SET created_at = ? WHERE id = ?`, FormatTime(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)), active.ID); err != nil {
		t.Fatalf("age active job: %v", err)
	}

	for i := 0; i < 101; i++ {
		videoID := fmt.Sprintf("history-%03d", i)
		history, err := store.CreateJobChecked(ctx, CreateJobParams{
			UserID:       owner.ID,
			SourceURL:    "https://app.svila.ai/videos/" + videoID,
			SvilaVideoID: videoID,
			Title:        videoID,
		}, false)
		if err != nil {
			t.Fatalf("CreateJobChecked history %d: %v", i, err)
		}
		if _, err := store.UpdateJobStage(ctx, history.ID, JobStatusCompleted, "Done", "{}", true); err != nil {
			t.Fatalf("UpdateJobStage history %d: %v", i, err)
		}
	}

	rows, err := store.ListJobsByUser(ctx, owner.ID, 100)
	if err != nil {
		t.Fatalf("ListJobsByUser: %v", err)
	}
	if len(rows) != 101 {
		t.Fatalf("expected active job plus 100 history jobs, got %d", len(rows))
	}

	foundActive := false
	historyCount := 0
	for _, row := range rows {
		if row.ID == active.ID {
			foundActive = true
		}
		if !row.IsActive() {
			historyCount++
			if row.SvilaVideoID == "history-000" {
				t.Fatal("expected oldest history job to be outside the history limit")
			}
		}
	}
	if !foundActive {
		t.Fatal("expected active job to be returned despite being older than 100 history jobs")
	}
	if historyCount != 100 {
		t.Fatalf("expected 100 history jobs, got %d", historyCount)
	}
}

func TestDismissedRecommendationsAndWaitingSvilaLifecycle(t *testing.T) {
	ctx := context.Background()
	store, owner, other := openTestDBWithUsers(t)

	// Dismissed recommendations are idempotent and user-isolated.
	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	if err := store.DismissRecommendation(ctx, owner.ID, "vid_rec_01", now); err != nil {
		t.Fatalf("DismissRecommendation: %v", err)
	}
	if err := store.DismissRecommendation(ctx, owner.ID, "vid_rec_01", now.Add(time.Minute)); err != nil {
		t.Fatalf("DismissRecommendation idempotent: %v", err)
	}
	if err := store.DismissRecommendation(ctx, other.ID, "vid_rec_02", now); err != nil {
		t.Fatalf("DismissRecommendation other: %v", err)
	}

	dismissed, err := store.ListDismissedRecommendations(ctx, owner.ID, []string{"vid_rec_01", "vid_rec_02", "vid_rec_03"})
	if err != nil {
		t.Fatalf("ListDismissedRecommendations: %v", err)
	}
	if !dismissed["vid_rec_01"] || dismissed["vid_rec_02"] || dismissed["vid_rec_03"] {
		t.Fatalf("unexpected dismissed map for owner: %+v", dismissed)
	}

	// WaitForSvila job starts in waiting_svila with nil queue position, is editable, and blocks duplicates.
	waiting, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:        owner.ID,
		SourceURL:     "https://app.svila.ai/videos/vid_wait_01",
		SvilaVideoID:  "vid_wait_01",
		PrivacyStatus: "private",
		UploadEnabled: true,
		WaitForSvila:  true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked WaitForSvila: %v", err)
	}
	if waiting.Status != JobStatusWaitingSvila || waiting.QueuePosition != nil || !waiting.IsActive() || !waiting.IsInFlightTransfer() || !waiting.IsEditable() || !waiting.IsCancellable() {
		t.Fatalf("unexpected waiting_svila job: %+v", waiting)
	}

	if _, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vid_wait_01",
		SvilaVideoID: "vid_wait_01",
	}, true); err == nil {
		t.Fatal("expected duplicate active conflict for waiting_svila job")
	}

	edited, err := store.UpdateJobMetadata(ctx, owner.ID, waiting.ID, "My Match", "Desc", "unlisted", "PL_1")
	if err != nil || edited.Title != "My Match" || edited.PrivacyStatus != "unlisted" {
		t.Fatalf("UpdateJobMetadata on waiting_svila failed: edited=%+v err=%v", edited, err)
	}

	// Recovery returns waiting_svila jobs without mutating their status.
	recov, err := store.RecoverInProgressJobs(ctx, nil, nil)
	if err != nil {
		t.Fatalf("RecoverInProgressJobs: %v", err)
	}
	if len(recov.ResumeWaitingSvilaJobs) != 1 || recov.ResumeWaitingSvilaJobs[0].ID != waiting.ID {
		t.Fatalf("expected waiting_svila job in recovery, got %+v", recov.ResumeWaitingSvilaJobs)
	}

	// TransitionWaitingSvilaToQueued preserves edited title and assigns queue position.
	dur := 3600.0
	queued, err := store.TransitionWaitingSvilaToQueued(
		ctx,
		waiting.ID,
		"https://cdn2.smartcourt.ai/club/2026-12-02/vid_wait_01/modified_playlist.m3u8",
		"2026-12-02",
		`{"clubName":"Padel Club"}`,
		&dur,
		func(cur string) string { return cur },
		"Ready!",
	)
	if err != nil {
		t.Fatalf("TransitionWaitingSvilaToQueued: %v", err)
	}
	if queued.Status != JobStatusQueued || queued.QueuePosition == nil || *queued.QueuePosition != 1 || queued.Title != "My Match" || queued.PlaylistURL == "" {
		t.Fatalf("unexpected transitioned job: %+v", queued)
	}

	// CancelWaitingSvilaJob cancels a waiting job cleanly.
	w2, err := store.CreateJobChecked(ctx, CreateJobParams{
		UserID:       owner.ID,
		SourceURL:    "https://app.svila.ai/videos/vid_wait_02",
		SvilaVideoID: "vid_wait_02",
		WaitForSvila: true,
	}, false)
	if err != nil {
		t.Fatalf("CreateJobChecked w2: %v", err)
	}
	cancelled, err := store.CancelWaitingSvilaJob(ctx, owner.ID, w2.ID, "Cancelled by user.")
	if err != nil || cancelled.Status != JobStatusCancelled {
		t.Fatalf("CancelWaitingSvilaJob failed: job=%+v err=%v", cancelled, err)
	}
}
