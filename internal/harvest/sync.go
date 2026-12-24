package harvest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/runlock"
)

type SyncOptions struct {
	Chat       string
	StreamPath string
	StatePath  string
	MergedPath string

	History     HistoryOptions
	Reset       bool
	ResetMerged bool
	Now         func() time.Time
	Progress    func(SyncProgress)
}

type SyncResult struct {
	Chat       Chat
	Topic      *Topic
	Stats      HistoryStats
	State      SyncState
	StreamPath string
	StatePath  string
	MergedPath string
}

type SyncProgress struct {
	History    HistoryProgress
	State      SyncState
	StreamPath string
	StatePath  string
	MergedPath string
}

func RunSync(ctx context.Context, source HistorySource, opts SyncOptions) (result SyncResult, err error) {
	lock, err := runlock.AcquireResources(opts.StreamPath, opts.StatePath, opts.MergedPath)
	if err != nil {
		return result, err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	return runSync(ctx, source, opts)
}

func runSync(ctx context.Context, source HistorySource, opts SyncOptions) (SyncResult, error) {
	if source == nil {
		return SyncResult{}, fmt.Errorf("history source is required")
	}
	if opts.Chat == "" {
		return SyncResult{}, fmt.Errorf("chat is required")
	}
	if opts.StreamPath == "" {
		return SyncResult{}, fmt.Errorf("stream path is required")
	}
	if opts.StatePath == "" {
		return SyncResult{}, fmt.Errorf("state path is required")
	}
	journal, stage := incrementalPaths(opts.StatePath)
	resources := []string{opts.StreamPath, opts.StatePath, opts.MergedPath, journal, stage}
	for _, path := range []string{opts.StreamPath, opts.MergedPath} {
		if path != "" {
			marker, err := publicationMarker(path)
			if err != nil {
				return SyncResult{}, err
			}
			resources = append(resources, marker)
		}
	}
	overlap, err := runlock.PathsOverlap(resources...)
	if err != nil {
		return SyncResult{}, err
	}
	if overlap {
		return SyncResult{}, fmt.Errorf("stream, state, merged output and recovery files must differ")
	}
	for _, path := range []string{opts.StreamPath, opts.MergedPath} {
		if err := checkPublicationOwner(path, opts.StatePath); err != nil {
			return SyncResult{}, err
		}
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}

	state := SyncState{}
	staleIncrementalCheckpoint := false
	loaded, err := LoadSyncState(opts.StatePath)
	if err != nil {
		return SyncResult{}, err
	}
	if opts.Reset {
		if _, err := os.Lstat(journal); err == nil {
			return SyncResult{}, fmt.Errorf("resume the interrupted incremental sync before resetting the stream")
		} else if !errors.Is(err, os.ErrNotExist) {
			return SyncResult{}, err
		}
		opts.History.MinID = 0
	} else {
		if loaded.Records > 0 {
			info, err := os.Stat(opts.StreamPath)
			if err != nil {
				return SyncResult{}, fmt.Errorf("checkpoint has records but stream is unavailable: %w", err)
			}
			if !info.Mode().IsRegular() || info.Size() == 0 {
				return SyncResult{}, fmt.Errorf("checkpoint has records but stream is empty or not a regular file: %s", opts.StreamPath)
			}
		}
		state = loaded
		if opts.History.All {
			if state.Backfill == nil || !state.Backfill.Active {
				return SyncResult{}, fmt.Errorf("full history sync requires --reset unless an incomplete backfill exists")
			}
			opts.History.StartOffsetID = state.Backfill.NextOffsetID
		} else {
			if state.Backfill != nil && state.Backfill.Active {
				return SyncResult{}, fmt.Errorf("incremental sync is blocked by an incomplete full backfill; resume with --all or restart with --all --reset")
			}
			staleIncrementalCheckpoint = hasStaleIncrementalCheckpoint(state)
			opts.History.MinID = incrementalMinID(state, staleIncrementalCheckpoint)
		}
	}
	if opts.ResetMerged && !opts.Reset {
		return SyncResult{}, fmt.Errorf("--reset-merged requires --reset")
	}
	if !opts.History.All && !opts.Reset {
		if !opts.History.Start.IsZero() {
			opts.History.MinID = 0
		}
		return runIncrementalSync(ctx, source, opts, state, staleIncrementalCheckpoint, now)
	}
	if opts.History.All {
		state = initBackfillState(state, opts.History, opts.Reset, now())
	}

	if err := beginPublication(opts.StatePath, opts.StreamPath, opts.MergedPath); err != nil {
		return SyncResult{}, err
	}
	streamEncoder, streamFile, err := OpenJSONL(opts.StreamPath, !opts.Reset)
	if err != nil {
		return SyncResult{}, err
	}
	defer streamFile.Close()

	var mergedEncoder interface{ Encode(any) error }
	var mergedFile *os.File
	if opts.MergedPath != "" {
		mergedEncoder, mergedFile, err = OpenJSONL(opts.MergedPath, !opts.ResetMerged)
		if err != nil {
			return SyncResult{}, err
		}
		defer mergedFile.Close()
	}

	baseBackfillRecords := 0
	baseBackfillBatches := 0
	if state.Backfill != nil && !opts.Reset {
		baseBackfillRecords = state.Backfill.Records
		baseBackfillBatches = state.Backfill.Batches
	}
	originalProgress := opts.History.Progress
	if opts.History.All {
		opts.History.Progress = func(progress HistoryProgress) error {
			if err := syncFiles(streamFile, mergedFile); err != nil {
				return err
			}
			nowValue := now().UTC()
			state.LastSyncAt = nowValue
			state.Backfill = updateBackfillState(state.Backfill, progress, baseBackfillRecords, baseBackfillBatches, nowValue)
			state.Records = state.Backfill.Records
			if state.Backfill.Complete {
				state.LastID = state.Backfill.LatestID
			}
			if err := SaveSyncState(opts.StatePath, state); err != nil {
				return err
			}
			if opts.Progress != nil {
				opts.Progress(SyncProgress{
					History:    progress,
					State:      state,
					StreamPath: opts.StreamPath,
					StatePath:  opts.StatePath,
					MergedPath: opts.MergedPath,
				})
			}
			if originalProgress != nil {
				return originalProgress(progress)
			}
			return nil
		}
	}

	history := opts.History
	// Sync is exhaustive; record budgets belong to preview dumps, never cursors.
	history.All, history.Limit, history.MaxBatches = true, 0, 0
	chat, stats, err := source.DumpHistory(ctx, opts.Chat, history, func(record MessageRecord) error {
		if err := streamEncoder.Encode(record); err != nil {
			return err
		}
		if mergedEncoder != nil {
			if err := mergedEncoder.Encode(record); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return SyncResult{}, err
	}
	if !stats.Complete {
		return SyncResult{}, fmt.Errorf("history scan incomplete; checkpoint not advanced")
	}
	if err := syncFiles(streamFile, mergedFile); err != nil {
		return SyncResult{}, err
	}

	state.Chat = chat
	if opts.History.TopicID > 0 {
		state.Topic = &Topic{ID: opts.History.TopicID, Title: opts.History.TopicTitle}
	}
	state.LastSyncAt = now().UTC()
	if opts.History.All {
		if state.Backfill == nil || state.Backfill.Batches == baseBackfillBatches {
			state.Backfill = updateBackfillState(state.Backfill, HistoryProgress{
				Records:      stats.Records,
				FirstID:      stats.FirstID,
				LastID:       stats.LastID,
				Batches:      stats.Batches,
				NextOffsetID: stats.FirstID,
				Done:         stats.Complete,
				FloodWaits:   stats.FloodWaits,
			}, baseBackfillRecords, baseBackfillBatches, state.LastSyncAt)
		}
		state.Records = state.Backfill.Records
		if state.Backfill.Complete {
			state.LastID = state.Backfill.LatestID
		}
	} else {
		if staleIncrementalCheckpoint {
			state.LastID = recoveredIncrementalLastID(stats, chat, opts.History.MinID)
		} else if stats.LastID > state.LastID || opts.Reset {
			state.LastID = stats.LastID
		}
		if opts.Reset {
			state.Records = stats.Records
		} else {
			state.Records += stats.Records
		}
	}
	if err := SaveSyncState(opts.StatePath, state); err != nil {
		return SyncResult{}, err
	}
	if err := finishPublication(opts.StreamPath, opts.MergedPath); err != nil {
		return SyncResult{}, err
	}
	return SyncResult{
		Chat:       chat,
		Topic:      state.Topic,
		Stats:      stats,
		State:      state,
		StreamPath: opts.StreamPath,
		StatePath:  opts.StatePath,
		MergedPath: opts.MergedPath,
	}, nil
}

func hasStaleIncrementalCheckpoint(state SyncState) bool {
	return state.LastID > 0 && state.Chat.TopMessageID > 0 && state.LastID > state.Chat.TopMessageID
}

func incrementalMinID(state SyncState, staleCheckpoint bool) int {
	if !staleCheckpoint {
		return state.LastID
	}
	if state.Backfill != nil && state.Backfill.Complete && state.Backfill.LatestID > 0 && state.Backfill.LatestID <= state.Chat.TopMessageID {
		return state.Backfill.LatestID
	}
	return 0
}

func recoveredIncrementalLastID(stats HistoryStats, chat Chat, minID int) int {
	if stats.LastID > 0 {
		return stats.LastID
	}
	if chat.TopMessageID > 0 {
		return chat.TopMessageID
	}
	return minID
}

func initBackfillState(state SyncState, history HistoryOptions, reset bool, now time.Time) SyncState {
	if reset || state.Backfill == nil {
		state.Backfill = &Backfill{
			Active:       true,
			StartedAt:    now.UTC(),
			UpdatedAt:    now.UTC(),
			NextOffsetID: history.StartOffsetID,
		}
		return state
	}
	state.Backfill.Active = true
	state.Backfill.Complete = false
	state.Backfill.CompletedAt = time.Time{}
	state.Backfill.UpdatedAt = now.UTC()
	return state
}

func updateBackfillState(backfill *Backfill, progress HistoryProgress, baseRecords int, baseBatches int, now time.Time) *Backfill {
	if backfill == nil {
		backfill = &Backfill{Active: true, StartedAt: now.UTC()}
	}
	backfill.UpdatedAt = now.UTC()
	backfill.NextOffsetID = progress.NextOffsetID
	backfill.Records = baseRecords + progress.Records
	backfill.Batches = baseBatches + progress.Batches
	if progress.LastID > backfill.LatestID {
		backfill.LatestID = progress.LastID
	}
	if progress.FirstID > 0 {
		backfill.OldestID = progress.FirstID
	}
	backfill.Complete = progress.Done
	backfill.Active = !progress.Done
	if progress.Done {
		backfill.CompletedAt = now.UTC()
	}
	return backfill
}

func syncFiles(files ...*os.File) error {
	for _, file := range files {
		if file == nil {
			continue
		}
		if err := file.Sync(); err != nil {
			return fmt.Errorf("sync output file: %w", err)
		}
	}
	return nil
}
