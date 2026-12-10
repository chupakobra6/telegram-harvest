package transcribe

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
)

var errReportSpeechWindowLoop = errors.New("speech window returned an extreme repetition loop")

const (
	reportSpeechWindowSeconds    = 28.0
	reportSpeechWindowMaxGap     = 3.0
	reportSpeechWindowPadSeconds = 0.25
)

// Find an extreme loop in the native transcript, not in an artificial
// concatenation of the segments that happen to pass the speech gate.
func reportNativeLoopSpan(decoded whisperResponse, offset, duration float64, settings WhisperAdaptiveDescriptor) (vadSpeechSegment, bool, error) {
	loop := analyzeWhisperRepetition(decoded.Text, settings)
	if !loop.Extreme {
		return vadSpeechSegment{}, false, nil
	}
	if !timedResponseTextMatches(decoded) {
		return vadSpeechSegment{}, false, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
	}
	first, last, seen := -1, -1, 0
	lastToken := loop.StartToken + loop.SpanTokens - 1
	for i, segment := range decoded.Segments {
		seen += len(tokenizeWhisperText(segment.Text))
		if first < 0 && seen > loop.StartToken {
			first = i
		}
		if seen > lastToken {
			last = i
			break
		}
	}
	if first < 0 || last <= first {
		return vadSpeechSegment{}, false, nil
	}
	start := offset + *decoded.Segments[first].Start
	end := offset + math.Min(*decoded.Segments[last].End, math.Min(decoded.Duration, duration))
	return vadSpeechSegment{start, end}, true, nil
}

func timedResponseTextMatches(decoded whisperResponse) bool {
	var joined strings.Builder
	for _, line := range decoded.Segments {
		joined.WriteString(line.Text)
		joined.WriteByte(' ')
	}
	return strings.Join(strings.Fields(joined.String()), " ") == strings.Join(strings.Fields(decoded.Text), " ")
}

// A near-loop can alternate between two short phrases with an occasional
// extra word, so the exact-cycle detector never sees a sufficiently long
// cycle. Only use this as a retry signal when the repeated segments lack
// acoustic support; ordinary repeated speech stays on the native path.
func reportUnsupportedTailRun(decoded whisperResponse, sourceSpeech []vadSpeechSegment, offset, duration, lastDetectedSpeechEnd float64, settings WhisperAdaptiveDescriptor) (int, vadSpeechSegment, bool) {
	end := math.Min(duration, math.Max(boundedTerminalSegmentEnd(decoded), lastDetectedSpeechEnd+1))
	startLimit := end - reportSpeechWindowSeconds
	for first, segment := range decoded.Segments {
		if *segment.Start < startLimit {
			continue
		}
		counts := make(map[string]int, 2)
		tokens, repetitions := 0, 0
		lastEnd := *segment.Start
		for _, next := range decoded.Segments[first:] {
			span := vadSpeechSegment{offset + *next.Start, offset + math.Min(*next.End, end)}
			length := span.end - span.start
			supported, _ := speechOverlap(span, sourceSpeech)
			if *next.Start-lastEnd > maxTranscriptSilenceSeconds || reportSpeechSupported(length, supported) {
				break
			}
			normalized := normalizeWhisperHallucination(next.Text)
			words := countReportLexicalUnits(normalized)
			if words == 0 || words > settings.RepetitionMinSpanTokens/settings.RepetitionMinRepeats {
				break
			}
			// A repeated interjection can gain or lose an occurrence in
			// successive copies. This key is never used to change text.
			phrase := strings.Join(slices.Compact(strings.Fields(normalized)), " ")
			counts[phrase]++
			if len(counts) > 2 {
				break
			}
			tokens += words
			repetitions = max(repetitions, counts[phrase])
			if repetitions >= settings.RepetitionMinRepeats && tokens >= settings.RepetitionMinSpanTokens {
				start := *segment.Start
				if first > 0 {
					start = math.Max(start, *decoded.Segments[first-1].End)
				}
				return first, vadSpeechSegment{start, end}, start < end
			}
			lastEnd = *next.End
		}
	}
	return 0, vadSpeechSegment{}, false
}

func (r *WhisperServerRunner) retryReportTailRunLocked(ctx context.Context, wavPath, language string, decoded whisperResponse, first int, window vadSpeechSegment, settings WhisperAdaptiveDescriptor) (whisperResponse, error) {
	if !timedResponseTextMatches(decoded) {
		return whisperResponse{}, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
	}
	reply, start, err := r.decodeReportSpeechWindowLocked(ctx, wavPath, language, window, settings)
	if err != nil {
		return whisperResponse{}, fmt.Errorf("report repetition tail retry at %.3f..%.3fs: %w", window.start, window.end, err)
	}
	decoded.Segments = decoded.Segments[:first]
	for _, segment := range reply.Segments {
		lineStart := start + *segment.Start
		lineEnd := start + math.Min(*segment.End, reply.Duration)
		segment.Start, segment.End = &lineStart, &lineEnd
		decoded.Segments = append(decoded.Segments, segment)
	}
	var transcript strings.Builder
	for _, segment := range decoded.Segments {
		transcript.WriteString(strings.TrimSpace(segment.Text))
		transcript.WriteByte('\n')
	}
	decoded.Text = strings.TrimSpace(transcript.String())
	return decoded, nil
}

// A single pass of sorted, disjoint audio ranges: short VAD islands may share
// a clip, long islands are split, and clipping/padding never duplicates PCM.
func planReportSpeechWindows(source []vadSpeechSegment, start, end float64) []vadSpeechSegment {
	const maxCore = reportSpeechWindowSeconds - 2*reportSpeechWindowPadSeconds
	var cores []vadSpeechSegment
	for _, speech := range source {
		speech.start = math.Max(speech.start, start)
		speech.end = math.Min(speech.end, end)
		for speech.start < speech.end {
			last := len(cores) - 1
			if last >= 0 && speech.start-cores[last].end <= reportSpeechWindowMaxGap &&
				speech.end-cores[last].start <= maxCore {
				cores[last].end = speech.end
				break
			}
			cut := math.Min(speech.end, speech.start+maxCore)
			cores = append(cores, vadSpeechSegment{speech.start, cut})
			speech.start = cut
		}
	}
	windows := make([]vadSpeechSegment, len(cores))
	for i, core := range cores {
		lo := math.Max(start, core.start-reportSpeechWindowPadSeconds)
		hi := math.Min(end, core.end+reportSpeechWindowPadSeconds)
		if i > 0 {
			lo = math.Max(lo, (cores[i-1].end+core.start)/2)
		}
		if i+1 < len(cores) {
			hi = math.Min(hi, (core.end+cores[i+1].start)/2)
		}
		windows[i] = vadSpeechSegment{lo, hi}
	}
	return windows
}

func (r *WhisperServerRunner) retryReportSpeechWindowsLocked(ctx context.Context, wavPath, language string, source []vadSpeechSegment, offset, duration float64, settings WhisperAdaptiveDescriptor) (whisperResponse, int, error) {
	windows := planReportSpeechWindows(source, offset, offset+duration)
	combined := whisperResponse{Duration: duration}
	var transcript strings.Builder
	attempts := 0
	decode := func(window vadSpeechSegment) error {
		attempts++
		reply, start, err := r.decodeReportSpeechWindowLocked(ctx, wavPath, language,
			vadSpeechSegment{window.start - offset, window.end - offset}, settings)
		if err != nil {
			return fmt.Errorf("report speech retry at %.3f..%.3fs: %w", window.start, window.end, err)
		}
		if len(reply.Segments) == 0 {
			return nil
		}
		for _, segment := range reply.Segments {
			absoluteStart := start + *segment.Start
			absoluteEnd := start + math.Min(*segment.End, reply.Duration)
			segment.Start, segment.End = &absoluteStart, &absoluteEnd
			combined.Segments = append(combined.Segments, segment)
		}
		transcript.WriteString(strings.TrimSpace(reply.Text))
		transcript.WriteByte('\n')
		return nil
	}
	for _, window := range windows {
		err := decode(window)
		if !errors.Is(err, errReportSpeechWindowLoop) {
			if err != nil {
				return whisperResponse{}, 0, err
			}
			continue
		}
		// Isolate a looping recognition once. Never stitch its repeated
		// text into the result or spread retries to healthy windows.
		firstMS := math.Ceil((window.start - offset) * 1000)
		lastMS := math.Floor((window.end - offset) * 1000)
		if lastMS-firstMS < 2 {
			continue
		}
		middle := offset + math.Floor((firstMS+lastMS)/2)/1000
		for _, half := range [2]vadSpeechSegment{{window.start, middle}, {middle, window.end}} {
			if err := decode(half); err != nil && !errors.Is(err, errReportSpeechWindowLoop) {
				return whisperResponse{}, 0, err
			}
			// A repeated half remains a gap; the final report measures
			// coverage against the original VAD intervals, including it.
		}
	}
	combined.Text = strings.TrimSpace(transcript.String())
	if len(combined.Segments) == 0 {
		return whisperResponse{}, 0, fmt.Errorf("speech window retry did not return usable text")
	}
	return combined, attempts, nil
}

func (r *WhisperServerRunner) decodeReportSpeechWindowLocked(ctx context.Context, wavPath, language string, window vadSpeechSegment, settings WhisperAdaptiveDescriptor) (whisperResponse, float64, error) {
	clip, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-report-window-*.wav")
	if err != nil {
		return whisperResponse{}, 0, err
	}
	defer cleanup()
	// Round inward, preserving disjoint physical ranges at crop boundaries.
	start := math.Ceil(window.start*1000) / 1000
	end := math.Floor(window.end*1000) / 1000
	if start < 0 || end <= start {
		return whisperResponse{}, 0, fmt.Errorf("invalid speech window bounds")
	}
	if err := extractASRWAVRange(ctx, r.opts, wavPath, clip, start, end-start); err != nil {
		return whisperResponse{}, 0, err
	}
	actual := wavPCM16MonoDuration(fileSize(clip))
	if actual <= 0 || math.Abs(actual-(end-start)) > speechScanDurationToleranceSeconds {
		return whisperResponse{}, 0, fmt.Errorf("speech window WAV duration does not match its range")
	}
	reply, err := r.inferRequestLocked(ctx, clip, whisperRequestOptions{Language: language, SegmentTimestamps: true})
	if err != nil {
		return whisperResponse{}, 0, err
	}
	if reply.Duration <= 0 || math.Abs(reply.Duration-actual) > speechScanDurationToleranceSeconds {
		return whisperResponse{}, 0, fmt.Errorf("speech window response duration does not match its WAV")
	}
	if strings.TrimSpace(reply.Text) == "" && len(reply.Segments) == 0 {
		return reply, start, nil
	}
	gap, err := validateTimestampedLongFormResponse(reply, actual, actual, settings.TrailingCoverageToleranceSeconds)
	if err != nil && gap <= settings.TrailingCoverageToleranceSeconds {
		return whisperResponse{}, 0, err
	}
	if !timedResponseTextMatches(reply) {
		return whisperResponse{}, 0, fmt.Errorf("speech window text does not match timestamped segments")
	}
	if analyzeWhisperRepetition(reply.Text, settings).Extreme {
		return whisperResponse{}, 0, errReportSpeechWindowLoop
	}
	// Do not extend local evidence into the next window, even if FFmpeg's
	// WAV comment or the backend duration rounded past the requested range.
	reply.Duration = math.Min(reply.Duration, end-start)
	return reply, start, nil
}
