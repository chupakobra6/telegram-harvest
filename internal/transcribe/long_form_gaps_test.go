package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLongFormRecoversOnlyNewSpeechInsideTimedGaps(t *testing.T) {
	const prefix, suffix = "Сначала проверим.", "Дальше продолжим."
	const middle = "Тихая реплика."
	const original = prefix + " " + suffix
	const joined = prefix + "\n" + middle + "\n" + suffix
	for _, row := range []struct {
		name         string
		sourceSpeech []vadSpeechSegment
		contiguous   bool
		soundAnchor  bool
		disagree     bool
		silence      bool
		truncatedVAD string
		cancel       bool
		strict       bool
		wantText     string
		wantVAD      bool
		wantCalls    int32
		wantError    string
	}{
		{name: "existing full VAD in source coordinates", sourceSpeech: []vadSpeechSegment{{11, 14}, {15, 17}, {18, 21}}, wantText: joined, wantCalls: 2},
		{name: "localized VAD with fixed language", wantText: joined, wantVAD: true, wantCalls: 2},
		{name: "strict gate checks augmented text", sourceSpeech: []vadSpeechSegment{{11, 14}, {15, 17}, {18, 21}}, strict: true, wantText: joined, wantCalls: 2},
		{name: "strict gate still rejects uncovered speech", sourceSpeech: []vadSpeechSegment{{11, 14}, {15, 17}, {18, 21}}, strict: true, disagree: true, wantCalls: 2, wantError: "full speech coverage could not be verified"},
		{name: "no empty timestamp interval", contiguous: true, wantText: original},
		{name: "sound annotation is not a speech anchor", soundAnchor: true, wantText: "[Смех] " + suffix},
		{name: "silence needs no Whisper requests", silence: true, wantText: original, wantVAD: true},
		{name: "apparent speech starts at the crop edge", truncatedVAD: "start = 2, end = 300", wantText: original, wantVAD: true},
		{name: "apparent speech ends at the crop edge", truncatedVAD: "start = 100, end = 398", wantText: original, wantVAD: true},
		{name: "disagreement preserves the original", disagree: true, wantText: original, wantVAD: true, wantCalls: 2},
		{name: "cancellation is not optional", cancel: true, wantVAD: true, wantCalls: 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			dir := t.TempDir()
			wav := filepath.Join(dir, "trim.wav")
			if err := os.WriteFile(wav, make([]byte, 44+12*32000), 0o600); err != nil {
				t.Fatal(err)
			}
			vad := filepath.Join(dir, "vad")
			vadOutput := "Detected 1 speech segments:\nSpeech segment 0: start = 100, end = 300"
			if row.silence {
				vadOutput = "Detected 0 speech segments:"
			} else if row.truncatedVAD != "" {
				vadOutput = "Detected 1 speech segments:\nSpeech segment 0: " + row.truncatedVAD
			}
			if err := os.WriteFile(vad, []byte("#!/bin/sh\necho probed >> \"$0.log\"\nprintf '%b\\n' '"+vadOutput+"'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			ffmpeg := filepath.Join(dir, "ffmpeg")
			const ffmpegScript = `#!/bin/sh
while [ "$#" -gt 1 ]; do
  case "$1" in
    -ss) shift; start="$1";;
    -t) shift; duration="$1";;
    -i) shift; input="$1";;
  esac
  shift
done
case "$start:$duration" in
  4.000:4.000) head -c 128044 /dev/zero > "$1";;
  4.750:2.500) head -c 80044 /dev/zero > "$1";;
  :) cp "$input" "$1";;
  *) exit 20;;
esac
`
			if err := os.WriteFile(ffmpeg, []byte(ffmpegScript), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var clips atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if err := req.ParseMultipartForm(1 << 20); err != nil {
					t.Error(err)
					return
				}
				defer req.MultipartForm.RemoveAll()
				file, header, err := req.FormFile("file")
				if err != nil {
					t.Error(err)
					return
				}
				_ = file.Close()
				reply := whisperResponse{Language: "russian", Task: "transcribe"}
				if req.FormValue("token_timestamps") == "true" {
					call := clips.Add(1)
					if row.cancel {
						cancel()
						return
					}
					if header.Size != 80044 || req.FormValue("prompt") != "" || req.FormValue("language") != "ru" {
						t.Errorf("unexpected recovery request: size=%d fields=%v", header.Size, req.MultipartForm.Value)
					}
					reply.Text, reply.Duration = middle, 2.5
					lastWord := " реплика."
					if row.disagree && call == 2 {
						reply.Text, lastWord = "Тихая догадка.", " догадка."
					}
					start, end, first, split, last := 0.0, 2.5, 0.25, 1.0, 2.25
					reply.Segments = []whisperSegment{{Text: reply.Text, Start: &start, End: &end,
						Words: []whisperWord{{Word: "Тихая", Start: &first, End: &split}, {Word: lastWord, Start: &split, End: &last}}}}
				} else {
					if header.Size != 44+12*32000 {
						t.Errorf("original decode size = %d", header.Size)
					}
					first, cut, resume, last := 1.0, 4.0, 8.0, 11.0
					if row.contiguous {
						resume = cut
					}
					nativePrefix := prefix
					if row.soundAnchor {
						nativePrefix = "[Смех]"
					}
					reply.Text, reply.Duration = nativePrefix+" "+suffix, 12
					reply.Segments = []whisperSegment{
						{Text: nativePrefix, Start: &first, End: &cut}, {Text: suffix, Start: &resume, End: &last},
					}
				}
				if err := json.NewEncoder(w).Encode(reply); err != nil && !row.cancel {
					t.Error(err)
				}
			}))
			defer server.Close()
			runner := WhisperServerRunner{
				opts: Options{Language: "ru", FFmpegCommand: ffmpeg, RequireFullSpeechCoverage: row.strict,
					WhisperSpeechGate: WhisperSpeechGateOptions{Command: vad}},
				baseURL: server.URL, client: server.Client(),
			}
			text, diagnostics, err := runner.inferLongFormLocked(ctx, wav, 11, false, row.sourceSpeech, 10, 12, nil)
			if row.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got %v, want cancellation", err)
				}
			} else if row.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), row.wantError) || text != "" {
					t.Fatalf("text = %q, error = %v; want no output and %q", text, err, row.wantError)
				}
			} else {
				if err != nil || text != row.wantText {
					t.Fatalf("text = %q, want %q; error = %v", text, row.wantText, err)
				}
				recovered := 0
				if row.wantText == joined {
					recovered = 1
				}
				if diagnostics.SpeechGapRecoveredSegments != recovered || diagnostics.Segments != 2+recovered ||
					diagnostics.FullSpeechCoverageValidated != row.strict || !diagnostics.CoverageValidated ||
					diagnostics.FirstSegmentStartSeconds != 1 || diagnostics.LastSegmentEndSeconds != 11 {
					t.Fatalf("unexpected diagnostics: %+v", diagnostics)
				}
			}
			if clips.Load() != row.wantCalls {
				t.Fatalf("extra requests = %d, want %d", clips.Load(), row.wantCalls)
			}
			vadLog, err := os.ReadFile(vad + ".log")
			if row.wantVAD {
				if err != nil || strings.TrimSpace(string(vadLog)) != "probed" {
					t.Fatalf("want exactly one local probe, got %q with error %v", vadLog, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("unnecessary VAD probe: %q, error %v", vadLog, err)
			}
			if paths, err := filepath.Glob(filepath.Join(dir, ".asr-*.wav")); err != nil || len(paths) != 0 {
				t.Fatalf("temporary audio remains: %v, %v", paths, err)
			}
		})
	}
}
