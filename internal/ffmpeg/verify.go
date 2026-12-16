package ffmpeg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const durationToleranceFraction = 0.1
const durationToleranceSeconds = 2.0

type probeOutput struct {
	Streams []struct {
		CodecType string `json:"codec_type"`
	} `json:"streams"`
	Format struct {
		Duration string `json:"duration"`
	} `json:"format"`
}

func VerifyMP4File(ctx context.Context, path string, expectedDurationSeconds float64) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffprobe",
		"-v", "error",
		"-show_entries", "format=duration:stream=codec_type",
		"-of", "json",
		path,
	)
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("run ffprobe: %w", err)
	}

	return validateProbeOutput(out, expectedDurationSeconds)
}

func validateProbeOutput(out []byte, expectedDurationSeconds float64) error {
	var probe probeOutput
	if err := json.Unmarshal(out, &probe); err != nil {
		return fmt.Errorf("parse ffprobe output: %w", err)
	}
	hasVideo := false
	for _, stream := range probe.Streams {
		if stream.CodecType == "video" {
			hasVideo = true
			break
		}
	}
	if !hasVideo {
		return errors.New("MP4 has no video stream")
	}

	duration, err := strconv.ParseFloat(strings.TrimSpace(probe.Format.Duration), 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 {
		return errors.New("MP4 has no valid duration")
	}
	if expectedDurationSeconds > 0 {
		tolerance := math.Max(durationToleranceSeconds, expectedDurationSeconds*durationToleranceFraction)
		if math.Abs(duration-expectedDurationSeconds) > tolerance {
			return fmt.Errorf("MP4 duration %.3fs differs from expected %.3fs by more than %.3fs",
				duration, expectedDurationSeconds, tolerance)
		}
	}
	return nil
}
