package harvest

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/runlock"
)

type SearchOptions struct {
	Paths                    []string
	Query, CacheDir          string
	Since                    time.Time
	Context, Revisions, Full bool
}

type SearchHit struct {
	Peer     string    `json:"peer"`
	Chat     int64     `json:"chat_id"`
	ID       int       `json:"message_id"`
	Topic    int       `json:"topic_id,omitempty"`
	Date     time.Time `json:"date"`
	Sender   string    `json:"sender"`
	Text     string    `json:"text"`
	Revision bool      `json:"revision,omitempty"`
	Neighbor bool      `json:"neighbor,omitempty"`
}

type searchRow struct {
	Key                        messageKey
	Topic                      int
	Stamp                      int64
	Start, End                 int
	Revision, Service, Escaped bool
}
type searchIndex struct {
	Size   int
	Digest [32]byte
	Rows   []searchRow
}

// Store positions only. Revalidate the entire indexed prefix before reuse.
func searchRows(path, dir string, data []byte) ([]searchRow, error) {
	var idx searchIndex
	var cache string
	if dir != "" {
		cache = filepath.Join(dir, fmt.Sprintf("%x.gob", sha256.Sum256([]byte(path))))
		if raw, err := os.ReadFile(cache); err == nil && len(raw) >= 32 && sha256.Sum256(raw[32:]) == [32]byte(raw[:32]) {
			if gob.NewDecoder(bytes.NewReader(raw[32:])).Decode(&idx) != nil || idx.Size < 0 || idx.Size > len(data) || idx.Digest != sha256.Sum256(data[:idx.Size]) {
				idx = searchIndex{}
			} else if idx.Size == len(data) {
				return idx.Rows, nil
			}
		}
	}
	for pos := idx.Size; pos < len(data); {
		n := bytes.IndexByte(data[pos:], '\n')
		if n < 0 {
			return nil, fmt.Errorf("unfinished JSONL at byte %d", pos)
		}
		end := pos + n
		var r MessageRecord
		if json.Unmarshal(data[pos:end], &r) != nil || r.Source != "telegram" || r.Chat.Type == "" || r.Chat.ID == 0 || r.MessageID <= 0 || r.Date.IsZero() {
			return nil, fmt.Errorf("expected Harvest message at byte %d", pos)
		}
		topic := r.ThreadTopMessageID
		if r.Topic != nil && r.Topic.ID > 0 {
			topic = r.Topic.ID
		}
		idx.Rows = append(idx.Rows, searchRow{
			Key: keyOf(r), Topic: topic, Stamp: r.Date.Unix(), Start: pos, End: end, Revision: r.Revision, Service: r.Kind == "service",
			Escaped: bytes.Contains(data[pos:end], []byte(`\u`)) || bytes.Contains(data[pos:end], []byte(`\/`)),
		})
		pos = end + 1
	}
	if dir != "" {
		idx.Size, idx.Digest = len(data), sha256.Sum256(data)
		var buf bytes.Buffer
		if err := gob.NewEncoder(&buf).Encode(idx); err != nil {
			return nil, err
		}
		sum := sha256.Sum256(buf.Bytes())
		if err := writePrivateAtomic(cache, append(sum[:], buf.Bytes()...)); err != nil {
			return nil, err
		}
	}
	return idx.Rows, nil
}

func Search(opts SearchOptions) (hits []SearchHit, err error) {
	if len(opts.Paths) == 0 || strings.TrimSpace(opts.Query) == "" {
		return nil, fmt.Errorf("search requires JSONL paths and a non-empty phrase on stdin")
	}
	if opts.CacheDir != "" {
		if err := os.MkdirAll(opts.CacheDir, 0700); err != nil {
			return nil, err
		}
		info, err := os.Lstat(opts.CacheDir)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return nil, fmt.Errorf("search cache must be a private directory")
		}
	}
	lock, err := runlock.AcquireResources(opts.Paths...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	type ref struct {
		searchRow
		data []byte
	}
	latest := map[messageKey]ref{}
	for i, path := range opts.Paths {
		path, err := runlock.CanonicalPath(path)
		if err != nil {
			return nil, err
		}
		if err := EnsurePublished(path); err != nil {
			return nil, err
		}
		if strings.HasSuffix(path, ".incremental.jsonl") || !strings.HasSuffix(path, ".jsonl") {
			return nil, fmt.Errorf("input %d must be a published JSONL", i+1)
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("input %d must be a regular file", i+1)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		rows, err := searchRows(path, opts.CacheDir, data)
		if err != nil {
			return nil, fmt.Errorf("input %d: %w", i+1, err)
		}
		for _, row := range rows {
			if row.Start < 0 || row.End < row.Start || row.End > len(data) {
				return nil, fmt.Errorf("invalid search index offset")
			}
			latest[row.Key] = ref{row, data[row.Start:row.End]}
		}
	}
	needle := []byte(opts.Query)
	escaped := strings.ContainsAny(opts.Query, "\\\"\n\t\r\b\f")
	matches := func(r ref) bool {
		if opts.Revisions && !r.Revision || time.Unix(r.Stamp, 0).Before(opts.Since) {
			return false
		}
		// JSON escapes can split a literal match. Check decoded text below.
		return escaped || r.Escaped || bytes.Contains(r.data, needle)
	}
	rows := make([]ref, 0, len(latest))
	for _, r := range latest {
		if !r.Service && (opts.Context || matches(r)) {
			rows = append(rows, r)
		}
	}
	slices.SortFunc(rows, func(a, b ref) int {
		return cmp.Or(
			cmp.Compare(a.Key.Peer, b.Key.Peer), cmp.Compare(a.Key.Chat, b.Key.Chat),
			cmp.Compare(a.Topic, b.Topic), cmp.Compare(a.Stamp, b.Stamp), cmp.Compare(a.Key.ID, b.Key.ID),
		)
	})
	selected := map[int]bool{}
	for i, r := range rows {
		if opts.Context && !matches(r) {
			continue
		}
		var m MessageRecord
		if err := json.Unmarshal(r.data, &m); err != nil {
			return nil, err
		}
		if !strings.Contains(m.Text, opts.Query) {
			continue
		}
		selected[i] = true
		if opts.Context {
			for _, j := range []int{i - 1, i + 1} {
				if j >= 0 && j < len(rows) && rows[j].Key.Peer == r.Key.Peer && rows[j].Key.Chat == r.Key.Chat && rows[j].Topic == r.Topic && !selected[j] {
					selected[j] = false
				}
			}
		}
	}
	hits = []SearchHit{}
	for i, r := range rows {
		match, ok := selected[i]
		if !ok {
			continue
		}
		var m MessageRecord
		if err := json.Unmarshal(r.data, &m); err != nil {
			return nil, err
		}
		if !opts.Full {
			if match {
				m.Text = searchExcerpt(m.Text, opts.Query)
			} else {
				m.Text = truncateRunes(m.Text, 240)
			}
		}
		hits = append(hits, SearchHit{r.Key.Peer, r.Key.Chat, r.Key.ID, r.Topic, m.Date, displaySender(m.Sender), m.Text, m.Revision, !match})
	}
	return hits, nil
}

// Keep the first literal hit visible even in a long post.
func searchExcerpt(text, query string) string {
	i := strings.Index(text, query)
	before := []rune(text[:i])
	if len(before) > 120 {
		before = append([]rune("…"), before[len(before)-120:]...)
	}
	return string(before) + query + truncateRunes(text[i+len(query):], 120)
}
