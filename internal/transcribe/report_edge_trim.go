package transcribe

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strings"
)

const (
	reportPCMRate       = 16000
	reportPCMSampleSize = 2
	// Retain a full second around both actual signal and detected speech.
	reportEdgeContextSamples = reportPCMRate
)

type reportWAVPCM struct {
	offset  int64
	samples int64
}

type reportAudioSource struct {
	path     string
	duration float64
}

func (pcm reportWAVPCM) seconds() float64 {
	return float64(pcm.samples) / reportPCMRate
}

func readReportWAVPCM(path string) (reportWAVPCM, error) {
	file, err := os.Open(path)
	if err != nil {
		return reportWAVPCM{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return reportWAVPCM{}, err
	}

	// Inspect RIFF chunks, not a fixed 44-byte header. FFmpeg normally
	// inserts a LIST chunk before the PCM data.
	var header [12]byte
	if info.Size() < int64(len(header)) {
		return reportWAVPCM{}, nil
	}
	if _, err := file.ReadAt(header[:], 0); err != nil {
		return reportWAVPCM{}, err
	}
	little := binary.LittleEndian
	if string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" ||
		int64(little.Uint32(header[4:8]))+8 != info.Size() {
		return reportWAVPCM{}, nil
	}
	formatOK := false
	var pcm reportWAVPCM
	var chunk [8]byte
	offset := int64(len(header))
	for offset+int64(len(chunk)) <= info.Size() {
		if _, err := file.ReadAt(chunk[:], offset); err != nil {
			return reportWAVPCM{}, err
		}
		size := int64(little.Uint32(chunk[4:]))
		payload := offset + int64(len(chunk))
		offset = payload + size + size%2
		if offset > info.Size() {
			return reportWAVPCM{}, nil
		}
		switch string(chunk[:4]) {
		case "fmt ":
			var format [16]byte
			if formatOK || size < int64(len(format)) {
				return reportWAVPCM{}, nil
			}
			if _, err := file.ReadAt(format[:], payload); err != nil {
				return reportWAVPCM{}, err
			}
			if little.Uint16(format[:2]) != 1 || little.Uint16(format[2:4]) != 1 ||
				little.Uint32(format[4:8]) != reportPCMRate || little.Uint32(format[8:12]) != reportPCMRate*reportPCMSampleSize ||
				little.Uint16(format[12:14]) != reportPCMSampleSize || little.Uint16(format[14:]) != 16 {
				return reportWAVPCM{}, nil
			}
			formatOK = true
		case "data":
			if pcm.offset != 0 || size == 0 || size%reportPCMSampleSize != 0 {
				return reportWAVPCM{}, nil
			}
			pcm = reportWAVPCM{offset: payload, samples: size / reportPCMSampleSize}
		}
	}
	if !formatOK || offset != info.Size() {
		return reportWAVPCM{}, nil
	}
	return pcm, nil
}

// reportQuietEdge counts consecutive zero PCM samples from one edge;
// it never performs any classification or removal within the audio.
func reportQuietEdge(ctx context.Context, file *os.File, pcm reportWAVPCM, limit int64, trailing bool) (int64, error) {
	var raw, zero [64 << 10]byte
	var scanned int64
	for scanned < limit {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n := min(int64(len(raw))/reportPCMSampleSize, limit-scanned)
		start := scanned
		if trailing {
			start = pcm.samples - scanned - n
		}
		block := raw[:n*reportPCMSampleSize]
		if _, err := file.ReadAt(block, pcm.offset+start*reportPCMSampleSize); err != nil {
			return 0, err
		}
		if !bytes.Equal(block, zero[:len(block)]) {
			for i := int64(0); i < n; i++ {
				at := i
				if trailing {
					at = n - i - 1
				}
				at *= reportPCMSampleSize
				if block[at] != 0 || block[at+1] != 0 {
					return scanned + i, nil
				}
			}
		}
		scanned += n
	}
	return scanned, nil
}

func prepareReportWAV(ctx context.Context, opts Options, wavPath, tempDir string, pcm reportWAVPCM, base adaptiveAudioPreparation) (adaptiveAudioPreparation, error) {
	base.lastSpeechEnd = base.sourceSpeech[len(base.sourceSpeech)-1].end
	base.reportEdgeTrim = &ReportEdgeTrimDiagnostics{PCMVerified: pcm.samples > 0}
	if pcm.samples == 0 {
		// If there is no evidence about the PCM, retaining the whole WAV is safe.
		return base, nil
	}
	file, err := os.Open(wavPath)
	if err != nil {
		return adaptiveAudioPreparation{}, fmt.Errorf("open report WAV for edge analysis: %w", err)
	}
	defer file.Close()
	// Only inspect outside Silero's bounds, and round in the direction
	// that protects the speech. A VAD miss cannot override the PCM guard.
	firstSpeech := min(pcm.samples, int64(math.Floor(base.sourceSpeech[0].start*reportPCMRate)))
	lastSpeech := min(pcm.samples, int64(math.Ceil(base.lastSpeechEnd*reportPCMRate)))
	leading, err := reportQuietEdge(ctx, file, pcm, firstSpeech, false)
	if err != nil {
		return adaptiveAudioPreparation{}, fmt.Errorf("analyze leading report WAV samples: %w", err)
	}
	trailing, err := reportQuietEdge(ctx, file, pcm, pcm.samples-lastSpeech, true)
	if err != nil {
		return adaptiveAudioPreparation{}, fmt.Errorf("analyze trailing report WAV samples: %w", err)
	}
	leading = max(0, leading-reportEdgeContextSamples)
	trailing = max(0, trailing-reportEdgeContextSamples)
	if leading == 0 && trailing == 0 {
		return base, nil
	}
	trimmed, cleanup, err := temporaryWAV(tempDir, ".asr-report-edges-*.wav")
	if err != nil {
		return adaptiveAudioPreparation{}, err
	}
	if err := trimReportWAVSamples(ctx, opts, wavPath, trimmed, leading, pcm.samples-trailing); err != nil {
		cleanup()
		return adaptiveAudioPreparation{}, err
	}
	kept, err := readReportWAVPCM(trimmed)
	if err != nil || kept.samples != pcm.samples-leading-trailing {
		cleanup()
		return adaptiveAudioPreparation{}, fmt.Errorf("report WAV trim did not preserve the requested sample count: got %d, want %d (read: %v)", kept.samples, pcm.samples-leading-trailing, err)
	}
	base.path, base.cleanup = trimmed, cleanup
	base.duration = kept.seconds()
	base.leadingSpeechOffset = float64(leading) / reportPCMRate
	base.lastSpeechEnd -= base.leadingSpeechOffset
	base.reportEdgeTrim.LeadingSeconds = base.leadingSpeechOffset
	base.reportEdgeTrim.TrailingSeconds = float64(trailing) / reportPCMRate
	return base, nil
}

func trimReportWAVSamples(ctx context.Context, opts Options, input, output string, start, end int64) error {
	ffmpeg := strings.TrimSpace(opts.FFmpegCommand)
	if ffmpeg == "" {
		ffmpeg = DefaultFFmpegCommand
	}
	filter := fmt.Sprintf("atrim=start_sample=%d:end_sample=%d", start, end)
	args := []string{"-hide_banner", "-loglevel", "error", "-y", "-xerror", "-err_detect", "explode",
		"-i", input, "-af", filter, "-c:a", "pcm_s16le", output}
	detail, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("trim report WAV edges: %w: %s", err, trimDetail(string(detail)))
	}
	if strings.TrimSpace(string(detail)) != "" {
		return fmt.Errorf("trim report WAV edges: %s", trimDetail(string(detail)))
	}
	return nil
}
