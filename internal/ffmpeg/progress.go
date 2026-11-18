package ffmpeg

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

type Progress struct {
	Status           string   `json:"status,omitempty"`
	Detail           string   `json:"detail,omitempty"`
	Percent          float64  `json:"percent"`
	ProcessedSeconds float64  `json:"processedSeconds"`
	DurationSeconds  float64  `json:"durationSeconds"`
	OutputBytes      int64    `json:"outputBytes"`
	BytesPerSecond   float64  `json:"bytesPerSecond"`
	ElapsedSeconds   float64  `json:"elapsedSeconds"`
	RemainingSeconds *float64 `json:"remainingSeconds,omitempty"`
	SpeedMultiplier  float64  `json:"speedMultiplier"`
	FPS              float64  `json:"fps,omitempty"`
	Bitrate          string   `json:"bitrate,omitempty"`
}

func BuildProgressSnapshot(fields map[string]string, durationSec, elapsedSec float64) Progress {
	processedSec := parseProcessedSeconds(fields)
	if processedSec < 0 {
		processedSec = 0
	}

	speedStr := strings.TrimSpace(fields["speed"])
	speedStr = strings.TrimRight(speedStr, "xX")
	speedMultiplier, _ := strconv.ParseFloat(strings.TrimSpace(speedStr), 64)
	if speedMultiplier < 0 || math.IsNaN(speedMultiplier) || math.IsInf(speedMultiplier, 0) {
		speedMultiplier = 0
	}

	outputBytes, _ := strconv.ParseInt(strings.TrimSpace(fields["total_size"]), 10, 64)
	if outputBytes < 0 {
		outputBytes = 0
	}

	fps, _ := strconv.ParseFloat(strings.TrimSpace(fields["fps"]), 64)
	if fps < 0 || math.IsNaN(fps) || math.IsInf(fps, 0) {
		fps = 0
	}

	bitrate := strings.TrimSpace(fields["bitrate"])
	if bitrate == "" || strings.EqualFold(bitrate, "N/A") {
		bitrate = ""
	}

	isEnd := strings.TrimSpace(fields["progress"]) == "end"

	var percent float64
	if durationSec > 0 {
		if isEnd {
			percent = 100
		} else {
			percent = math.Min(99.9, math.Round((processedSec/durationSec)*1000)/10)
		}
	} else if isEnd {
		percent = 100
	}

	clampedProcessed := processedSec
	if durationSec > 0 && clampedProcessed > durationSec {
		clampedProcessed = durationSec
	}

	var bytesPerSec float64
	if elapsedSec > 0 {
		bytesPerSec = float64(outputBytes) / elapsedSec
	}

	var remainingPtr *float64
	if speedMultiplier > 0 && durationSec > processedSec {
		rem := (durationSec - processedSec) / speedMultiplier
		remainingPtr = &rem
	}

	status := "assembling"
	detail := "Copying downloaded audio and video into the final MP4…"
	if isEnd {
		status = "finalizing"
		detail = "Media copied. Writing the final MP4 index…"
	}

	return Progress{
		Status:           status,
		Detail:           detail,
		Percent:          percent,
		ProcessedSeconds: clampedProcessed,
		DurationSeconds:  durationSec,
		OutputBytes:      outputBytes,
		BytesPerSecond:   bytesPerSec,
		ElapsedSeconds:   elapsedSec,
		RemainingSeconds: remainingPtr,
		SpeedMultiplier:  speedMultiplier,
		FPS:              fps,
		Bitrate:          bitrate,
	}
}

func ParseProgressStream(r io.Reader, durationSec float64, startedAt time.Time, nowFn func() time.Time, onProgress func(Progress)) error {
	if nowFn == nil {
		nowFn = time.Now
	}

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 16*1024), 1024*1024)

	fields := make(map[string]string, 16)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		sep := strings.IndexByte(line, '=')
		if sep <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:sep])
		val := strings.TrimSpace(line[sep+1:])
		fields[key] = val

		if key == "progress" {
			if onProgress != nil {
				elapsed := nowFn().Sub(startedAt).Seconds()
				if elapsed < 0.001 {
					elapsed = 0.001
				}
				onProgress(BuildProgressSnapshot(fields, durationSec, elapsed))
			}
			clear(fields)
		}
	}
	return scanner.Err()
}

func parseProcessedSeconds(fields map[string]string) float64 {
	// FFmpeg's -progress out_time_ms key reports microseconds despite its name.
	for _, key := range []string{"out_time_us", "out_time_ms"} {
		if raw := strings.TrimSpace(fields[key]); raw != "" && !strings.EqualFold(raw, "N/A") {
			if us, err := strconv.ParseFloat(raw, 64); err == nil {
				if us < 0 {
					return 0
				}
				return us / 1_000_000.0
			}
		}
	}
	if rawTime := strings.TrimSpace(fields["out_time"]); rawTime != "" && !strings.EqualFold(rawTime, "N/A") {
		if sec, ok := parseClockDuration(rawTime); ok {
			return sec
		}
	}
	return 0
}

func parseClockDuration(s string) (float64, bool) {
	if strings.HasPrefix(s, "-") {
		return 0, true
	}
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, errH := strconv.ParseFloat(parts[0], 64)
	mins, errM := strconv.ParseFloat(parts[1], 64)
	secs, errS := strconv.ParseFloat(parts[2], 64)
	if errH != nil || errM != nil || errS != nil {
		return 0, false
	}
	total := hours*3600 + mins*60 + secs
	if total < 0 || math.IsNaN(total) || math.IsInf(total, 0) {
		return 0, false
	}
	return total, true
}

func formatEstimatedBitrate(outputBytes int64, durationSec float64) string {
	if durationSec <= 0 || outputBytes <= 0 {
		return ""
	}
	kbps := int(math.Round(float64(outputBytes) * 8 / durationSec / 1000))
	return fmt.Sprintf("%dkbits/s", kbps)
}
