package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/config"
	"github.com/chupakobra6/telegram-harvest/internal/mtproto"
)

func runArinaPicture(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	const usage = "usage: telegram-harvest --profile main arina-description-picture --png FILE [--apply PREVIEW_SHA256]"
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, usage)
		return nil
	}
	if (len(args) != 2 && len(args) != 4) || args[0] != "--png" {
		return errors.New(usage)
	}
	apply := ""
	if len(args) == 4 {
		b, e := hex.DecodeString(args[3])
		if args[2] != "--apply" || e != nil || len(b) != 32 {
			return errors.New(usage)
		}
		apply = args[3]
	}
	f, e := os.Open(args[1])
	if e != nil {
		return errors.New("cannot open PNG")
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, (10<<20)+1))
	if e != nil {
		return errors.New("cannot read PNG")
	}
	if err := mtproto.ValidateArinaPicture(data); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return withReadRuntimeLock(cfg, func() error {
		var failure error
		err := client.RunAuthorized(ctx, func(ctx context.Context, s *mtproto.Session) error {
			result, err := s.ArinaPicture(ctx, data, filepath.Join(cfg.StateDir, "arina-picture.json"), apply)
			failure = err
			if result.Preview != "" {
				if e := json.NewEncoder(out).Encode(result); e != nil {
					failure = errors.New("cannot write picture status")
				}
			}
			return failure
		})
		if failure != nil {
			return failure
		}
		if err != nil {
			return errors.New("cannot use main session for picture operation")
		}
		return nil
	})
}
