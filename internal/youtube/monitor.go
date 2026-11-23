package youtube

import (
	"context"
	"fmt"
	"strings"
	"time"

	yt "google.golang.org/api/youtube/v3"

	"github.com/dusaan-m/svila-export/internal/jobs"
)

func (s *Service) CheckVideoProcessing(ctx context.Context, userID, videoID string) (*jobs.YouTubeProcessing, error) {
	trimmedID := strings.TrimSpace(videoID)
	if trimmedID == "" {
		return nil, jobs.ErrYouTubeVideoNotFound
	}

	resp, err := withYouTubeRetry(ctx, func(forceRefresh bool) (*yt.VideoListResponse, error) {
		return s.listVideoDetailsOnce(ctx, userID, trimmedID, forceRefresh)
	})
	if err != nil {
		return nil, err
	}

	if len(resp.Items) == 0 {
		return nil, jobs.ErrYouTubeVideoNotFound
	}

	return parseYouTubeVideoProcessing(resp.Items[0], s.now()), nil
}

func (s *Service) listVideoDetailsOnce(ctx context.Context, userID, videoID string, forceRefresh bool) (*yt.VideoListResponse, error) {
	svc, err := s.apiServiceForUser(ctx, userID, forceRefresh)
	if err != nil {
		return nil, err
	}
	return svc.Videos.List([]string{"processingDetails", "contentDetails", "fileDetails", "status"}).
		Id(videoID).
		Context(ctx).
		Do()
}

func parseYouTubeVideoProcessing(item *yt.Video, checkedAt time.Time) *jobs.YouTubeProcessing {
	t := checkedAt.UTC()
	proc := &jobs.YouTubeProcessing{
		CheckedAt: &t,
	}

	if item.Status != nil {
		proc.UploadStatus = strings.ToLower(strings.TrimSpace(item.Status.UploadStatus))
		if r := strings.TrimSpace(item.Status.FailureReason); r != "" {
			proc.FailureReason = r
		} else if r := strings.TrimSpace(item.Status.RejectionReason); r != "" {
			proc.FailureReason = r
		}
	}

	if item.ContentDetails != nil {
		proc.Definition = strings.ToLower(strings.TrimSpace(item.ContentDetails.Definition))
	}

	if item.ProcessingDetails != nil {
		proc.ProcessingStatus = strings.ToLower(strings.TrimSpace(item.ProcessingDetails.ProcessingStatus))
		if proc.FailureReason == "" {
			proc.FailureReason = strings.TrimSpace(item.ProcessingDetails.ProcessingFailureReason)
		}
		if pp := item.ProcessingDetails.ProcessingProgress; pp != nil {
			proc.ProcessingPartsTotal = pp.PartsTotal
			proc.ProcessingPartsProcessed = pp.PartsProcessed
			proc.TimeLeftMs = pp.TimeLeftMs
		}
	}

	if item.FileDetails != nil && len(item.FileDetails.VideoStreams) > 0 {
		var maxHeight int64
		for _, stream := range item.FileDetails.VideoStreams {
			if stream != nil && stream.HeightPixels > maxHeight {
				maxHeight = stream.HeightPixels
			}
		}
		if maxHeight > 0 {
			proc.SourceQuality = formatSourceQuality(maxHeight)
		}
	}

	proc.HDReady = proc.Definition == "hd" &&
		(proc.ProcessingStatus == "succeeded" || proc.UploadStatus == "processed")
	proc.Playable = proc.HDReady ||
		proc.Definition == "sd" ||
		proc.Definition == "hd" ||
		proc.UploadStatus == "processed" ||
		proc.ProcessingStatus == "succeeded"

	return proc
}

func formatSourceQuality(height int64) string {
	switch {
	case height >= 2160:
		return "4K"
	case height >= 1440:
		return "1440p"
	case height >= 1080:
		return "1080p"
	case height >= 720:
		return "720p"
	default:
		return fmt.Sprintf("%dp", height)
	}
}
