package transcribe

import (
	"context"
	"math"
	"path/filepath"
	"strings"
)

const (
	localCoveragePaddingSeconds  = 0.25
	localCoverageMaxClipSeconds  = 30
	localCoverageMaxTotalSeconds = 90
	localCoverageMaxClipCount    = 12
)

type localCoverageBudget struct {
	clips   int
	seconds float64
}

type localCoverageCrop struct {
	start  float64
	end    float64
	speech []vadSpeechSegment
}

// Independently localize all the same words on physical speech-only crops.
// The original sentence is not edited, and failures keep its original error.
// Crops do not intersect neighbouring speech or recurse into another retry.
func (r *WhisperServerRunner) localizeSpeechLocked(ctx context.Context, wavPath, language string, sourceSpeech []vadSpeechSegment, wavOffset float64, span, available vadSpeechSegment, text string, budget *localCoverageBudget) []vadSpeechSegment {
	crops := planLocalCoverageCrops(span, available, sourceSpeech)
	if len(crops) == 0 || budget.clips+len(crops) > localCoverageMaxClipCount {
		return nil
	}
	for _, crop := range crops {
		budget.seconds += crop.end - crop.start
	}
	if budget.seconds > localCoverageMaxTotalSeconds {
		return nil
	}
	budget.clips += len(crops)
	var timed []vadSpeechSegment
	var lines []string
	for _, crop := range crops {
		clipText, clipTimed := r.verifyLocalCoverageCropLocked(ctx, wavPath, language, wavOffset, crop)
		if len(clipTimed) == 0 {
			return nil
		}
		lines = append(lines, clipText)
		timed = append(timed, clipTimed...)
	}
	if normalizeLocalCoverageText(strings.Join(lines, " ")) != normalizeLocalCoverageText(text) {
		return nil
	}
	return timed
}

// Do not discard symbols or punctuation: they can change numbers, names and
// operators (for example -10, C++, and x/y). Only casing and spacing may vary.
func normalizeLocalCoverageText(text string) string {
	return strings.Join(strings.Fields(strings.ToLower(text)), " ")
}

// A slightly late or early native boundary may cut the same utterance.
// Borrow padding only from adjacent time that other segments don't claim.
func localCoverageBounds(segments []whisperSegment, index int, span vadSpeechSegment, offset, duration float64) vadSpeechSegment {
	start := math.Max(offset, span.start-localCoveragePaddingSeconds)
	end := math.Min(offset+duration, span.end+localCoveragePaddingSeconds)
	if index > 0 {
		if previousEnd := segments[index-1].End; previousEnd != nil {
			start = math.Min(span.start, math.Max(start, offset+*previousEnd))
		} else {
			start = span.start
		}
	}
	if index+1 < len(segments) {
		if nextStart := segments[index+1].Start; nextStart != nil {
			end = math.Max(span.end, math.Min(end, offset+*nextStart))
		} else {
			end = span.end
		}
	}
	return vadSpeechSegment{start: start, end: end}
}

func planLocalCoverageCrops(span, available vadSpeechSegment, sourceSpeech []vadSpeechSegment) []localCoverageCrop {
	first := 0
	for first < len(sourceSpeech) && sourceSpeech[first].end <= span.start {
		first++
	}
	stop := first
	for stop < len(sourceSpeech) && sourceSpeech[stop].start < span.end {
		stop++
	}
	// Select only speech intersecting the original native span. Expanded
	// padding must neither include a new utterance nor cut an intersecting one.
	if first > 0 {
		available.start = math.Max(available.start, sourceSpeech[first-1].end)
	}
	if stop < len(sourceSpeech) {
		available.end = math.Min(available.end, sourceSpeech[stop].start)
	}
	// The small margin only permits timestamp and range rounding differences.
	if first == stop || sourceSpeech[first].start < available.start-speechScanDurationToleranceSeconds ||
		sourceSpeech[stop-1].end > available.end+speechScanDurationToleranceSeconds {
		return nil
	}
	var crops []localCoverageCrop
	for begin := first; begin < stop; {
		end := begin + 1
		for end < stop && sourceSpeech[end].start-sourceSpeech[end-1].end <= maxTranscriptSilenceSeconds {
			end++
		}
		startTime := math.Max(available.start, sourceSpeech[begin].start-localCoveragePaddingSeconds)
		endTime := math.Min(available.end, sourceSpeech[end-1].end+localCoveragePaddingSeconds)
		if endTime <= startTime || endTime-startTime > localCoverageMaxClipSeconds {
			return nil
		}
		crops = append(crops, localCoverageCrop{start: startTime, end: endTime, speech: sourceSpeech[begin:end]})
		begin = end
	}
	if len(crops) == 1 && crops[0].start == span.start && crops[0].end == span.end {
		return nil
	}
	return crops
}

func (r *WhisperServerRunner) verifyLocalCoverageCropLocked(ctx context.Context, wavPath, language string, wavOffset float64, crop localCoverageCrop) (string, []vadSpeechSegment) {
	clip, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-coverage-retry-*.wav")
	if err != nil {
		return "", nil
	}
	defer cleanup()
	// FFmpeg addresses milliseconds. Round toward the crop so we don't read
	// beyond the available bounds after mapping into the trimmed WAV.
	start := math.Ceil((crop.start-wavOffset)*1000) / 1000
	end := math.Floor((crop.end-wavOffset)*1000) / 1000
	if start < 0 || start >= end {
		return "", nil
	}
	if err := extractASRWAVRange(ctx, r.opts, wavPath, clip, start, end-start); err != nil {
		return "", nil
	}
	duration := wavPCM16MonoDuration(fileSize(clip))
	if duration <= 0 || math.Abs(duration-(end-start)) > speechScanDurationToleranceSeconds {
		return "", nil
	}
	retry, err := r.inferRequestLocked(ctx, clip, whisperRequestOptions{Language: language, SegmentTimestamps: true})
	if err != nil || math.Abs(retry.Duration-duration) > speechScanDurationToleranceSeconds {
		return "", nil
	}
	sourceOffset := wavOffset + start
	lastSpeech := crop.speech[len(crop.speech)-1].end - sourceOffset
	settings := r.opts.WhisperAdaptive.normalized()
	if _, err := validateTimestampedLongFormResponse(retry, duration, lastSpeech, settings.TrailingCoverageToleranceSeconds); err != nil {
		return "", nil
	}
	text, timed, removed, err := verifyTimedTranscript(retry, retry.Text, crop.speech, sourceOffset, math.Min(duration, end-start))
	if err != nil || len(removed) != 0 || validateFullSpeechCoverage(crop.speech, timed) != nil {
		return "", nil
	}
	return text, timed
}
