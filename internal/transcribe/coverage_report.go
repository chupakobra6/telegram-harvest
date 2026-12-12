package transcribe

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Timestamps alone can overstate coverage: e.g. a one-word segment
// returned for a full speech window. Two supported seconds per lexical unit
// is already generous; sparser segments do not count as evidence.
const reportMaxSecondsPerLexicalUnit = 2.0

type coverageReportEvent struct {
	span       vadSpeechSegment
	text       string
	note       string
	standalone bool
}

type speechReplayCause int

const (
	speechReplayNativeLoop speechReplayCause = iota
	speechReplayUnsupportedTail
	speechReplaySubtitleTail
	speechReplayLeadingBoilerplate
)

type speechReplayRegion struct {
	span  vadSpeechSegment
	cause speechReplayCause
}

type speechReportReplay struct {
	regions    []speechReplayRegion
	provenance []coverageReportEvent
}

func (replay *speechReportReplay) has(cause speechReplayCause) bool {
	if replay == nil {
		return false
	}
	return slices.ContainsFunc(replay.regions, func(region speechReplayRegion) bool { return region.cause == cause })
}

func repeatedLeadingBoilerplate(regions []speechReplayRegion, span vadSpeechSegment, line string) bool {
	for _, region := range regions {
		if region.cause == speechReplayLeadingBoilerplate && span.start < region.span.end && span.end > region.span.start {
			return isReportBoilerplateLine(line)
		}
	}
	return false
}

type speechCoverageReport struct {
	text            string
	removed         []string
	scripts         TranscriptScriptCounts
	groundedScripts TranscriptScriptCounts
}

type reportGapRecovery func(missing, occupied []vadSpeechSegment) ([]whisperSegment, error)

func annotateUnconfirmedSpeech(decoded whisperResponse, sourceSpeech []vadSpeechSegment, offset, duration float64, settings WhisperAdaptiveDescriptor, replay *speechReportReplay, recoverGaps reportGapRecovery) (speechCoverageReport, error) {
	remaining := strings.Join(strings.Fields(decoded.Text), " ")
	var events []coverageReportEvent
	var grounded []vadSpeechSegment
	var groundedText []string
	var removed []string
	var replayRegions []speechReplayRegion
	if replay != nil {
		replayRegions = replay.regions
	}
	terminal := terminalBoilerplateStart(decoded.Segments)
	firstSpeech := 0
	for index, segment := range decoded.Segments {
		line := strings.TrimSpace(segment.Text)
		flat := strings.Join(strings.Fields(line), " ")
		if flat == "" {
			continue
		}
		rest, found := strings.CutPrefix(remaining, flat)
		if !found || (rest != "" && rest[0] != ' ') || segment.Start == nil || segment.End == nil {
			return speechCoverageReport{}, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
		}
		remaining = strings.TrimPrefix(rest, " ")
		end := math.Min(*segment.End, math.Min(decoded.Duration, duration))
		span := vadSpeechSegment{start: offset + *segment.Start, end: offset + end}
		for firstSpeech < len(sourceSpeech) && sourceSpeech[firstSpeech].end <= span.start {
			firstSpeech++
		}
		supported, largestGap := speechOverlap(span, sourceSpeech[firstSpeech:])
		normalized := normalizeWhisperHallucination(line)
		if index >= terminal || wholeSubtitleCredits.MatchString(normalized) || repeatedLeadingBoilerplate(replayRegions, span, line) {
			removed = append(removed, line)
			if supported > 0 {
				events = append(events, coverageReportEvent{span: span, note: "Вместо речи распознана шаблонная фраза; текст не подтверждён."})
			}
			continue
		}
		if !isMeaningfulTranscript(line, normalized) {
			continue
		}
		var mixedTerminalBoilerplate bool
		if index == terminal-1 {
			_, boilerplate := stripWhisperTerminalHallucinations(line)
			mixedTerminalBoilerplate = len(boilerplate) != 0
		}
		originalLoop := analyzeWhisperRepetition(line, settings).Extreme
		clean := line
		var repeated []string
		if originalLoop {
			clean, repeated = collapseWhisperLongFormExactRepetitions(line, settings)
			if analyzeWhisperRepetition(clean, settings).Extreme {
				events = append(events, coverageReportEvent{span: span, note: "Распознавание зациклилось; текст не подтверждён."})
				continue
			}
		}
		event := coverageReportEvent{span: span, text: clean}
		spanDuration := span.end - span.start
		// Count only positively supported lexical text. Unsupported fragments
		// can still help a reader if some other speech grounds the transcript.
		if sparseReportSpeech(clean, supported) {
			event.note = "Обнаружена продолжительная речь, но распознано слишком мало слов для этого интервала."
		} else if !originalLoop && reportSpeechSupported(spanDuration, supported) {
			grounded = append(grounded, span)
			groundedText = append(groundedText, clean)
		} else {
			event.note = "По этим меткам речь не подтверждена; слова могут быть лишними или ошибочными."
		}
		if event.note == "" && (hasUnsupportedTranscriptPause(spanDuration, supported, largestGap) ||
			mixedTerminalBoilerplate || containsSubtitleCredit.MatchString(normalized) || len(repeated) > 0) {
			event.note = "Текст или его границы не удалось подтвердить; возможны пропуски или ошибки."
		}
		events = append(events, event)
	}
	if remaining != "" {
		return speechCoverageReport{}, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
	}
	if len(grounded) == 0 {
		return speechCoverageReport{}, fmt.Errorf("speech coverage could not be reported: no usable text supported by detected speech")
	}
	whole := vadSpeechSegment{offset, offset + duration}
	covered, detected := reportSpeechCoverage(sourceSpeech, grounded, whole)
	if detected == 0 || covered < detected*minDetectedSpeechCoveredFraction {
		return speechCoverageReport{}, fmt.Errorf("speech coverage could not be reported: text does not support at least half of detected speech (%.3fs covered of %.3fs detected)", covered, detected)
	}
	if replay == nil {
		if analyzeWhisperRepetition(strings.Join(groundedText, "\n"), settings).Extreme {
			return speechCoverageReport{}, fmt.Errorf("speech coverage could not be reported: detected speech is represented by a repetition loop")
		}
	} else {
		// Independently validated windows are not one contiguous decode: don't
		// fabricate a repetition by concatenating short phrases from separate clips.
		for _, region := range replay.regions {
			covered, detected := reportSpeechCoverage(sourceSpeech, grounded, region.span)
			if covered < detected*minDetectedSpeechCoveredFraction {
				return speechCoverageReport{}, fmt.Errorf("speech window retry did not ground enough detected speech in the original loop at %.3f..%.3fs (%.3fs covered of %.3fs detected)", region.span.start, region.span.end, covered, detected)
			}
			note := "Первичное распознавание зациклилось. Текст восстановлен независимыми фрагментами; оставшиеся пропуски отмечены отдельно."
			switch region.cause {
			case speechReplayLeadingBoilerplate:
				note = "В начале первичного ответа повторялись шаблонные фразы вместо обнаруженной речи. Текст восстановлен независимыми фрагментами; оставшиеся пропуски отмечены отдельно."
			case speechReplaySubtitleTail:
				note = "В конце первичного ответа повторялись шаблонные титры. Хвост распознан независимыми фрагментами; оставшиеся пропуски отмечены отдельно."
			case speechReplayUnsupportedTail:
				note = "В первичном ответе были неподтверждённые повторы. Хвост распознан отдельно; обнаруженная речь без подтверждённого текста отмечена ниже."
			case speechReplayNativeLoop:
				if detected == 0 {
					note = "Первичное распознавание зациклилось в интервале без обнаруженной речи; этот текст исключён."
				}
			}
			events = append(events, coverageReportEvent{span: region.span, note: note})
		}
		events = append(events, replay.provenance...)
	}

	missingRanges := unconfirmedSpeechRanges(sourceSpeech, grounded)
	if recoverGaps != nil && len(missingRanges) > 0 {
		var occupied []vadSpeechSegment
		for _, event := range events {
			if event.text != "" && event.span.start < event.span.end {
				occupied = append(occupied, event.span)
			}
		}
		recovered, err := recoverGaps(missingRanges, occupied)
		if err != nil {
			return speechCoverageReport{}, err
		}
		for _, segment := range recovered {
			span := vadSpeechSegment{offset + *segment.Start, offset + *segment.End}
			events = append(events, coverageReportEvent{span: span, text: segment.Text, standalone: true})
			grounded = append(grounded, span)
			groundedText = append(groundedText, segment.Text)
		}
		if len(recovered) > 0 {
			slices.SortFunc(grounded, func(a, b vadSpeechSegment) int { return cmp.Compare(a.start, b.start) })
			missingRanges = unconfirmedSpeechRanges(sourceSpeech, grounded)
		}
	}
	for _, missing := range missingRanges {
		events = append(events, coverageReportEvent{span: missing, note: "Обнаружена речь, но для этого интервала нет подтверждённого текста."})
	}
	slices.SortStableFunc(events, func(a, b coverageReportEvent) int { return cmp.Compare(a.span.start, b.span.start) })
	// Whisper may repeat a line as zero-duration echoes at the same onset.
	// Retain the timed line and all diagnostics, even for discarded echoes.
	seenAtStart := make(map[string]int)
	for i := range events {
		event := &events[i]
		if i == 0 || event.span.start != events[i-1].span.start {
			clear(seenAtStart)
		}
		if event.text == "" {
			continue
		}
		if previous, ok := seenAtStart[event.text]; ok {
			if event.span.start == event.span.end {
				event.text = ""
				continue
			}
			if events[previous].span.start == events[previous].span.end {
				events[previous].text = ""
			}
		}
		seenAtStart[event.text] = i
	}
	report := speechCoverageReport{text: formatCoverageReport(events), removed: removed}
	for _, event := range events {
		report.scripts.addText(event.text)
	}
	for _, line := range groundedText {
		report.groundedScripts.addText(line)
	}
	return report, nil
}

func reportSpeechSupported(duration, supported float64) bool {
	return supported > 0 && supported >= math.Min(0.25, duration/2)
}

func sparseReportSpeech(text string, supported float64) bool {
	return supported > reportMaxSecondsPerLexicalUnit*float64(countReportLexicalUnits(text))
}

// Compare independent decodes using their acoustically supported text.
// Mixed subtitle credits are also excluded when choosing a replacement.
func reportWindowSpeechCoverage(decoded whisperResponse, sourceSpeech []vadSpeechSegment, offset float64, window vadSpeechSegment, settings WhisperAdaptiveDescriptor, regions []speechReplayRegion) (float64, float64) {
	var grounded []vadSpeechSegment
	terminal := terminalBoilerplateStart(decoded.Segments)
	for _, line := range decoded.Segments[:terminal] {
		text := strings.TrimSpace(line.Text)
		normalized := normalizeWhisperHallucination(text)
		span := vadSpeechSegment{offset + *line.Start, offset + math.Min(*line.End, decoded.Duration)}
		if !isMeaningfulTranscript(text, normalized) || containsSubtitleCredit.MatchString(normalized) ||
			repeatedLeadingBoilerplate(regions, span, text) || analyzeWhisperRepetition(text, settings).Extreme {
			continue
		}
		supported, _ := speechOverlap(span, sourceSpeech)
		if reportSpeechSupported(span.end-span.start, supported) && !sparseReportSpeech(text, supported) {
			grounded = append(grounded, span)
		}
	}
	return reportSpeechCoverage(sourceSpeech, grounded, window)
}

func countReportLexicalUnits(text string) int {
	count := 0
	inWord := false
	for _, current := range text {
		switch {
		case unicode.In(current, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul):
			// These scripts often encode a phrase without spaces.
			count++
			inWord = false
		case unicode.IsLetter(current) || unicode.IsNumber(current):
			if !inWord {
				count++
				inWord = true
			}
		case !unicode.IsMark(current):
			inWord = false
		}
	}
	return count
}

func reportSpeechCoverage(sourceSpeech, timed []vadSpeechSegment, region vadSpeechSegment) (covered, detected float64) {
	first := 0
	for _, speech := range sourceSpeech {
		speech.start = math.Max(speech.start, region.start)
		speech.end = math.Min(speech.end, region.end)
		if speech.start >= speech.end {
			continue
		}
		for first < len(timed) && timed[first].end <= speech.start {
			first++
		}
		duration, _ := speechOverlap(speech, timed[first:])
		covered += duration
		detected += speech.end - speech.start
	}
	return covered, detected
}

func unconfirmedSpeechRanges(sourceSpeech, timed []vadSpeechSegment) []vadSpeechSegment {
	var missing []vadSpeechSegment
	first := 0
	for _, speech := range sourceSpeech {
		for first < len(timed) && timed[first].end <= speech.start {
			first++
		}
		covered, _ := speechOverlap(speech, timed[first:])
		if detectedSpeechCoverageError(speech, covered) == nil {
			continue
		}
		// Keep the existing per-VAD acceptance threshold, but only report the
		// parts of a failing interval not already supported by timed words.
		cursor := speech.start
		for _, segment := range timed[first:] {
			if segment.start >= speech.end {
				break
			}
			if cursor < segment.start {
				missing = append(missing, vadSpeechSegment{cursor, segment.start})
			}
			cursor = math.Max(cursor, segment.end)
			if cursor >= speech.end {
				break
			}
		}
		if cursor < speech.end {
			missing = append(missing, vadSpeechSegment{cursor, speech.end})
		}
	}
	return missing
}

func formatCoverageReport(events []coverageReportEvent) string {
	var report strings.Builder
	report.WriteString("Расшифровка: покрытие речи не подтверждено. Для непроверенных мест указаны время и причина.\n")
	var paragraph []string
	var start, end float64
	flush := func() {
		if len(paragraph) == 0 {
			return
		}
		fmt.Fprintf(&report, "\n[%s] %s\n", coverageReportTime(start), strings.Join(paragraph, " "))
		paragraph = paragraph[:0]
	}
	for _, event := range events {
		if event.note != "" {
			flush()
			fmt.Fprintf(&report, "\n[%s–%s] %s\n", coverageReportTime(event.span.start), coverageReportTime(event.span.end), event.note)
			if event.text != "" {
				report.WriteString(event.text + "\n")
			}
			continue
		}
		if event.text == "" {
			continue
		}
		if event.standalone {
			flush()
			fmt.Fprintf(&report, "\n[%s] %s\n", coverageReportTime(event.span.start), event.text)
			continue
		}
		if len(paragraph) >= 5 || event.span.start-end > 2 || event.span.end-start > 30 {
			flush()
		}
		if len(paragraph) == 0 {
			start = event.span.start
		}
		paragraph = append(paragraph, event.text)
		end = event.span.end
	}
	flush()
	return report.String()
}

func coverageReportTime(seconds float64) string {
	ms := int64(math.Round(seconds * float64(time.Second/time.Millisecond)))
	return fmt.Sprintf("%02d:%02d:%02d.%03d", ms/3600000, ms/60000%60, ms/1000%60, ms%1000)
}
