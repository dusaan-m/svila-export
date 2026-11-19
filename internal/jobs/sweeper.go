package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dusaan-m/svila-export/internal/db"
)

func (m *Manager) sweeperLoop(ctx context.Context) {
	if _, err := m.SweepRetention(ctx); err != nil && ctx.Err() == nil {
		m.logger.Warn("startup MP4 retention sweep failed", "err", err)
	}

	ticker := time.NewTicker(m.sweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := m.SweepRetention(ctx); err != nil && ctx.Err() == nil {
				m.logger.Warn("periodic MP4 retention sweep failed", "err", err)
			}
		}
	}
}

func (m *Manager) SweepRetention(ctx context.Context) (SweepResult, error) {
	var result SweepResult

	allSettings, err := m.store.ListAllUserSettings(ctx)
	if err != nil {
		return result, err
	}

	now := m.now()
	for _, st := range allSettings {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}

		mode := strings.TrimSpace(st.MP4RetentionMode)
		switch mode {
		case "after_upload":
		case "days":
			if st.MP4RetentionDays < 1 {
				continue
			}
		default:
			continue
		}

		jobsList, err := m.store.ListJobsWithAvailableMP4(ctx, st.UserID)
		if err != nil {
			result.Errors++
			m.logger.Warn("list available MP4 jobs for retention sweep failed", "user_id", st.UserID, "err", err)
			continue
		}

		for _, j := range jobsList {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			if !isJobEligibleForRetentionSweep(j, st, now) {
				continue
			}

			updated, freed, sweepErr := m.sweepJobMP4(ctx, j)
			if sweepErr != nil {
				result.Errors++
				m.logger.Warn("sweep MP4 failed", "job_id", j.ID, "err", sweepErr)
				continue
			}
			result.SweptJobs++
			result.FreedBytes += freed
			if updated != nil {
				m.emitCardUpdate(updated)
			}
		}
	}

	return result, nil
}

func isJobEligibleForRetentionSweep(j db.Job, st db.UserSettings, now time.Time) bool {
	if j.MP4State != db.ArtifactStateAvailable {
		return false
	}
	if j.IsRunningTransfer() || j.Status == db.JobStatusQueued {
		return false
	}

	switch strings.TrimSpace(st.MP4RetentionMode) {
	case "after_upload":
		// Download-only jobs and ready jobs without an accepted YouTube upload are never deleted by after_upload.
		if !j.UploadEnabled || strings.TrimSpace(j.YouTubeVideoID) == "" {
			return false
		}
		return j.Status == db.JobStatusYouTubeProcessing || j.Status == db.JobStatusCompleted
	case "days":
		if st.MP4RetentionDays < 1 || j.Status != db.JobStatusCompleted || j.CompletedAt == nil {
			return false
		}
		cutoff := time.Duration(st.MP4RetentionDays) * 24 * time.Hour
		return now.Sub(*j.CompletedAt) >= cutoff
	default:
		return false
	}
}

func (m *Manager) sweepJobMP4(ctx context.Context, job db.Job) (*db.Job, int64, error) {
	jobDir, err := SafeJobDir(m.jobsDir, job.ID)
	if err != nil {
		return nil, 0, err
	}
	mp4Path := filepath.Join(jobDir, "match.mp4")

	var freed int64
	if info, statErr := os.Stat(mp4Path); statErr == nil && info.Mode().IsRegular() {
		freed = info.Size()
	}

	if err := os.Remove(mp4Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}

	updated, err := m.store.MarkJobMP4Swept(ctx, job.ID, m.now())
	if err != nil {
		return nil, freed, err
	}
	return updated, freed, nil
}
