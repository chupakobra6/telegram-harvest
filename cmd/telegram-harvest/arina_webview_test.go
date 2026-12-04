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
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const syntheticArinaLaunch = "https://example.invalid/#tgWebAppData=synthetic-fixture-only"

func TestArinaWebViewCLIRejectsWrongProfileAndMissingConsumer(t *testing.T) {
	env := map[string]string{"HOME": t.TempDir(), "TG_HARVEST_DAILY_APP_ID": "", "TG_HARVEST_DAILY_APP_HASH": ""}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--profile", "study", "arina-webview", "--", "/bin/true"}, "only for profile main"},
		{[]string{"--profile", "main", "arina-webview"}, "usage:"},
		{[]string{"--profile", "main", "arina-webview", "--", "relative/program"}, "usage:"},
		{[]string{"--profile", "main", "arina-webview", "--", "/no/such/consumer"}, "must be an executable file"},
	} {
		code, stdout, stderr := runCommand(t, tc.args, env)
		if code != 1 || stdout != "" || !strings.Contains(stderr, tc.want) {
			t.Fatalf("unexpected CLI result %d: %s %s", code, stdout, stderr)
		}
	}
	profile, args, err := extractProfileArg([]string{"--profile", "main", "arina-webview", "--", "/bin/true", "--profile", "child"})
	if err != nil || profile != "main" || !reflect.DeepEqual(args, []string{"arina-webview", "--", "/bin/true", "--profile", "child"}) {
		t.Fatal("consumer arguments were parsed as Harvest options")
	}
}

func TestArinaWebViewHandoffStartsOnlyAuthorizedConsumerAndDiscardsEcho(t *testing.T) {
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "consumer-started")
	helper := []string{os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--"}
	consumer := append(append([]string(nil), helper...), "child", marker)
	for _, reason := range []string{"wrong self", "wrong origin", "API denied"} {
		refused := errors.New(reason)
		if err := handoffArinaWebView(ctx, consumer, func(context.Context) (string, error) {
			return syntheticArinaLaunch, refused
		}); !errors.Is(err, refused) {
			t.Fatalf("refusal did not propagate: %v", err)
		}
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("consumer started on a refused launch")
		}
	}
	for _, mode := range []string{"child", "child-error"} {
		if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, helper[0], append(helper[1:], "parent", mode, marker)...)
		cmd.Env = append(os.Environ(), "TG_HARVEST_DAILY_APP_HASH=synthetic-test-secret")
		log, err := cmd.CombinedOutput()
		if mode == "child" && err != nil || mode == "child-error" && (err == nil || !strings.Contains(string(log), "status 7")) {
			t.Fatalf("unexpected consumer result for %s: %v (%q)", mode, err, log)
		}
		if strings.Contains(string(log), syntheticArinaLaunch) || strings.Contains(string(log), "synthetic-test-secret") {
			t.Fatal("credential or Harvest environment reached public output")
		}
		if seen, err := os.ReadFile(marker); err != nil || string(seen) != "read exact stdin" {
			t.Fatal("explicit consumer did not receive expected stdin or received Harvest environment")
		}
	}
}

func TestArinaWebViewDeadlineStopsOwnedProcessGroup(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(context.Canceled)
	base := filepath.Join(t.TempDir(), "child")
	consumer := []string{os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", "child-block", base}
	done := make(chan error, 1)
	go func() {
		done <- handoffArinaWebView(ctx, consumer, func(context.Context) (string, error) {
			return syntheticArinaLaunch, nil
		})
	}()

	deadline := time.After(8 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
ready:
	for {
		select {
		case <-ticker.C:
			if _, err := os.Stat(base + ".ready"); err == nil {
				break ready
			}
		case err := <-done:
			t.Fatalf("consumer exited before readiness: %v", err)
		case <-deadline:
			cancel(context.Canceled)
			<-done
			t.Fatal("consumer did not become ready")
		}
	}
	cancel(context.DeadlineExceeded)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "time limit exceeded") {
			t.Fatalf("deadline did not fail the handoff: %v", err)
		}
	case <-time.After(arinaWebViewCloseGrace + 4*time.Second):
		t.Fatal("owned process group did not stop")
	}
	if _, err := os.Stat(base + ".closed"); err != nil {
		t.Fatal("nested consumer did not get a chance to close on SIGTERM")
	}
}

func TestArinaWebViewExpiredDeadlineDoesNotRequestLaunch(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	consumer := []string{os.Args[0]}
	err := handoffArinaWebView(ctx, consumer, func(context.Context) (string, error) {
		t.Fatal("expired handoff requested a new WebView")
		return "", nil
	})
	if err == nil || !strings.Contains(err.Error(), "time limit exceeded") {
		t.Fatalf("expired time limit returned %v", err)
	}
}

func TestArinaWebViewCleansDescendantsAfterEarlyExit(t *testing.T) {
	sibling := exec.Command("/bin/sleep", "60")
	sibling.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sibling.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sibling.Process.Kill()
		_ = sibling.Wait()
	}()

	for _, status := range []int{0, 7} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			marker := filepath.Join(t.TempDir(), "orphan-ready")
			consumer := []string{os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", "child-leaves-worker", marker, strconv.Itoa(status)}
			err := handoffArinaWebView(ctx, consumer, func(context.Context) (string, error) {
				return syntheticArinaLaunch, nil
			})
			if status == 0 && err != nil || status != 0 && (err == nil || !strings.Contains(err.Error(), "status 7")) {
				t.Fatalf("not the consumer's exit result: %v", err)
			}
			pid, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal("descendant did not start before the consumer exited")
			}
			for {
				output, err := exec.Command("/bin/ps", "-o", "state=", "-p", string(pid)).Output()
				// An orphan may briefly be a zombie until the OS reaps it.
				if state := strings.TrimSpace(string(output)); strings.HasPrefix(state, "Z") || (err != nil && state == "") {
					break
				}
				if ctx.Err() != nil {
					t.Fatalf("left a live consumer descendant after exit %d", status)
				}
				time.Sleep(5 * time.Millisecond)
			}
			if err := sibling.Process.Signal(syscall.Signal(0)); err != nil {
				t.Fatal("cleanup affected a different process group")
			}
		})
	}
}

func TestArinaWebViewRefusesUnreapableGroupLeader(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", "ignore-child-exit")
	if err := cmd.Run(); err != nil {
		t.Fatal("an unsafe SIGCHLD disposition reached the launch request")
	}
}

func TestArinaWebViewHandoffProcess(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	switch os.Args[3] {
	case "ignore-child-exit":
		signal.Ignore(syscall.SIGCHLD)
		err := handoffArinaWebView(context.Background(), []string{os.Args[0]}, func(context.Context) (string, error) {
			os.Exit(9)
			return "", nil
		})
		if err == nil || !strings.Contains(err.Error(), "SIGCHLD ignored") {
			os.Exit(8)
		}
		os.Exit(0)
	case "parent":
		child := []string{os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", os.Args[4], os.Args[5]}
		if err := handoffArinaWebView(context.Background(), child, func(context.Context) (string, error) {
			return syntheticArinaLaunch, nil
		}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "child-leaves-worker":
		raw, err := io.ReadAll(os.Stdin)
		if err != nil || string(raw) != syntheticArinaLaunch {
			os.Exit(5)
		}
		worker := exec.Command(os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", "orphan-worker", os.Args[4])
		if err := worker.Start(); err != nil {
			os.Exit(8)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(os.Args[4]); err == nil {
				code, _ := strconv.Atoi(os.Args[5])
				os.Exit(code)
			}
			time.Sleep(5 * time.Millisecond)
		}
		os.Exit(8)
	case "orphan-worker":
		if err := os.WriteFile(os.Args[4], []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(8)
		}
		for range time.NewTicker(time.Second).C {
		}
	case "child-block":
		signal.Ignore(syscall.SIGTERM)
		grandchild := exec.Command(os.Args[0], "-test.run=^TestArinaWebViewHandoffProcess$", "--", "grandchild", os.Args[4])
		if err := grandchild.Run(); err != nil {
			os.Exit(8)
		}
		// Simulate an uncooperative child that stays alive after its worker closes.
		for range time.NewTicker(time.Second).C {
		}
	case "grandchild":
		stop := make(chan os.Signal, 1)
		signal.Notify(stop, syscall.SIGTERM)
		if err := os.WriteFile(os.Args[4]+".ready", nil, 0o600); err != nil {
			os.Exit(8)
		}
		<-stop
		if err := os.WriteFile(os.Args[4]+".closed", nil, 0o600); err != nil {
			os.Exit(8)
		}
		os.Exit(0)
	case "child", "child-error":
		raw, err := io.ReadAll(os.Stdin)
		if err != nil || string(raw) != syntheticArinaLaunch || strings.Contains(strings.Join(os.Args, " "), syntheticArinaLaunch) || os.Getenv("TG_HARVEST_DAILY_APP_HASH") != "" {
			os.Exit(5)
		}
		if err := os.WriteFile(os.Args[4], []byte("read exact stdin"), 0o600); err != nil {
			os.Exit(6)
		}
		fmt.Fprintln(os.Stdout, string(raw))
		fmt.Fprintln(os.Stderr, string(raw))
		if os.Args[3] == "child-error" {
			os.Exit(7)
		}
		os.Exit(0)
	}
}
