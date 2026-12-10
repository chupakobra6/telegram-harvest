package transcribe

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestReportRecoversOnlyAgreedNewSpeechFromLocalGaps(t *testing.T) {
	dir := t.TempDir()
	ffmpeg := filepath.Join(dir, "ffmpeg")
	writeCoverageFixtureCommand(t, ffmpeg, `
duration=20
while [ "$#" -gt 1 ]; do
    case "$1" in
        -i) input="$2"; shift ;;
        -t) duration="$2"; shift ;;
        -af) gain=1; shift ;;
    esac
    shift
done
if [ "$gain" = 1 ]; then
    cp "$input" "$1"
else
    head -c "$(awk -v d="$duration" 'BEGIN { printf "%d", int(d*32000+0.5)+44 }')" /dev/zero > "$1"
fi
`)
	writeCoverageFixtureCommand(t, filepath.Join(dir, "whisper-vad-speech-segments"), `
printf '%s\n' 'Detected 5 speech segments:
Speech segment 0: start = 10, end = 400
Speech segment 1: start = 600, end = 810
Speech segment 2: start = 1000, end = 1160
Speech segment 3: start = 1300, end = 1400
Speech segment 4: start = 1500, end = 1800'
`)
	first := coverageFixtureSegment(.1, 4, "Начнём с проверки архивов.")
	last := coverageFixtureSegment(16, 18, "Закончили. Проверка архивов прошла успешно.")
	const recovered = "Дубликаты удалим завтра."
	const disputed = "Это слышно."
	const guessed = "Ложное подтверждение."
	var full, raw, gained atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse ASR request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer req.MultipartForm.RemoveAll()
		if req.FormValue("detect_language") == "true" {
			_ = json.NewEncoder(w).Encode(whisperResponse{Language: "ru"})
			return
		}
		header := req.MultipartForm.File["file"][0]
		duration := wavPCM16MonoDuration(header.Size)
		reply := whisperResponse{Duration: duration, Task: "transcribe", Language: "ru"}
		if duration == 20 {
			full.Add(1)
			reply.Segments = []whisperSegment{first, last}
		} else {
			if req.FormValue("token_timestamps") != "true" || req.FormValue("no_timestamps") != "false" ||
				req.FormValue("prompt") != "" || req.FormValue("translate") != "false" {
				t.Errorf("unexpected crop request: %v", req.MultipartForm.Value)
			}
			isGained := strings.Contains(header.Filename, "-gain-")
			if isGained {
				gained.Add(1)
			} else {
				raw.Add(1)
			}
			var words string
			switch duration {
			case 2.6:
				words = recovered
			case 2.1:
				words = disputed
				if isGained {
					words = guessed
				}
			case 1.5:
				words = "Проверка архивов прошла успешно."
			default:
				t.Errorf("unexpected clip duration %.6fs", duration)
			}
			start, end := .25, duration-.25
			line := coverageFixtureSegment(start, end, words)
			line.Words = []whisperWord{{Word: words, Start: &start, End: &end}}
			if words == recovered {
				one, two := .80, 1.6
				line.Words = []whisperWord{
					{Word: " Ду", Start: &start, End: &start}, // whisper.cpp's first BPE piece may be a point.
					{Word: "бликаты", Start: &start, End: &one},
					{Word: " удалим", Start: &one, End: &two},
					{Word: " завтра", Start: &two, End: &end},
					{Word: "."},
				}
			}
			reply.Segments = []whisperSegment{line}
		}
		reply.Text = joinReportSegmentText(reply.Segments)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	opts := ProductionOptions(filepath.Join(dir, "whisper-server"), ProductionModelFile, ProductionSpeechGateFile, ffmpeg, nil)
	opts.ReportFullSpeechCoverage = true
	runner := &WhisperServerRunner{opts: opts, cmd: &exec.Cmd{}, baseURL: server.URL, client: server.Client()}
	result, err := runner.RunDetailed(t.Context(), filepath.Join(dir, "input.mp4"), filepath.Join(dir, "output.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{first.Text, "[00:00:06.000] " + recovered, last.Text,
		"[00:00:10.000–00:00:11.600] Обнаружена речь", "[00:00:15.000–00:00:16.000] Обнаружена речь"} {
		if strings.Count(result.Text, line) != 1 {
			t.Errorf("expected one occurrence of %q:\n%s", line, result.Text)
		}
	}
	for _, forbidden := range []string{disputed, guessed, "[00:00:06.000–00:00:08.100] Обнаружена речь"} {
		if strings.Contains(result.Text, forbidden) {
			t.Errorf("unexpected %q:\n%s", forbidden, result.Text)
		}
	}
	if strings.Count(result.Text, "Проверка архивов прошла успешно.") != 1 {
		t.Errorf("neighboring speech duplicated:\n%s", result.Text)
	}
	if full.Load() != 1 || raw.Load() != 3 || gained.Load() != 3 {
		t.Errorf("full / raw / gain requests = %d / %d / %d", full.Load(), raw.Load(), gained.Load())
	}
	if diag := result.Diagnostics; !diag.SpeechCoverageUnconfirmed || diag.SpeechGapRecoveryWindows != 3 || diag.SpeechGapRecoveredSegments != 1 {
		t.Errorf("unexpected recovery diagnostics: %+v", diag)
	}
}

func TestSpeechGapDoesNotCountAWholeWordWithOnlyAPointTimestamp(t *testing.T) {
	start, end := .25, 2.0
	segment := coverageFixtureSegment(start, end, "Просто догадка.")
	segment.Words = []whisperWord{
		{Word: " Просто", Start: &start, End: &start},
		{Word: " догадка", Start: &start, End: &end},
		{Word: "."},
	}
	response := whisperResponse{Duration: 2.25, Text: segment.Text, Segments: []whisperSegment{segment}}
	_, err := isolatedTailTokenSpan(response, response.Duration, end, 2, vadSpeechSegment{start, end}, true)
	if err == nil || !strings.Contains(err.Error(), "word without timed speech") {
		t.Fatalf("whole untimed word must be rejected, got %v", err)
	}
}
