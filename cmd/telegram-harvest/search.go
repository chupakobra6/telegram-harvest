package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/chupakobra6/telegram-harvest/internal/config"
	"github.com/chupakobra6/telegram-harvest/internal/harvest"
)

func runSearch(cfg config.Config, args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(out)
	var opts harvest.SearchOptions
	since := fs.String("since", "", "lower date bound, YYYY-MM-DD (Moscow) or RFC3339")
	fs.BoolVar(&opts.Context, "context", false, "include one neighboring message on each side in the same topic")
	fs.BoolVar(&opts.Revisions, "revisions", false, "only match latest records marked revision")
	fs.BoolVar(&opts.Full, "full", false, "return complete message text instead of excerpts")
	index := fs.Bool("index", false, "reuse private local position indexes for these inputs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return fmt.Errorf("search requires explicit JSONL paths")
	}
	var err error
	if opts.Since, err = parseCompactSince(*since); err != nil {
		return err
	}
	if *index {
		dir, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		opts.CacheDir = filepath.Join(dir, "telegram-harvest", "search-v1")
	}
	for _, p := range fs.Args() {
		opts.Paths = append(opts.Paths, resolveOutputPath(cfg.StateDir, p))
	}
	raw, err := io.ReadAll(io.LimitReader(in, 4097))
	if err != nil {
		return err
	}
	if len(raw) > 4096 {
		return fmt.Errorf("search phrase exceeds 4096 bytes")
	}
	opts.Query = strings.TrimRight(string(raw), "\r\n")
	hits, err := harvest.Search(opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(hits)
}
