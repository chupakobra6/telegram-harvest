package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chupakobra6/telegram-harvest/internal/stages"
)

const whisperReadyTimeout = 2 * time.Minute
const whisperProcessStopGrace = 2 * time.Second
const whisperTerminalHallucinationProfile = "terminal-exact-v1"

const (
	adaptiveRouteShortMedia     = "short-media"
	adaptiveRouteShortLoop      = "short-repetition-recovery"
	adaptiveRouteDuration       = "duration-threshold"
	adaptiveRouteLeadingSilence = "leading-silence-threshold"
	adaptiveRouteNoSpeech       = "no-speech"
	adaptiveRoutePolicyDisabled = "adaptive-disabled"
	adaptiveRouteFullCoverage   = "full-speech-coverage-required"
	adaptiveStrategyNoSpeech    = "no-speech"
)

// WhisperServerRunner owns one long-lived whisper-server process. The model is
// loaded exactly once per activated worker and inference remains serialized.
type WhisperServerRunner struct {
	opts Options

	mu        sync.Mutex
	cmd       *exec.Cmd
	baseURL   string
	stderr    *synchronizedBuffer
	stdout    *synchronizedBuffer
	waitDone  chan error
	client    *http.Client
	closed    bool
	processID atomic.Int64
}

type whisperResponse struct {
	Task                  string           `json:"task,omitempty"`
	Text                  string           `json:"text"`
	Error                 string           `json:"error"`
	Language              string           `json:"language,omitempty"`
	Duration              float64          `json:"duration,omitempty"`
	Segments              []whisperSegment `json:"segments,omitempty"`
	isolatedTailRecovered bool
}

type whisperSegment struct {
	Text                  string        `json:"text,omitempty"`
	Start                 *float64      `json:"start,omitempty"`
	End                   *float64      `json:"end,omitempty"`
	AverageLogProbability float64       `json:"avg_logprob"`
	NoSpeechProbability   float64       `json:"no_speech_prob"`
	Words                 []whisperWord `json:"words,omitempty"`
}

type whisperWord struct {
	Word  string   `json:"word"`
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
}

type whisperRequestOptions struct {
	SegmentTimestamps  bool
	Language           string
	InitialPrompt      string
	CarryInitialPrompt bool
	DetectLanguage     bool
	TokenTimestamps    bool
}

func (r *WhisperServerRunner) Run(ctx context.Context, inputPath string, outputPath string) (string, error) {
	result, err := r.RunDetailed(ctx, inputPath, outputPath)
	if err != nil {
		return "", err
	}
	return result.Text, nil
}

func (r *WhisperServerRunner) RunDetailed(ctx context.Context, inputPath string, outputPath string) (Result, error) {
	start := time.Now()
	if strings.TrimSpace(inputPath) == "" {
		return Result{}, fmt.Errorf("input path is empty")
	}
	if strings.TrimSpace(outputPath) == "" {
		return Result{}, fmt.Errorf("output path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
		return Result{}, fmt.Errorf("prepare transcript dir: %w", err)
	}

	ffmpegStart := time.Now()
	wavPath, cleanup, err := convertToASRWAV(ctx, r.opts, inputPath, outputPath)
	stages.ObserveSince(r.opts.StageTiming, stages.FFmpeg, ffmpegStart)
	if err != nil {
		return Result{}, err
	}
	ffmpegDuration := time.Since(ffmpegStart)
	defer cleanup()
	sourceWAVBytes := fileSize(wavPath)
	sourceDuration := wavPCM16MonoDuration(sourceWAVBytes)
	var reportPCM reportWAVPCM
	var reportSource *reportAudioSource
	if r.opts.ReportFullSpeechCoverage {
		reportPCM, err = readReportWAVPCM(wavPath)
		if err != nil {
			return Result{}, fmt.Errorf("inspect report WAV: %w", err)
		}
		if reportPCM.samples > 0 {
			sourceDuration = reportPCM.seconds()
		}
		reportSource = &reportAudioSource{path: wavPath, duration: sourceDuration}
	}
	wavBytes := sourceWAVBytes
	wavDuration := sourceDuration
	diagnostics := &Diagnostics{SourceAudioDurationSeconds: sourceDuration}
	var reportEdgeTrim *ReportEdgeTrimDiagnostics
	var speechGateDuration time.Duration
	var longFormPreparationDuration time.Duration
	var leadingSpeechOffset float64
	var lastDetectedSpeechEnd float64
	var firstDetectedSpeechStart float64
	var sourceSpeech []vadSpeechSegment
	speechDetected := true
	strategy := whisperShortFormStrategy
	routeReason := adaptiveRoutePolicyDisabled
	if r.opts.WhisperAdaptive.Enabled {
		prepared, preparationErr := prepareAdaptiveWAV(ctx, r.opts, wavPath, filepath.Dir(outputPath), sourceDuration, reportPCM)
		if preparationErr != nil {
			return Result{}, preparationErr
		}
		defer prepared.cleanup()
		speechDetected = prepared.speechDetected
		strategy = prepared.strategy
		routeReason = prepared.routeReason
		speechGateDuration = prepared.speechGateDuration
		longFormPreparationDuration = prepared.longFormPreparationDuration
		leadingSpeechOffset = prepared.leadingSpeechOffset
		lastDetectedSpeechEnd = prepared.lastSpeechEnd
		firstDetectedSpeechStart = prepared.firstSpeechStart
		sourceSpeech = prepared.sourceSpeech
		wavPath = prepared.path
		wavBytes = fileSize(wavPath)
		wavDuration = wavPCM16MonoDuration(wavBytes)
		reportEdgeTrim = prepared.reportEdgeTrim
		if reportEdgeTrim != nil {
			wavDuration = prepared.duration
		}
		gatePassed := speechDetected
		diagnostics.SpeechGatePassed = &gatePassed
	} else if r.opts.WhisperSpeechGate.Enabled {
		gateStart := time.Now()
		segments, gateErr := runWhisperSpeechGate(ctx, r.opts, wavPath)
		speechGateDuration = time.Since(gateStart)
		speechDetected = len(segments) > 0
		diagnostics.SpeechGatePassed = &speechDetected
		if gateErr != nil {
			return Result{}, gateErr
		}
	}
	diagnostics.LeadingSpeechOffsetSeconds = leadingSpeechOffset
	diagnostics.Strategy = strategy
	diagnostics.RouteReason = routeReason
	observeASRStage(r.opts, speechGateDuration)
	observeASRStage(r.opts, longFormPreparationDuration)
	if !speechDetected {
		if r.opts.checksFullSpeechCoverage() {
			return Result{}, fmt.Errorf("full speech coverage could not be verified: no speech detected")
		}
		if err := os.WriteFile(outputPath, nil, 0o600); err != nil {
			return Result{}, fmt.Errorf("write empty speech-gated transcript: %w", err)
		}
		return Result{
			Engine:                      r.opts.EngineName(),
			Backend:                     r.opts.Descriptor(),
			FFmpegDuration:              ffmpegDuration,
			ASRDuration:                 speechGateDuration + longFormPreparationDuration,
			SpeechGateDuration:          speechGateDuration,
			LongFormPreparationDuration: longFormPreparationDuration,
			TotalDuration:               time.Since(start),
			InputBytes:                  fileSize(inputPath),
			WAVBytes:                    sourceWAVBytes,
			WAVDurationSeconds:          sourceDuration,
			Diagnostics:                 diagnostics,
			SpeechDetected:              false,
			Strategy:                    strategy,
			RouteReason:                 routeReason,
		}, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return Result{}, fmt.Errorf("whisper.cpp session is closed")
	}
	modelColdStartDuration, err := r.startLocked(ctx)
	if modelColdStartDuration > 0 && r.opts.StageTiming != nil {
		r.opts.StageTiming(stages.ModelColdStart, modelColdStartDuration)
	}
	if err != nil {
		return Result{}, err
	}
	inferenceStart := time.Now()
	var text string
	var inferenceDiagnostics *Diagnostics
	if strategy == whisperLongFormStrategy {
		text, inferenceDiagnostics, err = r.inferLongFormLocked(ctx, wavPath, lastDetectedSpeechEnd, false, sourceSpeech, leadingSpeechOffset, wavDuration, reportSource)
	} else {
		var recovered bool
		text, inferenceDiagnostics, recovered, err = r.inferShortWithLoopRecoveryLocked(ctx, wavPath, firstDetectedSpeechStart, lastDetectedSpeechEnd)
		if recovered {
			strategy, routeReason = whisperLongFormStrategy, adaptiveRouteShortLoop
			diagnostics.Strategy, diagnostics.RouteReason = strategy, routeReason
		}
	}
	inferenceDuration := time.Since(inferenceStart)
	observeASRStage(r.opts, inferenceDuration)
	if err != nil {
		return Result{}, err
	}
	mergeDiagnostics(diagnostics, inferenceDiagnostics)
	diagnostics.ReportEdgeTrim = reportEdgeTrim
	languageDetectionDuration := time.Duration(diagnostics.LanguageDetectionSeconds * float64(time.Second))
	asrDuration := speechGateDuration + longFormPreparationDuration + inferenceDuration
	text = strings.TrimSpace(text)
	if strategy != whisperLongFormStrategy {
		repetition := analyzeWhisperRepetition(text, r.opts.WhisperAdaptive.normalized())
		diagnostics.ExtremeRepetitionDetected = repetition.Extreme
		diagnostics.MaximumRepeatedTokenBlock = repetition.BlockTokens
		diagnostics.MaximumTokenBlockRepetitions = repetition.Repetitions
		diagnostics.MaximumRepeatedTokenSpan = repetition.SpanTokens
	}
	if !r.opts.checksFullSpeechCoverage() {
		var removed []string
		text, removed = stripWhisperTerminalHallucinations(text)
		diagnostics.RemovedTerminalHallucinations = append(diagnostics.RemovedTerminalHallucinations, removed...)
	} else if !diagnostics.FullSpeechCoverageValidated &&
		!(r.opts.ReportFullSpeechCoverage && diagnostics.SpeechCoverageUnconfirmed) {
		return Result{}, fmt.Errorf("full speech coverage could not be verified")
	}
	if diagnostics.TranscriptScripts == nil {
		diagnostics.TranscriptScripts = &TranscriptScriptCounts{}
		diagnostics.TranscriptScripts.addText(text)
	}
	if r.opts.checksFullSpeechCoverage() && ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	if err := os.WriteFile(outputPath, []byte(text), 0o600); err != nil {
		return Result{}, fmt.Errorf("write transcript: %w", err)
	}
	return Result{
		Text:                        text,
		Engine:                      r.opts.EngineName(),
		Backend:                     r.opts.Descriptor(),
		FFmpegDuration:              ffmpegDuration,
		ModelColdStartDuration:      modelColdStartDuration,
		ASRDuration:                 asrDuration,
		SpeechGateDuration:          speechGateDuration,
		LongFormPreparationDuration: longFormPreparationDuration,
		LanguageDetectionDuration:   languageDetectionDuration,
		LeadingSpeechOffset:         leadingSpeechOffset,
		TotalDuration:               time.Since(start),
		InputBytes:                  fileSize(inputPath),
		WAVBytes:                    wavBytes,
		WAVDurationSeconds:          wavDuration,
		TranscriptBytes:             int64(len([]byte(text))),
		Diagnostics:                 diagnostics,
		SpeechDetected:              true,
		Strategy:                    strategy,
		RouteReason:                 routeReason,
	}, nil
}

// A short decode with a confirmed extreme loop may have dropped meaningful
// speech. Do not publish it: retry once using the existing timestamped path.
func (r *WhisperServerRunner) inferShortWithLoopRecoveryLocked(ctx context.Context, wavPath string, firstSpeechStart, lastSpeechEnd float64) (string, *Diagnostics, bool, error) {
	text, diagnostics, err := r.inferLocked(ctx, wavPath)
	if err != nil || !analyzeWhisperRepetition(text, r.opts.WhisperAdaptive.normalized()).Extreme {
		return text, diagnostics, false, err
	}
	if lastSpeechEnd <= 0 || firstSpeechStart < 0 || firstSpeechStart >= lastSpeechEnd {
		return "", nil, false, fmt.Errorf("whisper.cpp short-form returned an extreme repetition loop; speech bounds unavailable for recovery")
	}
	duration := wavPCM16MonoDuration(fileSize(wavPath))
	text, diagnostics, err = r.inferLongFormLocked(ctx, wavPath, lastSpeechEnd, true, nil, 0, duration, nil)
	if err != nil {
		return "", nil, false, fmt.Errorf("whisper.cpp short-form repetition recovery failed: %w", err)
	}
	if diagnostics.FirstSegmentStartSeconds > firstSpeechStart+r.opts.WhisperAdaptive.normalized().TrailingCoverageToleranceSeconds {
		return "", nil, false, fmt.Errorf("whisper.cpp short-form recovery missed the start of detected speech")
	}
	return text, diagnostics, true, nil
}

func observeASRStage(opts Options, duration time.Duration) {
	if duration > 0 && opts.StageTiming != nil {
		opts.StageTiming(stages.ASR, duration)
	}
}

func (r *WhisperServerRunner) inferLongFormLocked(ctx context.Context, wavPath string, lastDetectedSpeechEnd float64, strictRecovery bool, sourceSpeech []vadSpeechSegment, leadingOffset, duration float64, reportSource *reportAudioSource) (string, *Diagnostics, error) {
	if duration <= 0 {
		return "", nil, fmt.Errorf("adaptive long-form inference received empty audio")
	}
	settings := r.opts.WhisperAdaptive.normalized()
	language := normalizedLanguage(r.opts.Language)
	decodeRequest := timestampedDecodeRequest(settings, language)
	var detectedLanguage string
	var languageProbeVotes []string
	var languageDetectionDuration time.Duration
	probeWAV, probeOffset, probeDuration := wavPath, leadingOffset, duration
	probeReadOffset := 0.0
	languageRoutingDuration := duration + leadingOffset
	if reportSource != nil {
		// Preserving sample content for the main decode must not shrink
		// the space for language probes. Keep the same probe geometry as
		// the original VAD-based leading trim, reading from the full WAV.
		probeOffset = math.Max(0, sourceSpeech[0].start-float64(settings.LeadInMS)/1000)
		if probeOffset < 0.001 {
			probeOffset = 0
		}
		probeWAV, probeDuration = reportSource.path, reportSource.duration-probeOffset
		probeReadOffset = probeOffset
		languageRoutingDuration = reportSource.duration
	}
	switch {
	case r.opts.usesDistributedLanguageProbe(languageRoutingDuration):
		detectionStart := time.Now()
		var err error
		detectedLanguage, languageProbeVotes, err = r.detectDistributedLanguageLocked(ctx, probeWAV, sourceSpeech, probeOffset, probeDuration, probeReadOffset, settings.LanguageProbeSeconds)
		if err != nil {
			return "", nil, err
		}
		languageDetectionDuration = time.Since(detectionStart)
		// The pinned backend accepts both language codes and its own full names.
		// A second auto request would re-detect language from the sparse start.
		decodeRequest = timestampedDecodeRequest(settings, languageCode(detectedLanguage))
	case language == "auto" || strings.TrimSpace(r.opts.Language) == "":
		detectionStart := time.Now()
		var err error
		if probeReadOffset > 0 {
			window := vadSpeechSegment{probeReadOffset, probeReadOffset + math.Min(float64(settings.LanguageProbeSeconds), probeDuration)}
			detectedLanguage, err = r.detectLanguageWindowLocked(ctx, probeWAV, window)
		} else {
			detectedLanguage, err = r.detectInitialLanguageLocked(ctx, probeWAV, settings.LanguageProbeSeconds)
		}
		if err != nil {
			return "", nil, err
		}
		languageDetectionDuration = time.Since(detectionStart)
		decodeRequest, err = longFormDecodeRequest(settings, detectedLanguage)
		if err != nil {
			return "", nil, err
		}
	}
	decoded, err := r.inferRequestLocked(ctx, wavPath, decodeRequest)
	if err != nil {
		return "", nil, err
	}
	coverageGap, err := validateTimestampedLongFormResponse(decoded, duration, lastDetectedSpeechEnd, settings.TrailingCoverageToleranceSeconds)
	initialCoverageGap := coverageGap
	var recoveryOffset float64
	recovered := false
	tailUnconfirmed := false
	var reportReplay *speechReportReplay
	windowClips := 0
	if r.opts.ReportFullSpeechCoverage && (err == nil || coverageGap > settings.TrailingCoverageToleranceSeconds) {
		head, headBoilerplate := reportLeadingBoilerplateRun(decoded, sourceSpeech, leadingOffset, duration)
		first, tail, subtitleTail := reportSubtitleTailRun(decoded, sourceSpeech, leadingOffset, duration)
		loop, loopFound, loopErr := reportNativeLoopSpan(decoded, leadingOffset, duration, settings)
		if loopErr != nil {
			return "", nil, loopErr
		}
		if !headBoilerplate && subtitleTail && loopFound && loop.start >= tail.start {
			// A stronger cycle in the credits can hide a separate earlier
			// cycle. Do not retain a pathological native prefix.
			prefix := decoded
			prefix.Segments = decoded.Segments[:first]
			prefix.Text = joinReportSegmentText(prefix.Segments)
			if earlier, found, err := reportNativeLoopSpan(prefix, leadingOffset, duration, settings); err != nil {
				return "", nil, err
			} else if found {
				loop = earlier
			}
		}
		if headBoilerplate {
			if !timedResponseTextMatches(decoded) {
				return "", nil, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
			}
			// A damaged beginning is not safe to keep as a native prefix.
			// Decode independent windows and require evidence in each
			// affected region, including a separate damaged ending.
			reportReplay = &speechReportReplay{regions: []speechReplayRegion{{head, speechReplayLeadingBoilerplate}}}
			if subtitleTail {
				reportReplay.regions = append(reportReplay.regions, speechReplayRegion{tail, speechReplaySubtitleTail})
			} else if _, trailing, found := reportUnsupportedTailRun(decoded, sourceSpeech, leadingOffset, duration, lastDetectedSpeechEnd, settings); found && trailing.end+leadingOffset > head.end {
				span := vadSpeechSegment{leadingOffset + trailing.start, leadingOffset + trailing.end}
				reportReplay.regions = append(reportReplay.regions, speechReplayRegion{span, speechReplayUnsupportedTail})
			}
			if loopFound && loop.end > head.end && (!subtitleTail || loop.start < tail.start) {
				reportReplay.regions = append(reportReplay.regions, speechReplayRegion{loop, speechReplayNativeLoop})
			}
			decoded, windowClips, err = r.retryReportSpeechWindowsLocked(ctx, wavPath, decodeRequest.Language, sourceSpeech, leadingOffset, duration, settings, reportReplay, nil)
		} else if subtitleTail && (!loopFound || loop.start >= tail.start) {
			if !timedResponseTextMatches(decoded) {
				return "", nil, fmt.Errorf("unconfirmed transcript does not match timestamped segments")
			}
			reportReplay = &speechReportReplay{regions: []speechReplayRegion{{tail, speechReplaySubtitleTail}}}
			decoded, windowClips, err = r.retryReportSpeechWindowsLocked(ctx, wavPath, decodeRequest.Language, sourceSpeech, leadingOffset, duration, settings, reportReplay, decoded.Segments[:first])
		} else if loopFound {
			reportReplay = &speechReportReplay{regions: []speechReplayRegion{{loop, speechReplayNativeLoop}}}
			decoded, windowClips, err = r.retryReportSpeechWindowsLocked(ctx, wavPath, decodeRequest.Language, sourceSpeech, leadingOffset, duration, settings, reportReplay, nil)
		} else if first, tail, found := reportUnsupportedTailRun(decoded, sourceSpeech, leadingOffset, duration, lastDetectedSpeechEnd, settings); found {
			span := vadSpeechSegment{leadingOffset + tail.start, leadingOffset + tail.end}
			reportReplay = &speechReportReplay{regions: []speechReplayRegion{{span, speechReplayUnsupportedTail}}}
			decoded, err = r.retryReportTailRunLocked(ctx, wavPath, decodeRequest.Language, decoded, first, tail, settings)
			windowClips = 1
		}
		if reportReplay != nil {
			if err != nil {
				return "", nil, err
			}
			if len(reportReplay.regions) == 1 && reportReplay.has(speechReplayUnsupportedTail) && len(decoded.Segments) > 0 {
				if _, _, found := reportUnsupportedTailRun(decoded, sourceSpeech, leadingOffset, duration, lastDetectedSpeechEnd, settings); found {
					return "", nil, fmt.Errorf("speech tail still contains unsupported repetition after independent retry")
				}
			}
			coverageGap, err = validateTimestampedLongFormResponse(decoded, duration, lastDetectedSpeechEnd, settings.TrailingCoverageToleranceSeconds)
			if err != nil && coverageGap > settings.TrailingCoverageToleranceSeconds {
				tailUnconfirmed, err = true, nil
			}
		}
	}
	if reportReplay == nil && err != nil && coverageGap > settings.TrailingCoverageToleranceSeconds {
		original := decoded
		decoded, recoveryOffset, err = r.recoverLongFormTailLocked(ctx, wavPath, decoded, lastDetectedSpeechEnd, decodeRequest, settings)
		if err == nil {
			coverageGap, err = validateTimestampedLongFormResponse(decoded, duration, lastDetectedSpeechEnd, settings.TrailingCoverageToleranceSeconds)
			recovered = err == nil
		}
		if err != nil && r.opts.ReportFullSpeechCoverage {
			// A gap is returned only after validating the original response's
			// structure. Do not use any partial or malformed retry response.
			if ctx.Err() != nil {
				return "", nil, ctx.Err()
			}
			decoded, coverageGap = original, initialCoverageGap
			tailUnconfirmed, err = true, nil
		}
	}
	if err != nil {
		return "", nil, err
	}
	var gapWindows, gapSegments int
	if !strictRecovery && !r.opts.ReportFullSpeechCoverage {
		decoded, gapWindows, gapSegments, err = r.recoverLongFormGapsLocked(ctx, wavPath, decodeRequest.Language, decoded, sourceSpeech, leadingOffset, duration, lastDetectedSpeechEnd, settings)
		if err != nil {
			return "", nil, err
		}
	}
	diagnostics := whisperDiagnostics(decoded.Segments)
	diagnostics.TimestampedSegments = true
	diagnostics.DecodedAudioDurationSeconds = decoded.Duration
	diagnostics.FirstSegmentStartSeconds = *decoded.Segments[0].Start
	diagnostics.LastSegmentEndSeconds = boundedTerminalSegmentEnd(decoded)
	diagnostics.LastDetectedSpeechEndSeconds = lastDetectedSpeechEnd
	diagnostics.TrailingSpeechCoverageGapSeconds = coverageGap
	diagnostics.TrailingCoverageToleranceSeconds = settings.TrailingCoverageToleranceSeconds
	diagnostics.CoverageValidated = !tailUnconfirmed
	diagnostics.TailRecoveryApplied = recovered
	diagnostics.IsolatedTailRecovery = decoded.isolatedTailRecovered
	if recovered {
		diagnostics.TailRecoveryOffsetSeconds = recoveryOffset
		diagnostics.InitialTrailingCoverageGapSeconds = initialCoverageGap
	}
	diagnostics.DetectedLanguage = detectedLanguage
	diagnostics.DecodingLanguage = decodeRequest.Language
	diagnostics.LanguageProbeVotes = languageProbeVotes
	diagnostics.LanguageDetectionSeconds = languageDetectionDuration.Seconds()
	diagnostics.InitialPromptApplied = decodeRequest.InitialPrompt != ""
	diagnostics.SpeechWindowRecoveryClips = windowClips
	diagnostics.SpeechGapRecoveryWindows = gapWindows
	diagnostics.SpeechGapRecoveredSegments = gapSegments
	diagnostics.SubtitleTailRecoveryApplied = reportReplay.has(speechReplaySubtitleTail)
	diagnostics.LeadingBoilerplateRecoveryApplied = reportReplay.has(speechReplayLeadingBoilerplate)
	terminal := strings.TrimSpace(decoded.Segments[len(decoded.Segments)-1].Text)
	if strictRecovery {
		raw := strings.TrimSpace(decoded.Text)
		if terminal == "" || !strings.HasSuffix(raw, terminal) {
			return "", nil, fmt.Errorf("whisper.cpp short-form recovery lacks a verifiable terminal segment")
		}
		prefix := strings.TrimSpace(strings.TrimSuffix(raw, terminal))
		if analyzeWhisperRepetition(raw, settings).Extreme && !analyzeWhisperRepetition(prefix, settings).Extreme {
			return "", nil, fmt.Errorf("whisper.cpp short-form recovery loop reaches the terminal segment")
		}
	}
	text := decoded.Text
	var repeated []string
	if reportReplay == nil {
		text, repeated = collapseWhisperLongFormExactRepetitions(text, settings)
	}
	if strictRecovery {
		first := strings.TrimSpace(decoded.Segments[0].Text)
		filtered, stripped := stripWhisperTerminalHallucinations(text)
		if first == "" || analyzeWhisperRepetition(first, settings).Extreme || !strings.HasPrefix(strings.TrimSpace(filtered), first) {
			return "", nil, fmt.Errorf("whisper.cpp short-form recovery lost its first segment during cleanup")
		}
		if !strings.HasSuffix(strings.TrimSpace(filtered), terminal) {
			return "", nil, fmt.Errorf("whisper.cpp short-form recovery lost its terminal segment during cleanup")
		}
		for _, removed := range append(repeated, stripped...) {
			if strings.Contains(removed, terminal) {
				return "", nil, fmt.Errorf("whisper.cpp short-form recovery removed the terminal segment")
			}
		}
	}
	if decoded.isolatedTailRecovered && len(repeated) > 0 {
		// A cleanup that changes the isolated append would leave coverage
		// diagnostics referring to speech absent from the published text.
		tail := decoded.Segments[len(decoded.Segments)-1].Text
		prefix := strings.TrimSuffix(decoded.Text, "\n"+tail)
		cleanedPrefix, _ := collapseWhisperLongFormExactRepetitions(prefix, settings)
		if text != cleanedPrefix+"\n"+tail {
			return "", nil, fmt.Errorf("whisper.cpp isolated tail changes during repetition cleanup")
		}
	}
	diagnostics.RemovedTerminalHallucinations = append(diagnostics.RemovedTerminalHallucinations, repeated...)
	var repetition whisperRepetitionAnalysis
	if reportReplay == nil {
		repetition = analyzeWhisperRepetition(text, settings)
	}
	diagnostics.ExtremeRepetitionDetected = repetition.Extreme
	diagnostics.MaximumRepeatedTokenBlock = repetition.BlockTokens
	diagnostics.MaximumTokenBlockRepetitions = repetition.Repetitions
	diagnostics.MaximumRepeatedTokenSpan = repetition.SpanTokens
	diagnostics.RepetitionValidated = !repetition.Extreme
	if repetition.Extreme && !r.opts.ReportFullSpeechCoverage {
		return "", nil, fmt.Errorf("whisper.cpp long-form returned an extreme repetition loop: block=%d tokens repetitions=%d span=%d tokens", repetition.BlockTokens, repetition.Repetitions, repetition.SpanTokens)
	}
	if r.opts.checksFullSpeechCoverage() {
		var budget localCoverageBudget
		localize := func(span, available vadSpeechSegment, line string) []vadSpeechSegment {
			return r.localizeSpeechLocked(ctx, wavPath, decodeRequest.Language, sourceSpeech, leadingOffset, span, available, line, &budget)
		}
		var filtered string
		var timed []vadSpeechSegment
		var removed []string
		if reportReplay == nil && !tailUnconfirmed && !repetition.Extreme {
			filtered, timed, removed, err = verifyTimedTranscriptWithLocalization(decoded, text, sourceSpeech, leadingOffset, duration, r.opts.ReportFullSpeechCoverage, localize)
			if err == nil {
				err = validateFullSpeechCoverage(sourceSpeech, timed)
			}
		}
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		if err != nil && !r.opts.ReportFullSpeechCoverage {
			return "", nil, fmt.Errorf("full speech coverage could not be verified: %w", err)
		}
		if reportReplay != nil || err != nil || tailUnconfirmed || repetition.Extreme {
			recoverGaps := func(missing, occupied []vadSpeechSegment) ([]whisperSegment, error) {
				segments, windows, err := r.recoverSpeechGapsLocked(ctx, wavPath, decodeRequest.Language,
					sourceSpeech, missing, occupied, leadingOffset, math.Min(decoded.Duration, duration), decoded.Segments, settings)
				diagnostics.SpeechGapRecoveryWindows = windows
				diagnostics.SpeechGapRecoveredSegments = len(segments)
				return segments, err
			}
			report, err := annotateUnconfirmedSpeech(decoded, sourceSpeech, leadingOffset, duration, settings, reportReplay, recoverGaps)
			if err != nil {
				return "", nil, err
			}
			diagnostics.RemovedUnsupportedHallucinations = report.removed
			diagnostics.TranscriptScripts = &report.scripts
			diagnostics.GroundedTranscriptScripts = &report.groundedScripts
			diagnostics.SpeechCoverageUnconfirmed = true
			return report.text, diagnostics, nil
		}
		text = filtered
		diagnostics.FirstSegmentStartSeconds = timed[0].start - leadingOffset
		diagnostics.LastSegmentEndSeconds = timed[len(timed)-1].end - leadingOffset
		diagnostics.TrailingSpeechCoverageGapSeconds = math.Max(0, lastDetectedSpeechEnd-diagnostics.LastSegmentEndSeconds)
		diagnostics.RemovedUnsupportedHallucinations = removed
		diagnostics.LocalizedSpeechVerificationClips = budget.clips
		diagnostics.FullSpeechCoverageValidated = true
	}
	return text, diagnostics, nil
}

// Retry a bounded terminal interval on the already loaded model. A contextual
// retry replaces whole segments. Isolated speech can be appended after the
// original text only when two decodes agree and the same coverage gate passes.
func (r *WhisperServerRunner) recoverLongFormTailLocked(ctx context.Context, wavPath string, decoded whisperResponse, lastSpeech float64, request whisperRequestOptions, settings WhisperAdaptiveDescriptor) (whisperResponse, float64, error) {
	fail := func(err error) (whisperResponse, float64, error) {
		return whisperResponse{}, 0, fmt.Errorf("whisper.cpp long-form tail recovery: %w", err)
	}
	// Preserve the established exchange. A focused terminal retry can detect
	// a quiet isolated outro that a long conversational context suppresses.
	replaceAt := len(decoded.Segments) - 1
	lastEnd := boundedTerminalSegmentEnd(decoded)
	for replaceAt > 0 && *decoded.Segments[replaceAt-1].Start >= lastEnd-settings.TrailingRecoveryContextSeconds {
		replaceAt--
	}
	offset := *decoded.Segments[replaceAt].Start
	end := math.Min(decoded.Duration, lastSpeech+1)
	if end <= offset || end-offset > settings.TrailingRecoveryMaxSeconds {
		return fail(fmt.Errorf("uncovered tail requires %.3fs, limit %.3fs", end-offset, settings.TrailingRecoveryMaxSeconds))
	}
	var originalText strings.Builder
	var prefix strings.Builder
	for i, segment := range decoded.Segments {
		if strings.TrimSpace(segment.Text) == "" {
			return fail(fmt.Errorf("segment %d has no text for safe replacement", i))
		}
		originalText.WriteString(segment.Text)
		originalText.WriteByte('\n')
		if i < replaceAt {
			prefix.WriteString(segment.Text)
			prefix.WriteByte('\n')
		}
	}
	if strings.Join(strings.Fields(originalText.String()), " ") != strings.Join(strings.Fields(decoded.Text), " ") {
		return fail(fmt.Errorf("segment text does not match the full transcript"))
	}
	tailPath, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-tail-recovery-*.wav")
	if err != nil {
		return fail(err)
	}
	defer cleanup()
	if err := extractASRWAVRange(ctx, r.opts, wavPath, tailPath, offset, end-offset); err != nil {
		return fail(err)
	}
	request.InitialPrompt = ""
	request.CarryInitialPrompt = false
	tail, err := r.inferRequestLocked(ctx, tailPath, request)
	if err != nil {
		return fail(err)
	}
	tailDuration := wavPCM16MonoDuration(fileSize(tailPath))
	gap, tailErr := validateTimestampedLongFormResponse(tail, tailDuration, lastSpeech-offset, settings.TrailingCoverageToleranceSeconds)
	if tailErr != nil {
		if gap <= settings.TrailingCoverageToleranceSeconds {
			return fail(tailErr)
		}
		segment, err := r.recoverIsolatedTailLocked(ctx, tailPath, lastEnd-offset, lastSpeech-offset, request, settings)
		if err != nil {
			return fail(fmt.Errorf("%w; isolated speech: %w", tailErr, err))
		}
		start := offset + *segment.Start
		end := offset + *segment.End
		segment.Start = &start
		segment.End = &end
		decoded.Text = strings.TrimSpace(decoded.Text) + "\n" + segment.Text
		decoded.Segments = append(decoded.Segments, segment)
		decoded.isolatedTailRecovered = true
		return decoded, offset, nil
	}
	for i := range tail.Segments {
		segment := &tail.Segments[i]
		start := offset + *segment.Start
		end := offset + math.Min(*segment.End, tail.Duration)
		segment.Start = &start
		segment.End = &end
	}
	decoded.Text = prefix.String() + strings.TrimSpace(tail.Text)
	decoded.Segments = append(decoded.Segments[:replaceAt:replaceAt], tail.Segments...)
	return decoded, offset, nil
}

func prepareLanguageProbeWAV(ctx context.Context, opts Options, wavPath string, maxSeconds int) (string, func(), error) {
	duration := wavPCM16MonoDuration(fileSize(wavPath))
	if duration <= 0 {
		return "", func() {}, fmt.Errorf("adaptive long-form language probe received empty audio")
	}
	if maxSeconds <= 0 {
		return "", func() {}, fmt.Errorf("adaptive long-form language probe duration must be positive")
	}
	if duration <= float64(maxSeconds) {
		return wavPath, func() {}, nil
	}
	probePath, cleanup, err := temporaryWAV(filepath.Dir(wavPath), ".asr-language-probe-*.wav")
	if err != nil {
		return "", func() {}, err
	}
	if err := extractASRWAVRange(ctx, opts, wavPath, probePath, 0, float64(maxSeconds)); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("prepare adaptive long-form language probe: %w", err)
	}
	return probePath, cleanup, nil
}

func longFormDecodeRequest(settings WhisperAdaptiveDescriptor, detectedLanguage string) (whisperRequestOptions, error) {
	switch language := languageCode(detectedLanguage); language {
	case "ru", "en":
		return timestampedDecodeRequest(settings, language), nil
	case "":
		return whisperRequestOptions{}, fmt.Errorf("whisper.cpp language probe returned no language")
	default:
		return timestampedDecodeRequest(settings, "auto"), nil
	}
}

func timestampedDecodeRequest(settings WhisperAdaptiveDescriptor, language string) whisperRequestOptions {
	request := whisperRequestOptions{Language: language, SegmentTimestamps: true}
	if language == "ru" {
		request.InitialPrompt = settings.RussianInitialPrompt
		request.CarryInitialPrompt = settings.CarryInitialPrompt
	}
	return request
}

func languageCode(language string) string {
	language = strings.ToLower(strings.TrimSpace(language))
	switch language {
	case "russian":
		return "ru"
	case "english":
		return "en"
	default:
		return language
	}
}

func (counts *TranscriptScriptCounts) addText(text string) {
	for _, current := range text {
		if !unicode.IsLetter(current) {
			continue
		}
		switch {
		case unicode.Is(unicode.Cyrillic, current):
			counts.CyrillicLetters++
		case unicode.Is(unicode.Latin, current):
			counts.LatinLetters++
		default:
			counts.OtherLetters++
		}
	}
}

func validateTimestampedLongFormResponse(decoded whisperResponse, expectedDuration, lastDetectedSpeechEnd, coverageTolerance float64) (float64, error) {
	if decoded.Duration <= 0 || math.Abs(decoded.Duration-expectedDuration) > 1 {
		return 0, fmt.Errorf("whisper.cpp long-form duration %.3fs does not match input %.3fs", decoded.Duration, expectedDuration)
	}
	if strings.TrimSpace(decoded.Text) == "" || len(decoded.Segments) == 0 {
		return 0, fmt.Errorf("whisper.cpp long-form returned no timestamped speech")
	}
	if lastDetectedSpeechEnd <= 0 || lastDetectedSpeechEnd > expectedDuration+1 {
		return 0, fmt.Errorf("adaptive long-form VAD returned invalid last speech end %.3fs for %.3fs input", lastDetectedSpeechEnd, expectedDuration)
	}
	if coverageTolerance <= 0 {
		return 0, fmt.Errorf("adaptive long-form coverage tolerance must be positive")
	}
	previousStart := -1.0
	previousEnd := -1.0
	for index, segment := range decoded.Segments {
		if segment.Start == nil || segment.End == nil {
			return 0, fmt.Errorf("whisper.cpp long-form segment %d has no timestamps", index)
		}
		start := *segment.Start
		end := *segment.End
		if start < 0 || end < start || start < previousStart {
			return 0, fmt.Errorf("whisper.cpp long-form segment %d has invalid timestamps %.3f..%.3f", index, start, end)
		}
		// whisper.cpp can snap the final segment end to the end of its
		// internal 30-second analysis window. Accept that overrun only when
		// the terminal segment starts inside the real PCM duration, then use
		// the real duration for monotonicity and trailing-coverage checks.
		if end > decoded.Duration {
			if index != len(decoded.Segments)-1 || start >= decoded.Duration {
				return 0, fmt.Errorf("whisper.cpp long-form segment %d has invalid timestamps %.3f..%.3f", index, start, end)
			}
			end = decoded.Duration
		}
		if end < previousEnd {
			return 0, fmt.Errorf("whisper.cpp long-form segment %d has invalid timestamps %.3f..%.3f", index, start, *segment.End)
		}
		previousStart = start
		previousEnd = end
	}
	coverageGap := math.Max(0, lastDetectedSpeechEnd-previousEnd)
	if coverageGap > coverageTolerance {
		return coverageGap, fmt.Errorf("whisper.cpp long-form ended at %.3fs, %.3fs before the last detected speech at %.3fs (tolerance %.3fs)", previousEnd, coverageGap, lastDetectedSpeechEnd, coverageTolerance)
	}
	return coverageGap, nil
}

func boundedTerminalSegmentEnd(decoded whisperResponse) float64 {
	end := *decoded.Segments[len(decoded.Segments)-1].End
	return math.Min(end, decoded.Duration)
}

type longFormAudioPreparation struct {
	path                string
	speechDetected      bool
	leadingSpeechOffset float64
	lastSpeechEnd       float64
	cleanup             func()
}

type adaptiveAudioPreparation struct {
	path                        string
	duration                    float64
	speechDetected              bool
	strategy                    string
	routeReason                 string
	leadingSpeechOffset         float64
	lastSpeechEnd               float64
	firstSpeechStart            float64
	sourceSpeech                []vadSpeechSegment
	speechGateDuration          time.Duration
	longFormPreparationDuration time.Duration
	reportEdgeTrim              *ReportEdgeTrimDiagnostics
	cleanup                     func()
}

type vadSpeechSegment struct {
	start float64
	end   float64
}

var (
	vadSpeechCountPattern   = regexp.MustCompile(`(?m)^Detected (\d+) speech segments:\r?$`)
	vadSpeechSegmentPattern = regexp.MustCompile(`(?m)^Speech segment \d+: start = ([0-9]+(?:\.[0-9]+)?), end = ([0-9]+(?:\.[0-9]+)?)\r?$`)
)

func prepareAdaptiveWAV(ctx context.Context, opts Options, wavPath, tempDir string, duration float64, reportPCM reportWAVPCM) (adaptiveAudioPreparation, error) {
	if duration <= 0 {
		return adaptiveAudioPreparation{}, fmt.Errorf("adaptive ASR preparation received empty audio")
	}
	settings := opts.WhisperAdaptive.normalized()
	base := adaptiveAudioPreparation{
		path:        wavPath,
		duration:    duration,
		strategy:    whisperShortFormStrategy,
		routeReason: adaptiveRouteShortMedia,
		cleanup:     func() {},
	}
	scanAll := opts.checksFullSpeechCoverage() || opts.usesDistributedLanguageProbe(duration)
	if !scanAll && duration >= settings.LongMediaSeconds {
		started := time.Now()
		prepared, err := prepareLongFormWAV(ctx, opts, wavPath, tempDir, duration)
		base.longFormPreparationDuration = time.Since(started)
		if err != nil {
			return adaptiveAudioPreparation{}, err
		}
		if !prepared.speechDetected {
			base.strategy, base.routeReason = selectAdaptiveRoute(settings, duration, 0, false)
			return base, nil
		}
		base.path = prepared.path
		base.speechDetected = true
		base.strategy, base.routeReason = selectAdaptiveRoute(settings, duration, prepared.leadingSpeechOffset, true)
		base.leadingSpeechOffset = prepared.leadingSpeechOffset
		base.lastSpeechEnd = prepared.lastSpeechEnd
		base.cleanup = prepared.cleanup
		return base, nil
	}

	gateStarted := time.Now()
	var segments []vadSpeechSegment
	var err error
	if scanAll {
		segments, err = scanAllSpeech(ctx, opts, wavPath, tempDir, duration)
		base.sourceSpeech = segments
	} else {
		segments, err = runWhisperSpeechGate(ctx, opts, wavPath)
	}
	base.speechGateDuration = time.Since(gateStarted)
	if err != nil {
		return adaptiveAudioPreparation{}, err
	}
	if len(segments) == 0 {
		base.strategy, base.routeReason = selectAdaptiveRoute(settings, duration, 0, false)
		return base, nil
	}
	base.speechDetected = true
	firstSpeech := segments[0].start
	lastSpeech := segments[len(segments)-1].end
	base.strategy, base.routeReason = selectAdaptiveRoute(settings, duration, firstSpeech, true)
	if opts.checksFullSpeechCoverage() {
		base.strategy, base.routeReason = whisperLongFormStrategy, adaptiveRouteFullCoverage
	}
	if base.strategy == whisperShortFormStrategy {
		base.firstSpeechStart = firstSpeech
		base.lastSpeechEnd = lastSpeech
		return base, nil
	}
	// This route already ran VAD over the entire input (either in one pass
	// or via scanAllSpeech). Keep the source ranges for internal gaps.
	base.sourceSpeech = segments
	started := time.Now()
	if opts.ReportFullSpeechCoverage {
		prepared, err := prepareReportWAV(ctx, opts, wavPath, tempDir, reportPCM, base)
		prepared.longFormPreparationDuration = time.Since(started)
		return prepared, err
	}
	prepared, err := prepareLongFormFromBounds(ctx, opts, wavPath, tempDir, duration, firstSpeech, lastSpeech)
	base.longFormPreparationDuration = time.Since(started)
	if err != nil {
		return adaptiveAudioPreparation{}, err
	}
	base.path = prepared.path
	base.leadingSpeechOffset = prepared.leadingSpeechOffset
	base.lastSpeechEnd = prepared.lastSpeechEnd
	base.cleanup = prepared.cleanup
	return base, nil
}

func selectAdaptiveRoute(settings WhisperAdaptiveDescriptor, duration, firstSpeech float64, speechDetected bool) (string, string) {
	if !speechDetected {
		return adaptiveStrategyNoSpeech, adaptiveRouteNoSpeech
	}
	if duration >= settings.LongMediaSeconds {
		return whisperLongFormStrategy, adaptiveRouteDuration
	}
	if firstSpeech >= settings.LeadingSilenceSeconds {
		return whisperLongFormStrategy, adaptiveRouteLeadingSilence
	}
	return whisperShortFormStrategy, adaptiveRouteShortMedia
}

func prepareLongFormWAV(ctx context.Context, opts Options, wavPath, tempDir string, duration float64) (longFormAudioPreparation, error) {
	if duration <= 0 {
		return longFormAudioPreparation{}, fmt.Errorf("adaptive long-form preparation received empty audio")
	}
	firstSpeech, lastSpeechInFirstWindow, firstWindowCoversEnd, found, err := findFirstSpeech(ctx, opts, wavPath, tempDir, duration)
	if err != nil {
		return longFormAudioPreparation{}, err
	}
	if !found {
		return longFormAudioPreparation{path: wavPath, cleanup: func() {}}, nil
	}
	lastSpeechEnd := lastSpeechInFirstWindow
	if !firstWindowCoversEnd {
		lastSpeechEnd, err = findLastSpeech(ctx, opts, wavPath, tempDir, duration)
		if err != nil {
			return longFormAudioPreparation{}, err
		}
	}
	return prepareLongFormFromBounds(ctx, opts, wavPath, tempDir, duration, firstSpeech, lastSpeechEnd)
}

func prepareLongFormFromBounds(ctx context.Context, opts Options, wavPath, tempDir string, duration, firstSpeech, lastSpeechEnd float64) (longFormAudioPreparation, error) {
	settings := opts.WhisperAdaptive.normalized()
	trimOffset := math.Max(0, firstSpeech-float64(settings.LeadInMS)/1000)
	relativeLastSpeechEnd := lastSpeechEnd - trimOffset
	if relativeLastSpeechEnd <= 0 {
		return longFormAudioPreparation{}, fmt.Errorf("adaptive long-form speech bounds %.3f..%.3f are invalid", firstSpeech, lastSpeechEnd)
	}
	if trimOffset < 0.001 {
		return longFormAudioPreparation{
			path:           wavPath,
			speechDetected: true,
			lastSpeechEnd:  relativeLastSpeechEnd,
			cleanup:        func() {},
		}, nil
	}
	trimmedPath, cleanup, err := temporaryWAV(tempDir, ".asr-leading-trimmed-*.wav")
	if err != nil {
		return longFormAudioPreparation{}, err
	}
	if err := extractASRWAVRange(ctx, opts, wavPath, trimmedPath, trimOffset, duration-trimOffset); err != nil {
		cleanup()
		return longFormAudioPreparation{}, err
	}
	return longFormAudioPreparation{
		path:                trimmedPath,
		speechDetected:      true,
		leadingSpeechOffset: trimOffset,
		lastSpeechEnd:       relativeLastSpeechEnd,
		cleanup:             cleanup,
	}, nil
}

func findFirstSpeech(ctx context.Context, opts Options, wavPath, tempDir string, duration float64) (float64, float64, bool, bool, error) {
	settings := opts.WhisperAdaptive.normalized()
	window := float64(settings.ScanWindowSeconds)
	step := float64(settings.ScanWindowSeconds - settings.ScanOverlapSeconds)
	for offset := 0.0; offset < duration; offset += step {
		windowDuration := math.Min(window, duration-offset)
		segments, err := probeSpeechWindow(ctx, opts, wavPath, tempDir, offset, windowDuration, ".asr-leading-window-*.wav")
		if err != nil {
			return 0, 0, false, false, err
		}
		if len(segments) > 0 {
			first := offset + segments[0].start
			last := offset + segments[len(segments)-1].end
			return first, last, offset+windowDuration >= duration, true, nil
		}
		if offset+windowDuration >= duration {
			break
		}
	}
	return 0, 0, false, false, nil
}

func findLastSpeech(ctx context.Context, opts Options, wavPath, tempDir string, duration float64) (float64, error) {
	settings := opts.WhisperAdaptive.normalized()
	window := float64(settings.ScanWindowSeconds)
	overlap := float64(settings.ScanOverlapSeconds)
	windowEnd := duration
	for windowEnd > 0 {
		offset := math.Max(0, windowEnd-window)
		windowDuration := windowEnd - offset
		segments, err := probeSpeechWindow(ctx, opts, wavPath, tempDir, offset, windowDuration, ".asr-trailing-window-*.wav")
		if err != nil {
			return 0, err
		}
		if len(segments) > 0 {
			return offset + segments[len(segments)-1].end, nil
		}
		if offset == 0 {
			break
		}
		windowEnd = offset + overlap
	}
	return 0, fmt.Errorf("adaptive long-form trailing scan found no speech in %.3fs", duration)
}

func probeSpeechWindow(ctx context.Context, opts Options, wavPath, tempDir string, offset, duration float64, pattern string) ([]vadSpeechSegment, error) {
	chunkPath, cleanup, err := temporaryWAV(tempDir, pattern)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := extractASRWAVRange(ctx, opts, wavPath, chunkPath, offset, duration); err != nil {
		return nil, err
	}
	if opts.checksFullSpeechCoverage() {
		actual := wavPCM16MonoDuration(fileSize(chunkPath))
		if actual <= 0 || math.Abs(actual-duration) > speechScanDurationToleranceSeconds {
			return nil, fmt.Errorf("speech-boundary probe received %.3fs of %.3fs requested audio", actual, duration)
		}
	}
	segments, err := runSpeechProbe(ctx, opts, chunkPath)
	if err != nil {
		return nil, err
	}
	if len(segments) > 0 && segments[len(segments)-1].end > duration+1 {
		return nil, fmt.Errorf("whisper speech-boundary probe ended at %.3fs beyond %.3fs window", segments[len(segments)-1].end, duration)
	}
	return segments, nil
}

func temporaryWAV(dir, pattern string) (string, func(), error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", func() {}, fmt.Errorf("create temporary ASR wav: %w", err)
	}
	path := file.Name()
	cleanup := func() { _ = os.Remove(path) }
	if err := file.Close(); err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("close temporary ASR wav: %w", err)
	}
	return path, cleanup, nil
}

func extractASRWAVRange(ctx context.Context, opts Options, inputPath, outputPath string, offset, duration float64) error {
	ffmpegCommand := strings.TrimSpace(opts.FFmpegCommand)
	if ffmpegCommand == "" {
		ffmpegCommand = DefaultFFmpegCommand
	}
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
	}
	if opts.checksFullSpeechCoverage() {
		args = append(args, "-xerror", "-err_detect", "explode")
	}
	args = append(args,
		"-ss", strconv.FormatFloat(offset, 'f', 3, 64),
		"-t", strconv.FormatFloat(duration, 'f', 3, 64),
		"-i", inputPath,
		"-ac", "1", "-ar", "16000", "-sample_fmt", "s16",
		outputPath,
	)
	if output, err := exec.CommandContext(ctx, ffmpegCommand, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("prepare ASR audio range: %w: %s", err, trimDetail(string(output)))
	}
	return nil
}

func runSpeechProbe(ctx context.Context, opts Options, wavPath string) ([]vadSpeechSegment, error) {
	settings := opts.WhisperSpeechGate.normalized()
	args := whisperVADArgs(
		opts.WhisperSpeechGate.ModelPath,
		settings.Threshold,
		settings.MinSilenceDurationMS,
		settings.MinSpeechDurationMS,
		settings.SpeechPadMS,
		wavPath,
	)
	command := exec.CommandContext(ctx, opts.WhisperSpeechGate.command(opts), args...)
	command.Env = commandEnvironment(opts.Environment)
	output, err := command.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("whisper speech-boundary probe: %w: %s", err, trimDetail(string(output)))
	}
	return parseVADSpeechSegments(string(output))
}

func parseVADSpeechSegments(output string) ([]vadSpeechSegment, error) {
	countMatch := vadSpeechCountPattern.FindStringSubmatch(output)
	if len(countMatch) != 2 {
		return nil, fmt.Errorf("whisper speech-boundary probe returned an unrecognized result: %s", trimDetail(output))
	}
	declaredCount, err := strconv.Atoi(countMatch[1])
	if err != nil {
		return nil, fmt.Errorf("parse speech segment count %q: %w", countMatch[1], err)
	}
	if declaredCount == 0 {
		return nil, nil
	}
	matches := vadSpeechSegmentPattern.FindAllStringSubmatch(output, -1)
	if len(matches) != declaredCount {
		return nil, fmt.Errorf("whisper speech-boundary probe declared %d segments but returned %d", declaredCount, len(matches))
	}
	segments := make([]vadSpeechSegment, 0, len(matches))
	previousStart := -1.0
	previousEnd := -1.0
	for index, match := range matches {
		startCentiseconds, err := strconv.ParseFloat(match[1], 64)
		if err != nil {
			return nil, fmt.Errorf("parse speech segment %d start %q: %w", index, match[1], err)
		}
		endCentiseconds, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			return nil, fmt.Errorf("parse speech segment %d end %q: %w", index, match[2], err)
		}
		segment := vadSpeechSegment{start: startCentiseconds / 100, end: endCentiseconds / 100}
		if segment.start < 0 || segment.end < segment.start || segment.start < previousStart || segment.end < previousEnd {
			return nil, fmt.Errorf("whisper speech-boundary probe returned invalid segment %d: %.3f..%.3f", index, segment.start, segment.end)
		}
		segments = append(segments, segment)
		previousStart = segment.start
		previousEnd = segment.end
	}
	return segments, nil
}

func (r *WhisperServerRunner) startLocked(ctx context.Context) (time.Duration, error) {
	if r.cmd != nil {
		return 0, nil
	}
	startedAt := time.Now()
	if err := r.opts.Validate(); err != nil {
		return time.Since(startedAt), err
	}
	port, err := availableLoopbackPort()
	if err != nil {
		return time.Since(startedAt), err
	}
	threads := normalizedThreads(r.opts.WhisperThreads)
	args := []string{
		"--model", strings.TrimSpace(r.opts.WhisperModelPath),
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--threads", strconv.Itoa(threads),
		"--processors", "1",
		"--language", normalizedLanguage(r.opts.Language),
		"--no-timestamps",
		"--no-language-probabilities",
	}
	cmd := exec.Command(strings.TrimSpace(r.opts.WhisperCommand), args...)
	cmd.Env = commandEnvironment(r.opts.Environment)
	// A wrapper descendant can keep the copied output open after the server exits.
	cmd.WaitDelay = whisperProcessStopGrace
	stdout := &synchronizedBuffer{}
	stderr := &synchronizedBuffer{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return time.Since(startedAt), fmt.Errorf("start whisper.cpp server: %w", err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	r.cmd = cmd
	r.processID.Store(int64(cmd.Process.Pid))
	r.stdout = stdout
	r.stderr = stderr
	r.waitDone = waitDone
	r.baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	r.client = &http.Client{Timeout: 0}

	readyCtx, cancel := context.WithTimeout(ctx, whisperReadyTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, requestErr := http.NewRequestWithContext(readyCtx, http.MethodGet, r.baseURL+"/health", nil)
		if requestErr == nil {
			response, getErr := r.client.Do(request)
			if getErr == nil {
				_, _ = io.Copy(io.Discard, response.Body)
				_ = response.Body.Close()
				if response.StatusCode == http.StatusOK {
					if err := r.verifyAccelerationLocked(); err != nil {
						r.stopProcessLocked(true)
						return time.Since(startedAt), err
					}
					return time.Since(startedAt), nil
				}
			}
		}
		select {
		case err := <-waitDone:
			r.waitDone = closedWaitChannel(err)
			r.stopProcessLocked(true)
			return time.Since(startedAt), fmt.Errorf("whisper.cpp server exited before readiness: %v%s", err, r.processDetailLocked())
		case <-readyCtx.Done():
			r.stopProcessLocked(true)
			return time.Since(startedAt), fmt.Errorf("wait for whisper.cpp readiness: %w%s", readyCtx.Err(), r.processDetailLocked())
		case <-ticker.C:
		}
	}
}

func (r *WhisperServerRunner) verifyAccelerationLocked() error {
	evidence := strings.ToLower(r.processOutputLocked())
	if !strings.Contains(evidence, "ggml_metal_init: found device") {
		return fmt.Errorf("whisper.cpp did not confirm Metal activation%s", r.processDetailLocked())
	}
	if strings.Contains(evidence, "core ml model loaded") || strings.Contains(evidence, "coreml = 1") {
		return fmt.Errorf("whisper.cpp unexpectedly activated Core ML; production requires Metal-only%s", r.processDetailLocked())
	}
	return nil
}

func (r *WhisperServerRunner) inferLocked(ctx context.Context, wavPath string) (string, *Diagnostics, error) {
	decoded, err := r.inferRequestLocked(ctx, wavPath, whisperRequestOptions{})
	if err != nil {
		return "", nil, err
	}
	diagnostics := whisperDiagnostics(decoded.Segments)
	diagnostics.DecodingLanguage = normalizedLanguage(r.opts.Language)
	return decoded.Text, diagnostics, nil
}

func (r *WhisperServerRunner) inferRequestLocked(ctx context.Context, wavPath string, requestOptions whisperRequestOptions) (whisperResponse, error) {
	file, err := os.Open(wavPath)
	if err != nil {
		return whisperResponse{}, fmt.Errorf("open whisper.cpp WAV: %w", err)
	}
	bodyReader, bodyWriter := io.Pipe()
	writer := multipart.NewWriter(bodyWriter)
	contentType := writer.FormDataContentType()
	requestLanguage := strings.TrimSpace(requestOptions.Language)
	if requestLanguage == "" {
		requestLanguage = normalizedLanguage(r.opts.Language)
	}
	go streamWhisperRequest(writer, bodyWriter, file, wavPath, requestLanguage, r.opts.WhisperDecode, requestOptions)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.baseURL+"/inference", bodyReader)
	if err != nil {
		_ = bodyReader.Close()
		return whisperResponse{}, fmt.Errorf("prepare whisper.cpp request: %w", err)
	}
	request.Header.Set("Content-Type", contentType)
	response, err := r.client.Do(request)
	if err != nil {
		return whisperResponse{}, fmt.Errorf("whisper.cpp inference: %w%s", err, r.processDetailLocked())
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return whisperResponse{}, fmt.Errorf("read whisper.cpp response: %w", err)
	}
	if r.opts.ReportFullSpeechCoverage && !utf8.Valid(payload) {
		return whisperResponse{}, fmt.Errorf("whisper.cpp returned invalid UTF-8")
	}
	var decoded whisperResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return whisperResponse{}, fmt.Errorf("decode whisper.cpp response: %w: %s", err, trimDetail(string(payload)))
	}
	if response.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(decoded.Error)
		if detail == "" {
			detail = trimDetail(string(payload))
		}
		return whisperResponse{}, fmt.Errorf("whisper.cpp inference status %s: %s", response.Status, detail)
	}
	if detail := strings.TrimSpace(decoded.Error); detail != "" {
		return whisperResponse{}, fmt.Errorf("whisper.cpp inference: %s", detail)
	}
	if r.opts.productionProfile && (r.opts.DistributedLanguageProbe || normalizedLanguage(r.opts.Language) != ProductionLanguage) {
		if decoded.Task != "transcribe" ||
			(requestLanguage != ProductionLanguage && languageCode(decoded.Language) != languageCode(requestLanguage)) {
			return whisperResponse{}, fmt.Errorf("whisper.cpp did not confirm transcription in the requested language mode %q", requestLanguage)
		}
	}
	return decoded, nil
}

func streamWhisperRequest(
	writer *multipart.Writer,
	pipe *io.PipeWriter,
	file *os.File,
	wavPath string,
	language string,
	decode WhisperDecodeOptions,
	requestOptions whisperRequestOptions,
) {
	fail := func(err error) {
		_ = file.Close()
		_ = pipe.CloseWithError(err)
	}
	filePart, err := writer.CreateFormFile("file", filepath.Base(wavPath))
	if err != nil {
		fail(fmt.Errorf("prepare whisper.cpp upload: %w", err))
		return
	}
	if _, err := io.Copy(filePart, file); err != nil {
		fail(fmt.Errorf("read whisper.cpp WAV: %w", err))
		return
	}
	if err := file.Close(); err != nil {
		_ = pipe.CloseWithError(fmt.Errorf("close whisper.cpp WAV: %w", err))
		return
	}
	settings := decode.normalized()
	fields := map[string]string{
		"response_format":  "verbose_json",
		"language":         language,
		"translate":        "false",
		"temperature":      strconv.FormatFloat(settings.Temperature, 'f', -1, 64),
		"temperature_inc":  strconv.FormatFloat(settings.TemperatureIncrement, 'f', -1, 64),
		"best_of":          strconv.Itoa(settings.BestOf),
		"beam_size":        strconv.Itoa(settings.BeamSize),
		"no_speech_thold":  strconv.FormatFloat(settings.NoSpeechThreshold, 'f', -1, 64),
		"logprob_thold":    strconv.FormatFloat(settings.LogProbabilityThreshold, 'f', -1, 64),
		"entropy_thold":    strconv.FormatFloat(settings.EntropyThreshold, 'f', -1, 64),
		"suppress_nst":     strconv.FormatBool(settings.SuppressNonSpeechTokens),
		"no_timestamps":    strconv.FormatBool(!requestOptions.SegmentTimestamps),
		"token_timestamps": strconv.FormatBool(requestOptions.TokenTimestamps),
	}
	if requestOptions.DetectLanguage {
		fields["detect_language"] = "true"
	}
	if prompt := strings.TrimSpace(requestOptions.InitialPrompt); prompt != "" {
		fields["prompt"] = prompt
		fields["carry_initial_prompt"] = strconv.FormatBool(requestOptions.CarryInitialPrompt)
	}
	for key, value := range fields {
		if err := writer.WriteField(key, value); err != nil {
			_ = pipe.CloseWithError(fmt.Errorf("prepare whisper.cpp field %s: %w", key, err))
			return
		}
	}
	if err := writer.Close(); err != nil {
		_ = pipe.CloseWithError(fmt.Errorf("finish whisper.cpp upload: %w", err))
		return
	}
	_ = pipe.Close()
}

func runWhisperSpeechGate(ctx context.Context, opts Options, wavPath string) ([]vadSpeechSegment, error) {
	gate := opts.WhisperSpeechGate.normalized()
	args := whisperSpeechGateArgs(opts, gate, wavPath)
	command := exec.CommandContext(ctx, opts.WhisperSpeechGate.command(opts), args...)
	command.Env = commandEnvironment(opts.Environment)
	var stdout synchronizedBuffer
	var stderr synchronizedBuffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("whisper speech gate: %w: %s", err, trimDetail(stderr.String()))
	}
	segments, err := parseVADSpeechSegments(stdout.String())
	if err != nil {
		return nil, fmt.Errorf("whisper speech gate: %w", err)
	}
	return segments, nil
}

func whisperSpeechGateArgs(opts Options, gate WhisperSpeechGateDescriptor, wavPath string) []string {
	return whisperVADArgs(
		opts.WhisperSpeechGate.ModelPath,
		gate.Threshold,
		gate.MinSilenceDurationMS,
		gate.MinSpeechDurationMS,
		gate.SpeechPadMS,
		wavPath,
	)
}

func whisperVADArgs(modelPath string, threshold float64, minSilenceDurationMS, minSpeechDurationMS, speechPadMS int, wavPath string) []string {
	return []string{
		"--no-prints",
		"--vad-model", strings.TrimSpace(modelPath),
		"--vad-threshold", strconv.FormatFloat(threshold, 'f', -1, 64),
		// whisper.cpp v1.9.1 accidentally assigns the min-silence value to
		// min-speech. Sending min-speech second preserves both the intended
		// gate behavior on v1.9.1 and the correct behavior after upstream fixes.
		"--vad-min-silence-duration-ms", strconv.Itoa(minSilenceDurationMS),
		"--vad-min-speech-duration-ms", strconv.Itoa(minSpeechDurationMS),
		"--vad-speech-pad-ms", strconv.Itoa(speechPadMS),
		"--file", wavPath,
	}
}

func whisperDiagnostics(segments []whisperSegment) *Diagnostics {
	diagnostics := &Diagnostics{Segments: len(segments)}
	if len(segments) == 0 {
		return diagnostics
	}
	diagnostics.MinimumAverageLogProb = segments[0].AverageLogProbability
	for _, segment := range segments {
		diagnostics.MeanAverageLogProb += segment.AverageLogProbability
		diagnostics.MeanNoSpeechProb += segment.NoSpeechProbability
		if segment.AverageLogProbability < diagnostics.MinimumAverageLogProb {
			diagnostics.MinimumAverageLogProb = segment.AverageLogProbability
		}
		if segment.NoSpeechProbability > diagnostics.MaximumNoSpeechProb {
			diagnostics.MaximumNoSpeechProb = segment.NoSpeechProbability
		}
	}
	diagnostics.MeanAverageLogProb /= float64(len(segments))
	diagnostics.MeanNoSpeechProb /= float64(len(segments))
	return diagnostics
}

var whisperTerminalHallucinations = map[string]struct{}{
	"продолжение следует":          {},
	"субтитры сделал dimatorzok":   {},
	"субтитры создавал dimatorzok": {},
	"спасибо за просмотр":          {},
	"подпишись":                    {},
}

type whisperRepetitionAnalysis struct {
	Extreme     bool
	StartToken  int
	BlockTokens int
	Repetitions int
	SpanTokens  int
}

type whisperTextToken struct {
	normalized string
	startByte  int
}

// analyzeWhisperRepetition is intentionally conservative. It reports the
// strongest exact consecutive token cycle and applies the production policy
// carried by the adaptive descriptor. Natural hesitations and short emphatic
// repetitions remain untouched.
func analyzeWhisperRepetition(text string, policy WhisperAdaptiveDescriptor) whisperRepetitionAnalysis {
	textTokens := tokenizeWhisperText(text)
	tokens := make([]string, len(textTokens))
	for index := range textTokens {
		tokens[index] = textTokens[index].normalized
	}
	best := whisperRepetitionAnalysis{}
	for start := 0; start < len(tokens); start++ {
		maxBlock := min(policy.RepetitionMaxBlockTokens, (len(tokens)-start)/2)
		for blockSize := 1; blockSize <= maxBlock; blockSize++ {
			repetitions := 1
			for next := start + blockSize; next+blockSize <= len(tokens); next += blockSize {
				if !equalTokenBlock(tokens[start:start+blockSize], tokens[next:next+blockSize]) {
					break
				}
				repetitions++
			}
			span := blockSize * repetitions
			if repetitions > best.Repetitions || repetitions == best.Repetitions && span > best.SpanTokens {
				best.StartToken = start
				best.BlockTokens = blockSize
				best.Repetitions = repetitions
				best.SpanTokens = span
			}
		}
	}
	if best.Repetitions < 2 {
		return whisperRepetitionAnalysis{}
	}
	best.Extreme = best.Repetitions >= policy.RepetitionMinRepeats && best.SpanTokens >= policy.RepetitionMinSpanTokens
	return best
}

func tokenizeWhisperText(text string) []whisperTextToken {
	var tokens []whisperTextToken
	var normalized strings.Builder
	startByte := -1
	flush := func() {
		if startByte < 0 {
			return
		}
		tokens = append(tokens, whisperTextToken{normalized: normalized.String(), startByte: startByte})
		normalized.Reset()
		startByte = -1
	}
	for index, current := range text {
		current = unicode.ToLower(current)
		if current == 'ё' {
			current = 'е'
		}
		isASCII := current >= 'a' && current <= 'z'
		isCyrillic := current >= 'а' && current <= 'я'
		isDigit := current >= '0' && current <= '9'
		if isASCII || isCyrillic || isDigit {
			if startByte < 0 {
				startByte = index
			}
			normalized.WriteRune(current)
			continue
		}
		flush()
	}
	flush()
	return tokens
}

func equalTokenBlock(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// collapseWhisperLongFormExactRepetitions removes only exact token cycles that
// already meet the extreme-loop safety thresholds. Keeping the first block
// preserves a potentially real phrase; any meaningful text after the loop is
// retained. Terminal duplicate lines are handled first so their punctuation
// and casing variants remain easy to inspect in diagnostics.
func collapseWhisperLongFormExactRepetitions(text string, policy WhisperAdaptiveDescriptor) (string, []string) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	var removed []string
	for len(lines) > 1 {
		last := strings.TrimSpace(lines[len(lines)-1])
		previous := strings.TrimSpace(lines[len(lines)-2])
		if last == "" || normalizeWhisperHallucination(last) != normalizeWhisperHallucination(previous) {
			break
		}
		removed = append(removed, last)
		lines = lines[:len(lines)-1]
	}
	for left, right := 0, len(removed)-1; left < right; left, right = left+1, right-1 {
		removed[left], removed[right] = removed[right], removed[left]
	}
	filtered := strings.TrimSpace(strings.Join(lines, "\n"))
	for {
		repetition := analyzeWhisperRepetition(filtered, policy)
		if !repetition.Extreme {
			break
		}
		tokens := tokenizeWhisperText(filtered)
		secondBlock := repetition.StartToken + repetition.BlockTokens
		end := repetition.StartToken + repetition.SpanTokens
		if secondBlock >= len(tokens) || end > len(tokens) {
			break
		}
		cutStart := tokens[secondBlock].startByte
		cutEnd := len(filtered)
		if end < len(tokens) {
			cutEnd = tokens[end].startByte
		}
		removed = append(removed, strings.TrimSpace(filtered[cutStart:cutEnd]))
		filtered = strings.TrimSpace(filtered[:cutStart]) + " " + strings.TrimSpace(filtered[cutEnd:])
		filtered = strings.TrimSpace(filtered)
	}
	return filtered, removed
}

func stripWhisperTerminalHallucinations(text string) (string, []string) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	var removed []string
	for len(lines) > 0 {
		last := strings.TrimSpace(lines[len(lines)-1])
		if _, known := whisperTerminalHallucinations[normalizeWhisperHallucination(last)]; !known {
			break
		}
		removed = append(removed, last)
		lines = lines[:len(lines)-1]
	}
	for left, right := 0, len(removed)-1; left < right; left, right = left+1, right-1 {
		removed[left], removed[right] = removed[right], removed[left]
	}
	return strings.TrimSpace(strings.Join(lines, "\n")), removed
}

func normalizeWhisperHallucination(value string) string {
	value = strings.ToLower(strings.ReplaceAll(value, "ё", "е"))
	var normalized strings.Builder
	previousSpace := true
	for _, current := range value {
		isASCII := current >= 'a' && current <= 'z'
		isCyrillic := current >= 'а' && current <= 'я'
		isDigit := current >= '0' && current <= '9'
		if isASCII || isCyrillic || isDigit {
			normalized.WriteRune(current)
			previousSpace = false
			continue
		}
		if !previousSpace {
			normalized.WriteByte(' ')
			previousSpace = true
		}
	}
	return strings.TrimSpace(normalized.String())
}

func mergeDiagnostics(target *Diagnostics, source *Diagnostics) {
	if target == nil || source == nil {
		return
	}
	gate := target.SpeechGatePassed
	leadingOffset := target.LeadingSpeechOffsetSeconds
	strategy := target.Strategy
	routeReason := target.RouteReason
	sourceDuration := target.SourceAudioDurationSeconds
	removed := append([]string(nil), target.RemovedTerminalHallucinations...)
	removed = append(removed, source.RemovedTerminalHallucinations...)
	*target = *source
	target.SpeechGatePassed = gate
	target.LeadingSpeechOffsetSeconds = leadingOffset
	target.Strategy = strategy
	target.RouteReason = routeReason
	target.SourceAudioDurationSeconds = sourceDuration
	target.RemovedTerminalHallucinations = removed
}

func (r *WhisperServerRunner) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.stopProcessLocked(false)
}

func (r *WhisperServerRunner) ProcessID() int {
	return int(r.processID.Load())
}

func (r *WhisperServerRunner) RuntimeEvidence() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(r.processOutputLocked())
}

func (r *WhisperServerRunner) stopProcessLocked(force bool) error {
	if r.cmd == nil {
		return nil
	}
	cmd := r.cmd
	waitDone := r.waitDone
	if cmd.Process != nil {
		if force {
			_ = cmd.Process.Kill()
		} else {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
	}
	var err error
	select {
	case err = <-waitDone:
	case <-time.After(whisperProcessStopGrace):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		err = <-waitDone
	}
	r.cmd = nil
	r.baseURL = ""
	r.client = nil
	r.waitDone = nil
	r.processID.Store(0)
	if force {
		return nil
	}
	if err != nil && !isExpectedProcessExit(err) {
		return fmt.Errorf("close whisper.cpp server: %w%s", err, r.processDetailLocked())
	}
	return nil
}

func (r *WhisperServerRunner) processDetailLocked() string {
	if detail := trimDetail(r.processOutputLocked()); detail != "" {
		return ": " + detail
	}
	return ""
}

func (r *WhisperServerRunner) processOutputLocked() string {
	var parts []string
	if r.stderr != nil {
		parts = append(parts, r.stderr.String())
	}
	if r.stdout != nil {
		parts = append(parts, r.stdout.String())
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func availableLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("reserve whisper.cpp loopback port: %w", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		return 0, fmt.Errorf("release whisper.cpp loopback port: %w", err)
	}
	return port, nil
}

func normalizedLanguage(value string) string {
	if value = strings.ToLower(strings.TrimSpace(value)); value != "" {
		return value
	}
	return "ru"
}

func closedWaitChannel(err error) chan error {
	ch := make(chan error, 1)
	ch <- err
	return ch
}

func isExpectedProcessExit(err error) bool {
	var exitErr *exec.ExitError
	return err == nil || strings.Contains(fmt.Sprint(err), "signal: terminated") ||
		strings.Contains(fmt.Sprint(err), "signal: killed") ||
		(errors.As(err, &exitErr) && exitErr.ExitCode() == 0)
}
