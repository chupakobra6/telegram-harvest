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
	reportSubtitleTailMaxSeconds = 150.0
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
	return strings.Join(strings.Fields(joinReportSegmentText(decoded.Segments)), " ") == strings.Join(strings.Fields(decoded.Text), " ")
}

func joinReportSegmentText(segments []whisperSegment) string {
	var joined strings.Builder
	for _, line := range segments {
		joined.WriteString(strings.TrimSpace(line.Text))
		joined.WriteByte('\n')
	}
	return strings.TrimSpace(joined.String())
}

// A run of standalone subtitle credits can reach the last timestamp without
// transcribing any of the detected speech, and short credits do not always
// meet the general token-loop threshold. Never replay a silent credit run.
func reportSubtitleTailRun(decoded whisperResponse, sourceSpeech []vadSpeechSegment, offset, duration float64) (int, vadSpeechSegment, bool) {
	first := len(decoded.Segments)
	for first > 0 && wholeSubtitleCredits.MatchString(normalizeWhisperHallucination(decoded.Segments[first-1].Text)) {
		first--
	}
	if len(decoded.Segments)-first < 2 {
		return 0, vadSpeechSegment{}, false
	}
	end := offset + duration
	for first < len(decoded.Segments) && offset+*decoded.Segments[first].Start < end-reportSubtitleTailMaxSeconds {
		first++
	}
	if len(decoded.Segments)-first < 2 {
		return 0, vadSpeechSegment{}, false
	}
	start := *decoded.Segments[first].Start
	if first > 0 {
		start = math.Max(start, *decoded.Segments[first-1].End)
	}
	span := vadSpeechSegment{offset + start, end}
	supported, _ := speechOverlap(span, sourceSpeech)
	return first, span, supported > 0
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

type decodedReportWindow struct {
	response whisperResponse
	start    float64 // relative to the trimmed WAV
}

type reportWindowDecoder func(vadSpeechSegment, string) (decodedReportWindow, error)

func (r *WhisperServerRunner) retryReportSpeechWindowsLocked(ctx context.Context, wavPath, language string, source []vadSpeechSegment, offset, duration float64, settings WhisperAdaptiveDescriptor, replay *speechReportReplay, prefix []whisperSegment) (whisperResponse, int, error) {
	start, end := offset, offset+duration
	if replay.subtitleTail {
		start, end = replay.span.start, replay.span.end
	}
	windows := planReportSpeechWindows(source, start, end)
	combined := whisperResponse{Duration: duration, Segments: append([]whisperSegment(nil), prefix...)}
	var transcript strings.Builder
	if len(prefix) > 0 {
		transcript.WriteString(joinReportSegmentText(prefix))
		transcript.WriteByte('\n')
	}
	attempts := 0
	var rescueBudget localCoverageBudget
	decode := func(window vadSpeechSegment, lang string) (decodedReportWindow, error) {
		attempts++
		reply, start, err := r.decodeReportSpeechWindowLocked(ctx, wavPath, lang,
			vadSpeechSegment{window.start - offset, window.end - offset}, settings)
		if err != nil {
			return decodedReportWindow{}, fmt.Errorf("report speech retry at %.3f..%.3fs: %w", window.start, window.end, err)
		}
		return decodedReportWindow{response: reply, start: start}, nil
	}
	for _, window := range windows {
		chosen, note, err := chooseReportSpeechWindow(window, source, offset, language, settings, replay.span, &rescueBudget, decode)
		if err != nil {
			return whisperResponse{}, 0, err
		}
		if note != "" {
			replay.provenance = append(replay.provenance, coverageReportEvent{span: window, note: note})
		}
		for _, clip := range chosen {
			for _, segment := range clip.response.Segments {
				start := clip.start + *segment.Start
				end := clip.start + math.Min(*segment.End, clip.response.Duration)
				segment.Start, segment.End = &start, &end
				combined.Segments = append(combined.Segments, segment)
			}
			transcript.WriteString(strings.TrimSpace(clip.response.Text))
			transcript.WriteByte('\n')
		}
	}
	combined.Text = strings.TrimSpace(transcript.String())
	if len(combined.Segments) == len(prefix) {
		return whisperResponse{}, 0, fmt.Errorf("speech window retry did not return usable text")
	}
	return combined, attempts, nil
}

func chooseReportSpeechWindow(window vadSpeechSegment, source []vadSpeechSegment, offset float64, language string, settings WhisperAdaptiveDescriptor, loop vadSpeechSegment, budget *localCoverageBudget, decode reportWindowDecoder) ([]decodedReportWindow, string, error) {
	initial, err := decode(window, language)
	if errors.Is(err, errReportSpeechWindowLoop) {
		parts, err := splitReportSpeechWindow(window, offset, language, decode)
		return parts, "", err
	}
	if err != nil {
		return nil, "", err
	}
	chosen := []decodedReportWindow{initial}
	if window.start < loop.start || window.end > loop.end ||
		originalSpeechLanguageLabel(language) == "" || languageCode(initial.response.Language) != language {
		return chosen, "", nil
	}
	covered, detected := reportWindowSpeechCoverage(initial.response, source, offset+initial.start, window, settings)
	duration := window.end - window.start
	if covered >= detected*minDetectedSpeechCoveredFraction || !reserveReportWindowRetry(budget, 1, duration) {
		return chosen, "", nil
	}

	// A failed forced-language decode of a window does not justify changing
	// the language of the call. Try the original language just here, then
	// split the window once if that did not restore usable coverage.
	auto, err := decode(window, "auto")
	if err != nil && !errors.Is(err, errReportSpeechWindowLoop) {
		return nil, "", err
	}
	if err == nil {
		if auto.response.Task != "transcribe" {
			return nil, "", fmt.Errorf("speech window did not confirm original-language transcription")
		}
		autoCovered, _ := reportWindowSpeechCoverage(auto.response, source, offset+auto.start, window, settings)
		if native := originalSpeechLanguageLabel(auto.response.Language); native != "" && autoCovered > covered && autoCovered >= detected*minDetectedSpeechCoveredFraction {
			note := "Первый повтор не покрыл обнаруженную речь. Фрагмент распознан с автоопределением исходного языка, без перевода (" + native + ")."
			return []decodedReportWindow{auto}, note, nil
		}
	}

	if !reserveReportWindowRetry(budget, 2, duration) {
		return chosen, "", nil
	}
	parts, err := splitReportSpeechWindow(window, offset, language, decode)
	if err != nil {
		return nil, "", err
	}
	var splitCovered float64
	for _, part := range parts {
		partCovered, _ := reportWindowSpeechCoverage(part.response, source, offset+part.start, window, settings)
		splitCovered += partCovered
	}
	if splitCovered > covered {
		note := "Первый повтор не покрыл обнаруженную речь. Фрагмент повторно распознан двумя частями."
		return parts, note, nil
	}
	return chosen, "", nil
}

func reserveReportWindowRetry(budget *localCoverageBudget, clips int, duration float64) bool {
	// Allow one auto decode and one disjoint split per deficient window.
	// Count both routes, including attempts whose results are discarded.
	if budget.clips+clips > localCoverageMaxClipCount || budget.seconds+duration > 2*localCoverageMaxTotalSeconds {
		return false
	}
	budget.clips += clips
	budget.seconds += duration
	return true
}

func splitReportSpeechWindow(window vadSpeechSegment, offset float64, language string, decode reportWindowDecoder) ([]decodedReportWindow, error) {
	firstMS := math.Ceil((window.start - offset) * 1000)
	lastMS := math.Floor((window.end - offset) * 1000)
	if lastMS-firstMS < 2 {
		return nil, nil
	}
	middle := offset + math.Floor((firstMS+lastMS)/2)/1000
	var parts []decodedReportWindow
	for _, half := range [2]vadSpeechSegment{{window.start, middle}, {middle, window.end}} {
		part, err := decode(half, language)
		if errors.Is(err, errReportSpeechWindowLoop) {
			continue
		}
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}
	return parts, nil
}

func originalSpeechLanguageLabel(language string) string {
	switch languageCode(language) {
	case "en":
		return "английский"
	case "ru":
		return "русский"
	default:
		return ""
	}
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
