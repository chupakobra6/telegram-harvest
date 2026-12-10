package transcribe

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReportEdgeTrimKeepsQuietSignalAndSourceTimeline(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for a real WAV trim")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "source.wav")
	sourceSamples := make([]int16, 20*reportPCMRate)
	for i := 50000; i < 52000; i++ {
		// One quantization step is enough to veto a cut, even where the
		// speech detector does not see this low-level signal.
		sourceSamples[i] = 1
	}
	for i := 80000; i < 112000; i++ {
		sourceSamples[i] = 100
	}
	for i := 176000; i < 240000; i++ {
		sourceSamples[i] = -100
	}
	for i := 272000; i < 274000; i++ {
		sourceSamples[i] = -1
	}
	writeReportTrimWAVFixture(t, path, sourceSamples)
	sourceBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	gate := filepath.Join(dir, "whisper-vad-speech-segments")
	writeCoverageFixtureCommand(t, gate, `printf 'Detected 2 speech segments:\nSpeech segment 0: start = 500, end = 700\nSpeech segment 1: start = 1100, end = 1500\n'`)
	const leading = 2.125
	const trailing = 1.875
	const retained = 16.0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse ASR request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer req.MultipartForm.RemoveAll()
		file, header, err := req.FormFile("file")
		if err != nil {
			t.Errorf("open ASR request audio: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		if strings.HasPrefix(header.Filename, ".asr-speech-gap-") {
			_ = json.NewEncoder(w).Encode(whisperResponse{Language: "ru", Task: "transcribe", Duration: wavPCM16MonoDuration(header.Size)})
			return
		}
		if !strings.HasPrefix(header.Filename, ".asr-report-edges-") {
			t.Errorf("expected edge-trimmed WAV, got %q", header.Filename)
		}
		audio, err := io.ReadAll(file)
		if err != nil {
			t.Errorf("read ASR request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		uploadedPath := filepath.Join(dir, "uploaded.wav")
		if err := os.WriteFile(uploadedPath, audio, 0o600); err != nil {
			t.Errorf("store ASR request audio: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pcm, err := readReportWAVPCM(uploadedPath)
		if err != nil || pcm.seconds() != retained ||
			!bytes.Equal(audio[pcm.offset:], sourceBefore[44+2*int(leading*reportPCMRate):44+2*int((20-trailing)*reportPCMRate)]) {
			t.Errorf("retained PCM differs from the exact source slice: %+v, %v", pcm, err)
		}
		first := coverageFixtureSegment(5-leading, 7-leading, "Первая фраза.")
		second := coverageFixtureSegment(11-leading, 14-leading, "Вторая разборчивая фраза.")
		_ = json.NewEncoder(w).Encode(whisperResponse{
			Language: "ru", Task: "transcribe", Duration: retained, Text: first.Text + "\n" + second.Text,
			Segments: []whisperSegment{first, second},
		})
	}))
	defer server.Close()
	opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
	opts.ReportFullSpeechCoverage = true
	opts.Language = "ru"
	runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
	result, err := runner.RunDetailed(t.Context(), path, filepath.Join(dir, "transcript.txt"))
	if err != nil {
		t.Fatal(err)
	}
	wantTrim := ReportEdgeTrimDiagnostics{PCMVerified: true, LeadingSeconds: leading, TrailingSeconds: trailing}
	if result.Diagnostics == nil || result.Diagnostics.ReportEdgeTrim == nil ||
		*result.Diagnostics.ReportEdgeTrim != wantTrim || result.Diagnostics.SourceAudioDurationSeconds != 20 ||
		result.Diagnostics.DecodedAudioDurationSeconds != retained || result.WAVDurationSeconds != retained ||
		result.LeadingSpeechOffset != leading {
		t.Fatalf("unexpected report duration or trim diagnostics: result=%+v diagnostics=%+v", result, result.Diagnostics)
	}
	if !result.Diagnostics.SpeechCoverageUnconfirmed ||
		!strings.Contains(result.Text, "[00:00:05.000] Первая фраза.") ||
		!strings.Contains(result.Text, "[00:00:14.000–00:00:15.000] Обнаружена речь") {
		t.Fatalf("coverage report did not use original timestamps:\n%s", result.Text)
	}
	if sourceAfter, err := os.ReadFile(path); err != nil || !bytes.Equal(sourceAfter, sourceBefore) {
		t.Fatalf("source WAV changed: %v", err)
	}
	if remaining, err := filepath.Glob(filepath.Join(dir, ".asr-*.wav")); err != nil || len(remaining) != 0 {
		t.Fatalf("temporary WAVs remain after report: %v, %v", remaining, err)
	}
}

func writeReportTrimWAVFixture(t *testing.T, path string, samples []int16) {
	t.Helper()
	data := make([]byte, 44+len(samples)*reportPCMSampleSize)
	little := binary.LittleEndian
	copy(data[0:4], "RIFF")
	little.PutUint32(data[4:8], uint32(len(data)-8))
	copy(data[8:16], "WAVEfmt ")
	little.PutUint32(data[16:20], 16)
	little.PutUint16(data[20:22], 1)
	little.PutUint16(data[22:24], 1)
	little.PutUint32(data[24:28], reportPCMRate)
	little.PutUint32(data[28:32], reportPCMRate*reportPCMSampleSize)
	little.PutUint16(data[32:34], reportPCMSampleSize)
	little.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	little.PutUint32(data[40:44], uint32(len(data)-44))
	for i, sample := range samples {
		little.PutUint16(data[44+i*reportPCMSampleSize:], uint16(sample))
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReportLanguageProbeUsesSourceAudio(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is required for a real language probe")
	}
	for _, tc := range []struct {
		name           string
		sourceDuration int
		decodeDuration int
		speech         []vadSpeechSegment
		wantProbes     int32
	}{
		{name: "distributed probes retain room for two independent windows", sourceDuration: 190, decodeDuration: 44, speech: []vadSpeechSegment{{1, 43}}, wantProbes: 2},
		{name: "distributed probes retain the VAD start for sparse speech", sourceDuration: 190, decodeDuration: 122, speech: []vadSpeechSegment{{40, 44}, {61, 70}, {110, 121}}, wantProbes: 2},
		{name: "initial probe skips music before speech", sourceDuration: 60, decodeDuration: 51, speech: []vadSpeechSegment{{40, 50}}, wantProbes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sourcePath, decodePath := filepath.Join(dir, "source.wav"), filepath.Join(dir, "decode.wav")
			samples := make([]int16, tc.sourceDuration*reportPCMRate)
			for i := 0; i < int(tc.speech[0].start)*reportPCMRate; i++ {
				samples[i] = 4
			}
			for _, segment := range tc.speech {
				for i := int(segment.start) * reportPCMRate; i < int(segment.end)*reportPCMRate; i++ {
					samples[i] = 500
				}
			}
			writeReportTrimWAVFixture(t, sourcePath, samples)
			writeReportTrimWAVFixture(t, decodePath, samples[:tc.decodeDuration*reportPCMRate])

			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := req.ParseMultipartForm(4 << 20); err != nil {
					t.Errorf("parse ASR request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				defer req.MultipartForm.RemoveAll()
				if req.FormValue("detect_language") == "true" {
					probes.Add(1)
					if tc.wantProbes == 1 {
						file, _, err := req.FormFile("file")
						if err != nil {
							t.Errorf("open language probe: %v", err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						defer file.Close()
						probe, err := io.ReadAll(file)
						if err != nil || !bytes.Contains(probe, bytes.Repeat([]byte{244, 1}, reportPCMRate)) {
							t.Errorf("initial language probe did not include speech after music: %v", err)
						}
					}
					_ = json.NewEncoder(w).Encode(whisperResponse{Language: "en", Task: "transcribe"})
					return
				}
				recognized := []string{
					"This conversation has enough distinct words to represent the detected speech during this test and to validate the intervals without reporting sparse recognized text.",
					"The second part comes from a distinct stretch of the recording following the first extended pause.",
					"These final remarks are unrelated to the previous statements and conclude the conversation naturally.",
				}
				lines := make([]string, 0, len(tc.speech))
				segments := make([]whisperSegment, 0, len(tc.speech))
				for i, segment := range tc.speech {
					segments = append(segments, coverageFixtureSegment(segment.start, segment.end, recognized[i]))
					lines = append(lines, recognized[i])
				}
				_ = json.NewEncoder(w).Encode(whisperResponse{
					Language: "en", Task: "transcribe", Duration: float64(tc.decodeDuration), Text: strings.Join(lines, "\n"), Segments: segments,
				})
			}))
			defer server.Close()
			opts := ProductionOptions("", "", "", ffmpeg, nil)
			opts.ReportFullSpeechCoverage, opts.DistributedLanguageProbe = true, true
			runner := &WhisperServerRunner{opts: opts, baseURL: server.URL, client: server.Client()}
			_, diagnostics, err := runner.inferLongFormLocked(t.Context(), decodePath, tc.speech[len(tc.speech)-1].end, false,
				tc.speech, 0, float64(tc.decodeDuration), &reportAudioSource{path: sourcePath, duration: float64(tc.sourceDuration)})
			if err != nil || diagnostics.DecodingLanguage != "en" || !diagnostics.FullSpeechCoverageValidated || probes.Load() != tc.wantProbes {
				t.Fatalf("unexpected report language result with %d probes: %+v, %v", probes.Load(), diagnostics, err)
			}
		})
	}
}
