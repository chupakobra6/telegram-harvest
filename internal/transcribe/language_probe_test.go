package transcribe

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDistributedLanguageWindowsUseSpeechRatherThanSilence(t *testing.T) {
	// An initial click is detected as speech, then actual speech spans three
	// separate islands. The probe must not count the click as a language vote.
	speech := []vadSpeechSegment{{4, 5}, {48, 78}, {110, 150}, {200, 235}}
	windows := distributedLanguageWindows(speech, 3, 237, 30)
	if len(windows) != 3 || windows[0].start <= 30 {
		t.Fatalf("expected three windows after the quiet opening: %v", windows)
	}
	for i, window := range windows {
		if math.Abs(window.end-window.start-30) > 0.001 || (i > 0 && window.start < windows[i-1].end) {
			t.Fatalf("invalid or duplicated probe: %v", windows)
		}
		coverage, _ := speechOverlap(vadSpeechSegment{window.start + 3, window.end + 3}, speech)
		if coverage < 10 {
			t.Fatalf("insufficient detected speech in probe: %.2fs at %v", coverage, window)
		}
	}
	if windows := distributedLanguageWindows([]vadSpeechSegment{{4, 5}, {70, 71}, {200, 201}}, 3, 237, 30); len(windows) != 0 {
		t.Fatalf("sparse noise must not vote: %v", windows)
	}
	if windows := distributedLanguageWindows([]vadSpeechSegment{{20, 45}}, 0, 240, 30); len(windows) != 1 {
		t.Fatalf("one short speech island must not count as separate evidence: %v", windows)
	}
	if windows := distributedLanguageWindows([]vadSpeechSegment{{0, 45}}, 0, 240, 30); !slices.Equal(windows, []vadSpeechSegment{{0, 30}, {30, 60}}) {
		t.Fatalf("shift the second probe forward if enough distinct speech remains: %v", windows)
	}
}

func TestLongLocalAutoDecodesWithSpeechWindowMajority(t *testing.T) {
	for _, row := range []struct {
		name         string
		votes        []string
		wantVotes    []string
		wantLanguage string
	}{
		{name: "first probe disagrees", votes: []string{"english", "russian", "ru"}, wantVotes: []string{"en", "ru", "ru"}, wantLanguage: "ru"},
		{name: "keep detected language not re-detect", votes: []string{"french", "french", "english"}, wantVotes: []string{"french", "french", "en"}, wantLanguage: "french"},
		{name: "all disagree", votes: []string{"english", "russian", "french"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			wav := filepath.Join(dir, "long.wav")
			const size = 44 + 240*32000
			if err := os.WriteFile(wav, make([]byte, size), 0o600); err != nil {
				t.Fatal(err)
			}
			ffmpeg := filepath.Join(dir, "ffmpeg")
			writeCoverageFixtureCommand(t, ffmpeg, `
test "$8" = "30.000" || exit 42
for arg do last="$arg"; done
head -c 960044 /dev/zero > "$last"
`)
			var probeCount, decodeCount atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := req.ParseMultipartForm(2 << 20); err != nil {
					http.Error(w, "multipart", http.StatusBadRequest)
					return
				}
				defer req.MultipartForm.RemoveAll()
				file, header, err := req.FormFile("file")
				if err != nil {
					http.Error(w, "no file", http.StatusBadRequest)
					return
				}
				_ = file.Close()
				if req.FormValue("detect_language") == "true" {
					index := int(probeCount.Add(1)) - 1
					if index >= len(row.votes) || req.FormValue("language") != "auto" || header.Size != 44+30*32000 {
						http.Error(w, "wrong language probe", http.StatusBadRequest)
						return
					}
					_ = json.NewEncoder(w).Encode(whisperResponse{Language: row.votes[index], Task: "transcribe"})
					return
				}
				decodeCount.Add(1)
				if req.FormValue("language") != row.wantLanguage || req.FormValue("no_timestamps") != "false" || header.Size != size {
					http.Error(w, "wrong full decode", http.StatusBadRequest)
					return
				}
				if (row.wantLanguage == "ru") != (req.FormValue("prompt") == longFormRussianInitialPrompt) {
					http.Error(w, "wrong prompt", http.StatusBadRequest)
					return
				}
				segment := coverageFixtureSegment(4, 235, "Usable transcript.")
				_ = json.NewEncoder(w).Encode(whisperResponse{Language: row.wantLanguage, Task: "transcribe", Duration: 240, Text: segment.Text, Segments: []whisperSegment{segment}})
			}))
			defer server.Close()
			opts := ProductionOptions("", "", "", ffmpeg, nil)
			opts.DistributedLanguageProbe = true
			runner := &WhisperServerRunner{opts: opts, baseURL: server.URL, client: server.Client()}
			_, diagnostics, err := runner.inferLongFormLocked(t.Context(), wav, 235, false, []vadSpeechSegment{{4, 5}, {48, 78}, {110, 150}, {200, 235}}, 0, 240, nil)
			if probeCount.Load() != 3 {
				t.Fatalf("probes = %d, want 3; error = %v", probeCount.Load(), err)
			}
			if row.wantLanguage == "" {
				if err == nil || !strings.Contains(err.Error(), "disagreed across speech windows") || decodeCount.Load() != 0 {
					t.Fatalf("conflict performed %d decodes; error = %v", decodeCount.Load(), err)
				}
				return
			}
			if err != nil || decodeCount.Load() != 1 || diagnostics.DecodingLanguage != row.wantLanguage || !slices.Equal(diagnostics.LanguageProbeVotes, row.wantVotes) {
				t.Fatalf("decodes=%d diagnostics=%+v error=%v", decodeCount.Load(), diagnostics, err)
			}
			if paths, err := filepath.Glob(filepath.Join(dir, ".asr-language-probe-*.wav")); err != nil || len(paths) != 0 {
				t.Fatalf("temporary probes not cleaned up: %v %v", paths, err)
			}
		})
	}
}
