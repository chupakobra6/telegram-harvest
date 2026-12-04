package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/config"
	"github.com/chupakobra6/telegram-harvest/internal/mtproto"
)

const (
	arinaWebViewUsage      = "telegram-harvest --profile main arina-webview -- /absolute/consumer [args...]"
	arinaWebViewBudget     = 50 * time.Second
	arinaWebViewCloseGrace = 3 * time.Second
)

func runArinaWebView(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, "usage:", arinaWebViewUsage)
		return nil
	}
	if len(args) < 2 || args[0] != "--" || !filepath.IsAbs(args[1]) {
		return fmt.Errorf("usage: %s", arinaWebViewUsage)
	}
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signals, arinaWebViewBudget)
	defer cancel()
	return handoffArinaWebView(ctx, args[1:], func(ctx context.Context) (string, error) {
		var raw string
		err := withReadRuntimeLock(cfg, func() error {
			requestCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
			defer cancel()
			var launchErr error
			err := client.RunAuthorized(requestCtx, func(ctx context.Context, session *mtproto.Session) error {
				raw, launchErr = session.RequestArinaWebView(ctx)
				return launchErr
			})
			if launchErr != nil {
				return launchErr
			}
			if err != nil {
				return errors.New("cannot use the authorized main Telegram session for Arina WebView")
			}
			return nil
		})
		return raw, err
	})
}

func handoffArinaWebView(ctx context.Context, consumer []string, request func(context.Context) (string, error)) (resultErr error) {
	info, err := os.Stat(consumer[0])
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return errors.New("the Arina WebView consumer must be an executable file")
	}
	// With SIGCHLD ignored the kernel could reap the group leader itself.
	if signal.Ignored(syscall.SIGCHLD) {
		return errors.New("cannot protect the Arina WebView process group with SIGCHLD ignored")
	}
	if err := arinaWebViewStopError(ctx); err != nil {
		return err
	}
	raw, err := request(ctx)
	if stopErr := arinaWebViewStopError(ctx); stopErr != nil {
		return stopErr
	}
	if err != nil {
		return err
	}
	if raw == "" {
		return errors.New("no Arina WebView launch to hand off")
	}
	// Keep an unreaped process as group leader. Its PID cannot be reused
	// between the consumer's exit and cleanup, even if it exits before its children.
	anchor := exec.Command("/bin/sleep", "60")
	anchor.Env = []string{}
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := anchor.Start(); err != nil {
		return errors.New("cannot start the Arina WebView process group")
	}
	group := anchor.Process.Pid
	defer func() {
		if err := syscall.Kill(-group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			resultErr = errors.Join(resultErr, errors.New("cannot clean up the Arina WebView process group"))
			_ = anchor.Process.Kill()
		}
		_ = anchor.Wait()
	}()

	cmd := exec.CommandContext(ctx, consumer[0], consumer[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: group}
	cmd.WaitDelay = time.Second
	cmd.Cancel = func() error {
		if err := syscall.Kill(-group, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		time.Sleep(arinaWebViewCloseGrace)
		if err := syscall.Kill(-group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.Stdin = strings.NewReader(raw)
	cmd.Env = []string{}
	for _, key := range []string{"HOME", "PATH", "TMPDIR", "LANG", "LC_ALL", "XDG_CACHE_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	// Never forward the consumer's stdout/stderr. Even an accidental echo or
	// diagnostic containing stdin would disclose the Telegram credential.
	if err := cmd.Run(); err != nil {
		if stopErr := arinaWebViewStopError(ctx); stopErr != nil {
			return stopErr
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return fmt.Errorf("the Arina WebView consumer exited with status %d", exit.ExitCode())
		}
		return errors.New("cannot run the Arina WebView consumer")
	}
	return nil
}

func arinaWebViewStopError(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return errors.New("time limit exceeded for Arina WebView")
	}
	if ctx.Err() != nil {
		return errors.New("canceled Arina WebView")
	}
	return nil
}
