package youtube

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"google.golang.org/api/googleapi"
	yt "google.golang.org/api/youtube/v3"

	"github.com/dusaan-m/svila-export/internal/db"
	"github.com/dusaan-m/svila-export/internal/jobs"
)

// Playlist insertion failure does NOT fail the overall upload; PlaylistError is populated instead.
func (s *Service) Upload(
	ctx context.Context,
	job db.Job,
	_ db.UserSettings,
	mp4Path string,
	onProgress func(jobs.UploadMetrics),
) (*jobs.UploadResult, error) {
	info, err := os.Stat(mp4Path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return nil, jobs.ErrMP4NotAvailable
	}
	totalBytes := info.Size()

	title := strings.TrimSpace(job.Title)
	if title == "" {
		title = "Svila match " + job.SvilaVideoID
	}
	privacy := strings.TrimSpace(job.PrivacyStatus)
	if privacy == "" {
		privacy = "private"
	}

	if onProgress != nil {
		onProgress(jobs.UploadMetrics{
			Status:     "uploading",
			Detail:     "Starting resumable YouTube upload…",
			Percent:    0,
			TotalBytes: totalBytes,
		})
	}

	created, err := withYouTubeRetry(ctx, func(forceRefresh bool) (*yt.Video, error) {
		return s.uploadVideoOnce(ctx, job.UserID, title, job.Description, privacy, mp4Path, totalBytes, forceRefresh, onProgress)
	})
	if err != nil {
		return nil, err
	}

	if onProgress != nil {
		onProgress(jobs.UploadMetrics{
			Status:        "complete",
			Detail:        "Uploaded to YouTube.",
			Percent:       100,
			UploadedBytes: totalBytes,
			TotalBytes:    totalBytes,
		})
	}

	videoURL := "https://www.youtube.com/watch?v=" + created.Id
	result := &jobs.UploadResult{
		VideoID:  created.Id,
		VideoURL: videoURL,
	}

	if playlistID := strings.TrimSpace(job.TargetPlaylistID); playlistID != "" {
		if plErr := s.AddVideoToPlaylist(ctx, job.UserID, playlistID, created.Id); plErr != nil {
			result.PlaylistAdded = false
			result.PlaylistError = plErr.Error()
		} else {
			result.PlaylistAdded = true
		}
	}

	return result, nil
}

func (s *Service) uploadVideoOnce(
	ctx context.Context,
	userID string,
	title string,
	description string,
	privacy string,
	mp4Path string,
	totalBytes int64,
	forceRefresh bool,
	onProgress func(jobs.UploadMetrics),
) (*yt.Video, error) {
	svc, err := s.apiServiceForUser(ctx, userID, forceRefresh)
	if err != nil {
		return nil, err
	}

	f, err := os.Open(mp4Path)
	if err != nil {
		return nil, fmt.Errorf("open MP4 for upload: %w", err)
	}
	defer func() { _ = f.Close() }()

	video := &yt.Video{
		Snippet: &yt.VideoSnippet{
			Title:       title,
			Description: description,
			CategoryId:  CategoryIDSports,
		},
		Status: &yt.VideoStatus{
			PrivacyStatus:           privacy,
			SelfDeclaredMadeForKids: false,
			ForceSendFields:         []string{"SelfDeclaredMadeForKids"},
		},
	}

	startedAt := time.Now()
	call := svc.Videos.Insert([]string{"snippet", "status"}, video).
		Context(ctx).
		Media(f, googleapi.ContentType("video/mp4"), googleapi.ChunkSize(s.uploadChunkSize))

	if onProgress != nil {
		call = call.ProgressUpdater(func(current, total int64) {
			effectiveTotal := total
			if effectiveTotal <= 0 {
				effectiveTotal = totalBytes
			}
			elapsed := time.Since(startedAt).Seconds()
			var pct float64
			if effectiveTotal > 0 {
				pct = (float64(current) / float64(effectiveTotal)) * 100
				if pct > 100 {
					pct = 100
				}
			}
			var bps float64
			var remPtr *float64
			if elapsed > 0.05 && current > 0 {
				bps = float64(current) / elapsed
				if effectiveTotal > current && bps > 0 {
					rem := float64(effectiveTotal-current) / bps
					remPtr = &rem
				}
			}
			onProgress(jobs.UploadMetrics{
				Status:           "uploading",
				Detail:           fmt.Sprintf("Uploading to YouTube (%.0f%%)…", pct),
				Percent:          pct,
				UploadedBytes:    current,
				TotalBytes:       effectiveTotal,
				BytesPerSecond:   bps,
				ElapsedSeconds:   elapsed,
				RemainingSeconds: remPtr,
			})
		})
	}

	created, err := call.Do()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(created.Id) == "" {
		return nil, errors.New("YouTube upload succeeded without returning a video ID")
	}
	return created, nil
}

func (s *Service) AddVideoToPlaylist(ctx context.Context, userID, playlistID, videoID string) error {
	trimmedPlaylist := strings.TrimSpace(playlistID)
	trimmedVideo := strings.TrimSpace(videoID)
	if trimmedPlaylist == "" || trimmedVideo == "" {
		return errors.New("playlist ID and video ID are required")
	}

	_, err := withYouTubeRetry(ctx, func(forceRefresh bool) (struct{}, error) {
		return struct{}{}, s.insertPlaylistItemOnce(ctx, userID, trimmedPlaylist, trimmedVideo, forceRefresh)
	})
	return err
}

func (s *Service) insertPlaylistItemOnce(ctx context.Context, userID, playlistID, videoID string, forceRefresh bool) error {
	svc, err := s.apiServiceForUser(ctx, userID, forceRefresh)
	if err != nil {
		return err
	}
	_, err = svc.PlaylistItems.Insert([]string{"snippet"}, &yt.PlaylistItem{
		Snippet: &yt.PlaylistItemSnippet{
			PlaylistId: playlistID,
			ResourceId: &yt.ResourceId{
				Kind:    "youtube#video",
				VideoId: videoID,
			},
		},
	}).Context(ctx).Do()
	return err
}
