package transcribe

import (
	"cmp"
	"context"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

// Recover only internal holes between already validated native segments.
// The original response remains authoritative unless a clip independently
// confirms new speech and the combined response still passes validation.
func (r *WhisperServerRunner) recoverLongFormGapsLocked(ctx context.Context, wavPath, language string, decoded whisperResponse, sourceSpeech []vadSpeechSegment, offset, duration, lastSpeechEnd float64, settings WhisperAdaptiveDescriptor) (whisperResponse, int, int, error) {
	boundedDuration := math.Min(duration, decoded.Duration)
	occupied, missing := longFormGapRanges(decoded.Segments, offset, boundedDuration)
	if len(missing) == 0 || !timedResponseTextMatches(decoded) {
		return decoded, 0, 0, ctx.Err()
	}
	// Do not let an insertion split an existing exact repetition cycle.
	if analyzeWhisperRepetition(decoded.Text, settings).Extreme {
		return decoded, 0, 0, ctx.Err()
	}
	if len(sourceSpeech) == 0 {
		var err error
		sourceSpeech, err = r.probeLongFormGaps(ctx, wavPath, offset, missing)
		if err != nil {
			return decoded, 0, 0, err
		}
	}
	added, windows, err := r.recoverSpeechGapsLocked(ctx, wavPath, language, sourceSpeech, missing, occupied, offset, boundedDuration, decoded.Segments, settings)
	if err != nil || len(added) == 0 {
		return decoded, windows, 0, err
	}
	combined := decoded
	combined.Segments = append(slices.Clone(decoded.Segments), added...)
	slices.SortStableFunc(combined.Segments, func(a, b whisperSegment) int { return cmp.Compare(*a.Start, *b.Start) })
	combined.Text = joinReportSegmentText(combined.Segments)
	if _, err := validateTimestampedLongFormResponse(combined, duration, lastSpeechEnd, settings.TrailingCoverageToleranceSeconds); err != nil ||
		analyzeWhisperRepetition(combined.Text, settings).Extreme {
		return decoded, windows, 0, ctx.Err()
	}
	if r.opts.RequireFullSpeechCoverage {
		// Insertion changes the available padding for neighboring segments.
		// If it is not sufficient on its own, leave the original response
		// for the unchanged strict gate, including its local alignment retry.
		_, timed, _, err := verifyTimedTranscript(combined, combined.Text, sourceSpeech, offset, duration)
		if err != nil || validateFullSpeechCoverage(sourceSpeech, timed) != nil {
			return decoded, windows, 0, ctx.Err()
		}
	}
	return combined, windows, len(added), ctx.Err()
}

func longFormGapRanges(segments []whisperSegment, offset, duration float64) (occupied, missing []vadSpeechSegment) {
	// Empty, punctuation-only, and sound annotations cannot turn leading or
	// trailing silence into an interior speech gap.
	first, last := 0, len(segments)-1
	for first <= last && !isLongFormGapAnchor(segments[first]) {
		first++
	}
	for last > first && !isLongFormGapAnchor(segments[last]) {
		last--
	}
	if first >= last {
		return nil, nil
	}
	for _, segment := range segments[first : last+1] {
		start := math.Min(*segment.Start, duration)
		end := math.Min(*segment.End, duration)
		span := vadSpeechSegment{offset + start, offset + end}
		if len(occupied) > 0 {
			previous := occupied[len(occupied)-1]
			if span.start-previous.end >= fullSpeechCoverageToleranceSeconds {
				missing = append(missing, vadSpeechSegment{previous.end, span.start})
			}
		}
		occupied = append(occupied, span)
	}
	return occupied, missing
}

func isLongFormGapAnchor(segment whisperSegment) bool {
	line := strings.TrimSpace(segment.Text)
	return *segment.End > *segment.Start && isMeaningfulTranscript(line, normalizeWhisperHallucination(line))
}

// Fixed-language long form normally runs only the leading and trailing VAD
// probes. Avoid adding a whole-file scan: check only bounded interior gaps.
func (r *WhisperServerRunner) probeLongFormGaps(ctx context.Context, wavPath string, offset float64, missing []vadSpeechSegment) ([]vadSpeechSegment, error) {
	candidates := slices.Clone(missing)
	slices.SortStableFunc(candidates, func(a, b vadSpeechSegment) int {
		return cmp.Compare(b.end-b.start, a.end-a.start)
	})
	var budget localCoverageBudget
	var sourceSpeech []vadSpeechSegment
	for _, gap := range candidates {
		width := gap.end - gap.start
		if budget.clips >= localCoverageMaxClipCount/2 {
			break
		}
		if width > reportSpeechWindowSeconds || budget.seconds+width > localCoverageMaxTotalSeconds/2 {
			continue
		}
		budget.clips++
		budget.seconds += width
		found, err := probeSpeechWindow(ctx, r.opts, wavPath, filepath.Dir(wavPath), gap.start-offset, width, ".asr-long-form-gap-probe-*.wav")
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			continue
		}
		for _, span := range found {
			// A gap-local VAD cannot tell whether its first or last frame
			// was part of a word already in a neighboring segment.
			if span.start > speechScanFinalFrameToleranceSeconds && span.end > span.start &&
				span.end < width-speechScanFinalFrameToleranceSeconds {
				sourceSpeech = append(sourceSpeech, vadSpeechSegment{gap.start + span.start, gap.start + span.end})
			}
		}
	}
	slices.SortStableFunc(sourceSpeech, func(a, b vadSpeechSegment) int { return cmp.Compare(a.start, b.start) })
	return sourceSpeech, ctx.Err()
}
