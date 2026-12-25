package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/config"
	"github.com/chupakobra6/telegram-harvest/internal/harvest"
	"github.com/chupakobra6/telegram-harvest/internal/mtproto"
	"github.com/chupakobra6/telegram-harvest/internal/runlock"
	"github.com/chupakobra6/telegram-harvest/internal/stages"
	"github.com/chupakobra6/telegram-harvest/internal/transcribe"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin, stdout, stderr *os.File) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	profile, args, err := extractProfileArg(args)
	if err != nil {
		return printError(stderr, 2, err)
	}
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printUsage(stdout)
		return 0
	}
	command := args[0]
	if command == "account" {
		if profile != "" {
			return printError(stderr, 2, fmt.Errorf("account add/list does not take --profile"))
		}
		if err := loadToolDotEnv(detectProjectRoot()); err != nil {
			return printError(stderr, 1, err)
		}
		if err := runAccountRegistry(args[1:], stdout); err != nil {
			return printError(stderr, 1, err)
		}
		return 0
	}
	handler := profileCommand(command, args[1:], stdin, stdout, stderr)
	if handler == nil {
		fmt.Fprintf(stderr, "unknown command: %s\n\n", command)
		printUsage(stderr)
		return 2
	}
	if strings.TrimSpace(profile) == "" {
		return printError(stderr, 2, fmt.Errorf("--profile main|study|<account-name> is required"))
	}
	projectRoot := detectProjectRoot()
	if err := loadToolDotEnv(projectRoot); err != nil {
		return printError(stderr, 1, err)
	}
	cfg, err := loadProfileConfig(profile)
	if err != nil {
		return printError(stderr, 1, err)
	}
	if err := handler(cfg.WithRoot(projectRoot)); err != nil {
		return printError(stderr, 1, err)
	}
	return 0
}

func profileCommand(name string, args []string, stdin, stdout *os.File, stderr io.Writer) func(config.Config) error {
	withClient := func(run func(config.Config, *mtproto.Client, []string, io.Writer) error) func(config.Config) error {
		return func(cfg config.Config) error { return run(cfg, mtproto.New(cfg), args, stdout) }
	}
	mainOnly := func(run func(config.Config) error) func(config.Config) error {
		return func(cfg config.Config) error {
			if cfg.Mode != config.ModeMain {
				return fmt.Errorf("%s is supported only for profile main", name)
			}
			return run(cfg)
		}
	}
	return map[string]func(config.Config) error{
		"print-config": func(cfg config.Config) error {
			path, err := cfg.RuntimeLockPath()
			if err != nil {
				return err
			}
			printConfig(cfg, path, stdout, cfg.Mode == config.ModeMain)
			return nil
		},
		"doctor": func(cfg config.Config) error {
			path, err := cfg.RuntimeLockPath()
			if err != nil {
				return err
			}
			printDoctor(cfg, path, stdout, mtproto.New(cfg), cfg.Mode == config.ModeMain)
			return nil
		},
		"login":                func(cfg config.Config) error { return runLogin(cfg, stdin, stdout) },
		"daily":                mainOnly(withClient(runDaily)),
		"daily-catchup":        mainOnly(withClient(runDailyCatchup)),
		"daily-download-media": withClient(runDownloadMedia),
		"transcribe-file": mainOnly(func(config.Config) error {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return runTranscribeFile(ctx, args, stdout)
		}),
		"send-saved":                    withClient(runSendSaved),
		"me":                            withClient(runMe),
		"arina-description-picture":     mainOnly(withClient(runArinaPicture)),
		"arina-webview":                 mainOnly(withClient(runArinaWebView)),
		"chats":                         withClient(runChats),
		"topics":                        withClient(runTopics),
		"dump":                          withClient(runDump),
		"read-post":                     withClient(runReadPost),
		"download-media":                withClient(runDownloadMedia),
		"sync":                          withClient(runSync),
		"account-sync":                  withClient(runAccountSync),
		"account-folders":               withClient(runAccountFolders),
		"account-organize":              withClient(runAccountOrganize),
		"interview-topic-replace-video": withClient(runInterviewTopicReplaceVideo),
		"direct-reply":                  withClient(runDirectReply),
		"message":                       func(cfg config.Config) error { return runMessage(cfg, mtproto.New(cfg), args, stdout, stderr) },
		"print-shop-publish":            withClient(runPrintShopPublish),
		"interview-topic-publish":       withClient(runInterviewTopicPublish),
		"interview-topic-update":        withClient(runInterviewTopicUpdate),
		"search":                        func(cfg config.Config) error { return runSearch(cfg, args, stdin, stdout) },
		"compact":                       func(cfg config.Config) error { return runCompact(cfg, args, stdout) },
		"agent-view":                    func(cfg config.Config) error { return runAgentView(cfg, args, stdout) },
	}[name]
}

func runLogin(cfg config.Config, stdin, out *os.File) error {
	client := mtproto.New(cfg)
	return withRuntimeLock(cfg, func() error {
		if err := client.Login(context.Background(), stdin, out); err != nil {
			return err
		}
		if cfg.Mode != config.ModeAccount {
			return nil
		}
		return client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			profile, err := session.SelfProfile(ctx)
			if err != nil {
				return fmt.Errorf("identify authorized account: %w", err)
			}
			if err := config.BindAccountID(cfg.AccountName, profile.ID); err != nil {
				return err
			}
			fmt.Fprintf(out, "account=%s telegram_id=%d bound=true\n", cfg.AccountName, profile.ID)
			return nil
		})
	})
}

func runAccountRegistry(args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("account requires add or list")
	}
	switch args[0] {
	case "add":
		fs := flag.NewFlagSet("account add", flag.ContinueOnError)
		fs.SetOutput(out)
		name := fs.String("name", "", "short account name")
		apiProfile := fs.String("api-profile", "", "existing main or study API credentials")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("account add accepts no positional arguments")
		}
		account, dir, err := config.CreateAccount(*name, *apiProfile)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "account=%s api_profile=%s state_dir=%s\n", account.Name, account.APIProfile, filepath.Join(dir, "state"))
		fmt.Fprintf(out, "next: telegram-harvest --profile %s login\n", account.Name)
		return nil
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("account list accepts no options")
		}
		accounts, err := config.ListAccounts()
		if err != nil {
			return err
		}
		for _, account := range accounts {
			fmt.Fprintln(out, account.String())
		}
		return nil
	default:
		return fmt.Errorf("unknown account command %q; use add or list", args[0])
	}
}

func extractProfileArg(args []string) (string, []string, error) {
	result := make([]string, 0, len(args))
	profile := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return profile, append(result, args[i:]...), nil
		case arg == "--profile" || arg == "-profile":
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("%s requires a value", arg)
			}
			if profile != "" {
				return "", nil, fmt.Errorf("--profile specified more than once")
			}
			profile = args[i+1]
			i++
		case strings.HasPrefix(arg, "--profile="):
			if profile != "" {
				return "", nil, fmt.Errorf("--profile specified more than once")
			}
			profile = strings.TrimPrefix(arg, "--profile=")
		case strings.HasPrefix(arg, "-profile="):
			if profile != "" {
				return "", nil, fmt.Errorf("--profile specified more than once")
			}
			profile = strings.TrimPrefix(arg, "-profile=")
		default:
			result = append(result, arg)
		}
	}
	return profile, result, nil
}

func loadProfileConfig(profile string) (config.Config, error) {
	return config.LoadProfile(profile)
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, "usage: telegram-harvest account add --name <name> --api-profile main|study")
	fmt.Fprintln(out, "       telegram-harvest account list")
	fmt.Fprintln(out, "       telegram-harvest --profile main|study|<account-name> <command> [options]")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Harvesting operations are read-only; writes are limited to send-saved, account-organize --apply metadata, interview-topic-update --apply, interview-topic-publish --apply, print-shop-publish --apply, direct-reply --apply, interview-topic-replace-video --apply, and message send/draft --apply")
	fmt.Fprintln(out, "  --profile main|study|<account-name>  # required account profile")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Primary daily workflow:")
	fmt.Fprintln(out, "  daily --date today [--markdown-out reports/daily/YYYY-MM-DD.md] [--download-media=false] [--transcribe-video phone|all|off]")
	fmt.Fprintln(out, "  daily-catchup [--from YYYY-MM-DD] [--report-dir reports/daily] [--download-media=false] [--transcribe-video phone|all|off]")
	fmt.Fprintln(out, "  daily-catchup --recap [--from RFC3339] [--to RFC3339] | --recap --confirm-recap ID --delivery-ref CHAT_RESULT")
	fmt.Fprintln(out, "  daily-download-media --chat <id-or-username> --message-id 123 --index 1 [--out-dir media-manual]")
	fmt.Fprintln(out, "  transcribe-file --input recording.mp4 --output transcript.txt [--language auto|ru|en] [--require-full-speech-coverage|--report-full-speech-coverage]  # local ASR; main only")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Account and discovery:")
	fmt.Fprintln(out, "  print-config  # show local configuration; no Telegram connection")
	fmt.Fprintln(out, "  doctor  # check local configuration and session authorization")
	fmt.Fprintln(out, "  account add --name work --api-profile main  # register a separate private session and full archive")
	fmt.Fprintln(out, "  account list  # list registered full-account profiles")
	fmt.Fprintln(out, "  --profile work login  # enter this account's phone, Telegram code and optional 2FA password")
	fmt.Fprintln(out, "  me [--json]")
	fmt.Fprintln(out, "  arina-description-picture --png FILE [--apply PREVIEW_SHA256]  # main only; @BotFather")
	fmt.Fprintln(out, "  arina-webview -- /absolute/consumer [args...]  # main only; verified bot menu, credential on consumer stdin")
	fmt.Fprintln(out, "  chats [--all | --limit 300] --query вшэ [--json]  # study allowlist applies; for numeric entries use the first column as --chat without a type prefix")
	fmt.Fprintln(out, "  topics --chat <allowed-id-or-username> --limit 200 [--json]")
	fmt.Fprintln(out, "  account-sync  # registered accounts only; resume/update all available dialogs")
	fmt.Fprintln(out, "  account-folders  # registered bound account; read existing folder filters as private JSON")
	fmt.Fprintln(out, "  account-organize --manifest <private.json> [--apply]  # dry-run by default; Отработка membership + archive or restore")
	fmt.Fprintln(out, "  interview-topic-replace-video --manifest <private.json> [--apply]  # audio 2362/2365 -> video, same message IDs")
	fmt.Fprintln(out, "  direct-reply --manifest /absolute/private.json [--apply]  # main only; authorized text, XLSX or ZIP reply to exact user message")
	fmt.Fprintln(out, "    Add --details to direct-reply or print-shop-publish to include full text in apply receipts.")
	printMessageUsage(out)
	fmt.Fprintln(out, "  print-shop-publish --manifest <private.json> [--apply]  # main only; text/PDF/MP4 in fixed Igor-Arina print-shop group")
	fmt.Fprintln(out, "  interview-topic-publish --manifest <private.json> [--apply]  # main only; new text/media in fixed interview topic")
	fmt.Fprintln(out, "  interview-topic-update --manifest <private.json> [--apply]  # main only; own edits and backed-up ZIP removal in fixed interview topic")
	fmt.Fprintln(out, "  send-saved --text <message> [--json]  # @Pheik13 main session -> InputPeerSelf only")
	fmt.Fprintln(out, "  send-saved --file </absolute/path> [--caption <message>] [--json]")
	fmt.Fprintln(out, "  send-saved --from-chat <id-or-username> --message-id 123 [--json]  # copy one Telegram video or native audio unchanged")
	fmt.Fprintln(out, "")
	fmt.Fprintln(out, "Low-level agent primitives:")
	fmt.Fprintln(out, "  Relative input/output paths below are resolved inside the selected profile state directory")
	fmt.Fprintln(out, "  read-post [--json] <t.me-message-url>  # one channel or supergroup message with text/caption and media metadata")
	fmt.Fprintln(out, "  dump --chat <allowed-id-or-username> --from 2026-06-11 --to 2026-06-22 --all --out hse-main.jsonl [--download-media --media-dir media --media-sender-id ID] [--transcribe --retain-transcription-media --asr-log asr.jsonl]")
	fmt.Fprintln(out, "  sync --chat <allowed-id-or-username> --name hse-main [--all --reset] [--merged-out messages.jsonl] [--download-media --media-dir media]")
	fmt.Fprintln(out, "  download-media --chat <allowed-id-or-username> --message-id 123 --index 1 [--out-dir media-manual]")
	fmt.Fprintln(out, "  search [--index] [--full] [--context] [--revisions] [--since DATE] FILE.jsonl ... # literal text on stdin")
	fmt.Fprintln(out, "  compact --in messages.jsonl --out messages.toon [--since 2026-05-01] [--limit 500]")
	fmt.Fprintln(out, "  agent-view --in messages.jsonl --out-dir agent-view [--recent 300] [--rebuild]")
}

func printError(stderr io.Writer, code int, err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	fmt.Fprintln(stderr, err)
	return code
}

func printConfig(cfg config.Config, lockPath string, out io.Writer, includeDailyRuntime bool) {
	fmt.Fprintf(out, "profile=%s\n", cfg.ProfileName())
	fmt.Fprintf(out, "app_id_set=%t\n", cfg.AppID != 0)
	fmt.Fprintf(out, "app_hash_set=%t\n", strings.TrimSpace(cfg.AppHash) != "")
	fmt.Fprintf(out, "phone_set=%t\n", strings.TrimSpace(cfg.Phone) != "")
	fmt.Fprintf(out, "session=%s\n", cfg.SessionPath)
	fmt.Fprintf(out, "runtime_lock=%s\n", lockPath)
	fmt.Fprintf(out, "state_dir=%s\n", cfg.StateDir)
	fmt.Fprintf(out, "allowed_chats=%d\n", cfg.AllowedChatCount())
	fmt.Fprintf(out, "daily_additional_senders=%d\n", cfg.DailyAdditionalSenderCount())
	fmt.Fprintf(out, "rpc_spacing=%s\n", cfg.RPCSpacing)
	if includeDailyRuntime {
		printDailyRuntimeConfig(out, false)
	}
}

func printDoctor(cfg config.Config, lockPath string, out io.Writer, client *mtproto.Client, includeDailyRuntime bool) {
	fmt.Fprintf(out, "profile=%s\n", cfg.ProfileName())
	fmt.Fprintf(out, "app_id_set=%t\n", cfg.AppID != 0)
	fmt.Fprintf(out, "app_hash_set=%t\n", strings.TrimSpace(cfg.AppHash) != "")
	fmt.Fprintf(out, "phone_set=%t\n", strings.TrimSpace(cfg.Phone) != "")
	fmt.Fprintf(out, "session_path=%s\n", cfg.SessionPath)
	fmt.Fprintf(out, "session_exists=%t\n", fileExists(cfg.SessionPath))
	fmt.Fprintf(out, "runtime_lock_path=%s\n", lockPath)
	fmt.Fprintf(out, "state_dir=%s\n", cfg.StateDir)
	fmt.Fprintf(out, "state_dir_exists=%t\n", fileExists(cfg.StateDir))
	fmt.Fprintf(out, "allowed_chats=%d\n", cfg.AllowedChatCount())
	fmt.Fprintf(out, "daily_additional_senders=%d\n", cfg.DailyAdditionalSenderCount())
	fmt.Fprintf(out, "harvesting_read_only=true\n")
	fmt.Fprintf(out, "saved_messages_send_enabled=%t\n", cfg.Mode == config.ModeMain)
	if includeDailyRuntime {
		printDailyRuntimeConfig(out, true)
	}
	authStatus, authDetail := doctorAuthStatus(cfg, client)
	fmt.Fprintf(out, "auth_status=%s\n", authStatus)
	if authDetail != "" {
		fmt.Fprintf(out, "auth_status_detail=%s\n", authDetail)
	}
}

func printDailyRuntimeConfig(out io.Writer, includeChecks bool) {
	defaults := dailyRuntimeDefaults()
	fmt.Fprintf(out, "daily_transcribe_default=%t\n", defaults.TranscribeMedia)
	fmt.Fprintf(out, "daily_asr_backend=%s\n", transcribe.BackendWhisperCPP)
	fmt.Fprintf(out, "daily_whisper_command=%s\n", defaults.WhisperCommand)
	fmt.Fprintf(out, "daily_whisper_model_path=%s\n", defaults.WhisperModelPath)
	fmt.Fprintf(out, "daily_whisper_accelerator=%s\n", transcribe.AcceleratorMetal)
	fmt.Fprintf(out, "daily_whisper_speech_gate_model_path=%s\n", defaults.WhisperGateFilePath)
	fmt.Fprintf(out, "daily_asr_language=%s\n", transcribe.ProductionLanguage)
	fmt.Fprintf(out, "daily_asr_workers=1\n")
	fmt.Fprintf(out, "daily_ffmpeg_command=%s\n", defaults.FFmpegCommand)
	if !includeChecks {
		return
	}
	if resolved, ok := resolveCommand(defaults.FFmpegCommand); ok {
		fmt.Fprintf(out, "daily_ffmpeg_status=ok:%s\n", resolved)
	} else {
		fmt.Fprintf(out, "daily_ffmpeg_status=missing\n")
	}
	if resolved, ok := resolveCommand(defaults.WhisperCommand); ok {
		fmt.Fprintf(out, "daily_whisper_command_status=ok:%s\n", resolved)
	} else {
		fmt.Fprintf(out, "daily_whisper_command_status=missing\n")
	}
	if fileExists(defaults.WhisperModelPath) {
		fmt.Fprintf(out, "daily_whisper_model_status=ok\n")
	} else {
		fmt.Fprintf(out, "daily_whisper_model_status=missing\n")
	}
	if fileExists(defaults.WhisperGateFilePath) {
		fmt.Fprintf(out, "daily_whisper_speech_gate_status=ok\n")
	} else {
		fmt.Fprintf(out, "daily_whisper_speech_gate_status=missing\n")
	}
}

func doctorAuthStatus(cfg config.Config, client *mtproto.Client) (string, string) {
	if cfg.AppID == 0 || strings.TrimSpace(cfg.AppHash) == "" {
		if cfg.Mode == config.ModeAccount {
			return "skipped", "configure the selected main/study API profile credentials"
		}
		return "skipped", fmt.Sprintf("set %s and %s to verify live Telegram authorization", cfg.EnvName("APP_ID"), cfg.EnvName("APP_HASH"))
	}
	if !fileExists(cfg.SessionPath) {
		return "reauth_required", fmt.Sprintf("session file is missing; run `%s`", cfg.LoginCommand())
	}
	var status mtproto.AuthStatus
	err := withRuntimeLock(cfg, func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		var err error
		status, err = client.AuthStatus(ctx)
		return err
	})
	if err != nil {
		return "check_failed", oneLine(err.Error())
	}
	if status.Authorized {
		return "authorized", "Telegram accepted the current session"
	}
	return "reauth_required", fmt.Sprintf("Telegram requires re-login; run `%s`", cfg.LoginCommand())
}

func runChats(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("chats", flag.ContinueOnError)
	fs.SetOutput(out)
	limit := fs.Int("limit", 300, "maximum dialogs to scan")
	all := fs.Bool("all", false, "list all ordinary and archived dialogs; no dialog limit")
	query := fs.String("query", "", "case-insensitive title/username/id filter")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *all {
		limitSet := false
		fs.Visit(func(f *flag.Flag) { limitSet = limitSet || f.Name == "limit" })
		if limitSet {
			return fmt.Errorf("--all cannot be combined with --limit")
		}
	}
	return withReadRuntimeLock(cfg, func() error {
		return client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			chats, err := collectChats(ctx, cfg, session, *all, *limit, *query)
			if err != nil {
				return err
			}
			if *jsonOut {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(chats)
			}
			for _, chat := range chats {
				fmt.Fprintf(out, "%d\t%s\t%s", chat.ID, chat.Type, chat.Display)
				if chat.Username != "" {
					fmt.Fprintf(out, "\t@%s", chat.Username)
				}
				if !chat.LastMessageAt.IsZero() {
					fmt.Fprintf(out, "\tlast=%s", chat.LastMessageAt.Format(time.RFC3339))
				}
				if chat.UnreadCount > 0 {
					fmt.Fprintf(out, "\tunread=%d", chat.UnreadCount)
				}
				fmt.Fprintln(out)
			}
			return nil
		})
	})
}

type dialogLister interface {
	ListDialogs(context.Context, int, string) ([]harvest.Chat, error)
	ListAllDialogs(context.Context) ([]harvest.Chat, error)
}

func collectChats(ctx context.Context, cfg config.Config, source dialogLister, all bool, limit int, query string) ([]harvest.Chat, error) {
	var chats []harvest.Chat
	var err error
	if all {
		chats, err = source.ListAllDialogs(ctx)
		query = strings.ToLower(strings.TrimSpace(query))
		if err == nil && query != "" {
			filtered := make([]harvest.Chat, 0, len(chats))
			for _, chat := range chats {
				haystack := strings.ToLower(strings.Join([]string{chat.Title, chat.Username, chat.Display, fmt.Sprint(chat.ID)}, " "))
				if strings.Contains(haystack, query) {
					filtered = append(filtered, chat)
				}
			}
			chats = filtered
		}
	} else {
		chats, err = source.ListDialogs(ctx, limit, query)
	}
	if err != nil {
		return nil, err
	}
	return filterAllowedChats(cfg, chats), nil
}

func runTopics(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("topics", flag.ContinueOnError)
	fs.SetOutput(out)
	chat := fs.String("chat", "", "forum chat id or @username")
	limit := fs.Int("limit", 200, "maximum topics to list")
	query := fs.String("query", "", "optional topic title search")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*chat) == "" {
		return fmt.Errorf("--chat is required")
	}
	if err := ensureAllowedChat(cfg, *chat); err != nil {
		return err
	}
	return withReadRuntimeLock(cfg, func() error {
		return client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			topics, err := session.ListTopics(ctx, *chat, *limit, *query)
			if err != nil {
				return err
			}
			if *jsonOut {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(topics)
			}
			for _, topic := range topics {
				fmt.Fprintf(out, "%d\t%s", topic.ID, topic.Title)
				if topic.TopMessageID > 0 {
					fmt.Fprintf(out, "\ttop_message=%d", topic.TopMessageID)
				}
				if !topic.LastMessageAt.IsZero() {
					fmt.Fprintf(out, "\tlast=%s", topic.LastMessageAt.Format(time.RFC3339))
				}
				if topic.UnreadCount > 0 {
					fmt.Fprintf(out, "\tunread=%d", topic.UnreadCount)
				}
				if topic.Pinned {
					fmt.Fprint(out, "\tpinned")
				}
				if topic.Closed {
					fmt.Fprint(out, "\tclosed")
				}
				if topic.Hidden {
					fmt.Fprint(out, "\thidden")
				}
				fmt.Fprintln(out)
			}
			return nil
		})
	})
}

func runMe(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("me", flag.ContinueOnError)
	fs.SetOutput(out)
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return withReadRuntimeLock(cfg, func() error {
		return client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			profile, err := session.SelfProfile(ctx)
			if err != nil {
				return err
			}
			if *jsonOut {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(profile)
			}
			fmt.Fprintf(out, "id=%d\n", profile.ID)
			if profile.Username != "" {
				fmt.Fprintf(out, "username=@%s\n", profile.Username)
			}
			if profile.Display != "" {
				fmt.Fprintf(out, "display=%s\n", profile.Display)
			}
			if profile.Phone != "" {
				fmt.Fprintf(out, "phone=%s\n", maskCLIPhone(profile.Phone))
			}
			return nil
		})
	})
}

func runSendSaved(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("send-saved", flag.ContinueOnError)
	fs.SetOutput(out)
	textValue := fs.String("text", "", "text message to send to Saved Messages")
	filePath := fs.String("file", "", "file to send to Saved Messages")
	caption := fs.String("caption", "", "optional file caption")
	sourceChat := fs.String("from-chat", "", "source chat containing an existing Telegram video or native audio")
	sourceMessageID := fs.Int("message-id", 0, "source Telegram video or native audio message id")
	jsonOut := fs.Bool("json", false, "print verified readback as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("send-saved does not accept positional arguments or a recipient")
	}

	var result mtproto.SendSavedResult
	err := withRuntimeLock(cfg, func() error {
		var sendErr error
		result, sendErr = client.SendSaved(context.Background(), mtproto.SendSavedOptions{
			Text:            *textValue,
			FilePath:        *filePath,
			Caption:         *caption,
			SourceChat:      *sourceChat,
			SourceMessageID: *sourceMessageID,
		})
		return sendErr
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}

	fmt.Fprintf(out, "sent_to=saved_messages\n")
	fmt.Fprintf(out, "account=@%s\n", result.Profile.Username)
	fmt.Fprintf(out, "message_id=%d\n", result.Message.MessageID)
	fmt.Fprintf(out, "verified=%t\n", result.Verified)
	if len(result.Message.Attachments) == 1 {
		attachment := result.Message.Attachments[0]
		fmt.Fprintf(out, "media_kind=%s\n", attachment.Kind)
		fmt.Fprintf(out, "file_name=%s\n", attachment.FileName)
		fmt.Fprintf(out, "mime_type=%s\n", attachment.MIMEType)
		fmt.Fprintf(out, "byte_size=%d\n", attachment.Size)
	}
	if result.Copy != nil {
		fmt.Fprintf(out, "source_chat_id=%d\n", result.Copy.SourceChatID)
		fmt.Fprintf(out, "source_message_id=%d\n", result.Copy.SourceMessageID)
		fmt.Fprintf(out, "source_media_id=%s\n", result.Copy.SourceMediaID)
		fmt.Fprintf(out, "destination_media_id=%s\n", result.Copy.DestinationMediaID)
		fmt.Fprintf(out, "copy_method=%s\n", result.Copy.Method)
		fmt.Fprintf(out, "audio=%t\nvideo=%t\n", result.Copy.Audio, result.Copy.Video)
		fmt.Fprintf(out, "same_server_document=%t\n", result.Copy.SameServerDocument)
		if result.Copy.SourceSHA256 != "" {
			fmt.Fprintf(out, "source_sha256=%s\n", result.Copy.SourceSHA256)
		}
		fmt.Fprintf(out, "exact_file_uploaded=%t\n", result.Copy.ExactFileUploaded)
		fmt.Fprintf(out, "preview_present=%t\n", result.Copy.PreviewPresent)
		fmt.Fprintf(out, "preview_preserved=%t\n", result.Copy.PreviewPreserved)
		fmt.Fprintf(out, "supports_streaming=%t\n", result.Copy.SupportsStreaming)
	}
	return nil
}

func maskCLIPhone(phone string) string {
	trimmed := strings.TrimSpace(phone)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "+") {
		trimmed = "+" + trimmed
	}
	if len(trimmed) <= 5 {
		return trimmed
	}
	return trimmed[:2] + strings.Repeat("*", len(trimmed)-4) + trimmed[len(trimmed)-2:]
}

func runDump(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("dump", flag.ContinueOnError)
	fs.SetOutput(out)
	defaults := dailyRuntimeDefaults()
	chat := fs.String("chat", "", "chat id or @username")
	output := fs.String("out", "", "JSONL output path, relative to state dir unless absolute")
	limit := fs.Int("limit", config.DefaultHistoryLimit, "maximum records")
	sinceID := fs.Int("since-id", 0, "only export messages with id greater than this")
	fromRaw := fs.String("from", "", "inclusive lower date bound, YYYY-MM-DD or RFC3339")
	toRaw := fs.String("to", "", "exclusive upper date bound, YYYY-MM-DD or RFC3339")
	all := fs.Bool("all", false, "export all available history")
	topicID := fs.Int("topic", 0, "forum topic id to export via replies")
	topicTitle := fs.String("topic-title", "", "optional topic title stored in output metadata")
	downloadMedia := fs.Bool("download-media", false, "download supported photo/document attachments while exporting")
	mediaDir := fs.String("media-dir", "media", "media output directory, relative to state dir unless absolute")
	var mediaSenderID int64
	fs.Func("media-sender-id", "process attachments only from this sender ID while exporting all messages", func(value string) error {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("sender ID must be positive")
		}
		mediaSenderID = id
		return nil
	})
	transcribeMedia := fs.Bool("transcribe", false, "transcribe voice/audio/video media and reuse cached transcripts")
	retainTranscriptionMedia := fs.Bool("retain-transcription-media", false, "keep the original transcription media in media-dir")
	transcribeVideo := fs.String("transcribe-video", harvest.VideoTranscribePhone, "generic video transcription mode: phone, all, or off")
	whisperCommand := fs.String("whisper-command", defaults.WhisperCommand, "whisper.cpp Metal server command")
	whisperModelPath := fs.String("whisper-model", defaults.WhisperModelPath, "whisper.cpp large-v3-turbo q5_0 model file")
	whisperGateFilePath := fs.String("whisper-speech-gate-model", defaults.WhisperGateFilePath, "Silero model for the whole-file speech gate")
	ffmpegCommand := fs.String("ffmpeg-command", defaults.FFmpegCommand, "ffmpeg command for audio extraction and WAV conversion")
	transcriptDir := fs.String("transcript-dir", "transcripts", "transcript output directory, relative to state dir unless absolute")
	asrLogPath := fs.String("asr-log", "", "optional ASR event JSONL output path, relative to state dir unless absolute")
	mediaLimits := addMediaLimitFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*chat) == "" {
		return fmt.Errorf("--chat is required")
	}
	if err := ensureAllowedChat(cfg, *chat); err != nil {
		return err
	}
	if strings.TrimSpace(*output) == "" {
		return fmt.Errorf("--out is required")
	}
	start, end, err := parseHistoryBounds(*fromRaw, *toRaw)
	if err != nil {
		return err
	}
	if err := validateDailyOptions(dailyOptions{VideoTranscribeMode: *transcribeVideo}); err != nil {
		return err
	}
	if *transcribeMedia && cfg.Mode != config.ModeMain {
		return fmt.Errorf("dump --transcribe is supported only for profile main")
	}
	if *retainTranscriptionMedia && (!*downloadMedia || !*transcribeMedia) {
		return fmt.Errorf("--retain-transcription-media requires --download-media and --transcribe")
	}
	if mediaSenderID > 0 && !*downloadMedia {
		return fmt.Errorf("--media-sender-id requires --download-media")
	}
	outputPath := resolveOutputPath(cfg.StateDir, *output)
	history := harvest.HistoryOptions{
		Limit:                *limit,
		BatchSize:            config.DefaultBatchSize,
		MinID:                *sinceID,
		Start:                start,
		End:                  end,
		All:                  *all,
		IncludeContactNames:  true,
		TopicID:              *topicID,
		TopicTitle:           *topicTitle,
		TranscribeMedia:      *transcribeMedia,
		KeepTranscribedMedia: *retainTranscriptionMedia,
		MediaSenderID:        mediaSenderID,
		VideoTranscribeMode:  *transcribeVideo,
		WhisperCommand:       *whisperCommand,
		WhisperModelPath:     *whisperModelPath,
		WhisperGateFilePath:  *whisperGateFilePath,
		FFmpegCommand:        *ffmpegCommand,
	}
	if *downloadMedia {
		history.DownloadMedia = true
		history.MediaDir = resolveOutputPath(cfg.StateDir, *mediaDir)
		applyMediaLimits(&history, mediaLimits)
		history.ManualDownloadCommand = "telegram-harvest --profile " + cfg.ProfileName() + " download-media"
		history.ManualDownloadChat = *chat
	}
	if *transcribeMedia {
		history.TranscriptDir = resolveOutputPath(cfg.StateDir, *transcriptDir)
	}
	if *all {
		history.Limit = 0
		history.MaxBatches = 0
	}
	if *transcribeMedia {
		transcribeOpts := dailyTranscribeOptions(history)
		if !transcribeOpts.Configured() {
			return fmt.Errorf("--transcribe requires a configured transcriber")
		}
	}
	asrPath := ""
	if strings.TrimSpace(*asrLogPath) != "" {
		asrPath = resolveOutputPath(cfg.StateDir, *asrLogPath)
		overlap, err := runlock.PathsOverlap(asrPath, outputPath)
		if err != nil {
			return err
		}
		if overlap {
			return fmt.Errorf("dump output and ASR log must differ")
		}
	}
	return withReadRuntimeLock(cfg, func() error {
		return withOutputLocks([]string{outputPath, asrPath}, func() (err error) {
			if asrPath != "" {
				asrEncoder, file, openErr := harvest.OpenJSONL(asrPath, false)
				if openErr != nil {
					return openErr
				}
				defer func() { err = errors.Join(err, file.Close()) }()
				history.ASRLog = func(event harvest.ASRLogEvent) error { return asrEncoder.Encode(event) }
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return client.RunAuthorized(ctx, func(ctx context.Context, session *mtproto.Session) error {
				encoder, file, err := harvest.OpenJSONL(outputPath, false)
				if err != nil {
					return err
				}
				defer file.Close()
				_, stats, err := session.DumpHistory(ctx, *chat, history, func(record harvest.MessageRecord) error {
					return encoder.Encode(record)
				})
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "wrote=%d out=%s first_id=%d last_id=%d batches=%d flood_waits=%d complete=%t\n",
					stats.Records,
					outputPath,
					stats.FirstID,
					stats.LastID,
					stats.Batches,
					stats.FloodWaits,
					stats.Complete,
				)
				return nil
			})
		})
	})
}

func runSync(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	opts, err := parseSyncOptions(cfg, args, out)
	if err != nil {
		return err
	}
	opts.Progress = func(progress harvest.SyncProgress) {
		printSyncProgress(out, progress)
	}
	return withRuntimeLock(cfg, func() error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return client.RunAuthorized(ctx, func(ctx context.Context, session *mtproto.Session) error {
			result, err := harvest.RunSync(ctx, session, opts)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					printInterruptedSync(out, opts.StatePath)
				}
				return err
			}
			mode := "incremental"
			if opts.History.All {
				mode = "all"
			}
			if opts.History.All && result.State.Backfill != nil {
				fmt.Fprintf(out, "mode=%s complete=%t synced=%d total_records=%d stream=%s state=%s last_id=%d next_offset_id=%d batches=%d flood_waits=%d\n",
					mode,
					result.State.Backfill.Complete,
					result.Stats.Records,
					result.State.Backfill.Records,
					result.StreamPath,
					result.StatePath,
					result.State.LastID,
					result.State.Backfill.NextOffsetID,
					result.State.Backfill.Batches,
					result.Stats.FloodWaits,
				)
				return nil
			}
			fmt.Fprintf(out, "mode=%s complete=true synced=%d stream=%s state=%s last_id=%d batches=%d flood_waits=%d\n",
				mode,
				result.Stats.Records,
				result.StreamPath,
				result.StatePath,
				result.State.LastID,
				result.Stats.Batches,
				result.Stats.FloodWaits,
			)
			return nil
		})
	})
}

func parseSyncOptions(cfg config.Config, args []string, out io.Writer) (harvest.SyncOptions, error) {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(out)
	chat := fs.String("chat", "", "chat id or @username")
	name := fs.String("name", "", "local stream name")
	refreshFrom := fs.String("refresh-from", "", "reconcile new, missing and edited messages from YYYY-MM-DD (without resetting history)")
	mergedOut := fs.String("merged-out", "", "optional append-only merged JSONL output, relative to state dir unless absolute")
	all := fs.Bool("all", false, "sync all available history")
	reset := fs.Bool("reset", false, "truncate this stream and reset its state before syncing")
	resetMerged := fs.Bool("reset-merged", false, "truncate merged output before writing")
	topicID := fs.Int("topic", 0, "forum topic id to sync via replies")
	topicTitle := fs.String("topic-title", "", "optional topic title stored in state metadata")
	downloadMedia := fs.Bool("download-media", false, "download supported photo/document attachments while syncing")
	mediaDir := fs.String("media-dir", "media", "media output directory, relative to state dir unless absolute")
	mediaLimits := addMediaLimitFlags(fs)
	transcription := addSyncTranscriptionFlags(fs)
	if err := fs.Parse(args); err != nil {
		return harvest.SyncOptions{}, err
	}
	if strings.TrimSpace(*chat) == "" {
		return harvest.SyncOptions{}, fmt.Errorf("--chat is required")
	}
	if err := ensureAllowedChat(cfg, *chat); err != nil {
		return harvest.SyncOptions{}, err
	}
	if strings.TrimSpace(*name) == "" {
		return harvest.SyncOptions{}, fmt.Errorf("--name is required")
	}
	var refreshStart time.Time
	if *refreshFrom != "" {
		if *all || *reset || *resetMerged {
			return harvest.SyncOptions{}, fmt.Errorf("--refresh-from cannot be combined with --all or reset flags")
		}
		var err error
		refreshStart, err = time.ParseInLocation("2006-01-02", *refreshFrom, time.FixedZone("Europe/Moscow", 3*60*60))
		if err != nil {
			return harvest.SyncOptions{}, fmt.Errorf("--refresh-from: %w", err)
		}
	}
	streamPath := filepath.Join(cfg.StateDir, *name+".jsonl")
	statePath := filepath.Join(cfg.StateDir, *name+".state.json")
	mergedPath := ""
	if strings.TrimSpace(*mergedOut) != "" {
		mergedPath = resolveOutputPath(cfg.StateDir, *mergedOut)
	}
	history := harvest.HistoryOptions{
		BatchSize:  config.DefaultBatchSize,
		All:        *all,
		TopicID:    *topicID,
		TopicTitle: *topicTitle,
		Start:      refreshStart,
	}
	if *downloadMedia {
		history.DownloadMedia = true
		history.MediaDir = resolveOutputPath(cfg.StateDir, *mediaDir)
		applyMediaLimits(&history, mediaLimits)
		history.ManualDownloadCommand = "telegram-harvest --profile " + cfg.ProfileName() + " download-media"
		history.ManualDownloadChat = *chat
	}
	if err := transcription.apply(cfg, &history); err != nil {
		return harvest.SyncOptions{}, err
	}
	return harvest.SyncOptions{
		Chat:        *chat,
		StreamPath:  streamPath,
		StatePath:   statePath,
		MergedPath:  mergedPath,
		History:     history,
		Reset:       *reset,
		ResetMerged: *resetMerged,
	}, nil
}

func runAccountSync(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	if cfg.Mode != config.ModeAccount {
		return fmt.Errorf("account-sync is supported only for registered full-account profiles")
	}
	fs := flag.NewFlagSet("account-sync", flag.ContinueOnError)
	fs.SetOutput(out)
	refreshFrom := fs.String("refresh-from", "", "reconcile edited or newly decoded messages from YYYY-MM-DD without resetting archives")
	progress := fs.Bool("progress", false, "print successful per-chat progress; failures and final account coverage are always shown")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("account-sync accepts no positional arguments")
	}
	var refreshStart time.Time
	if *refreshFrom != "" {
		var err error
		refreshStart, err = time.ParseInLocation("2006-01-02", *refreshFrom, time.FixedZone("Europe/Moscow", 3*60*60))
		if err != nil {
			return fmt.Errorf("--refresh-from: %w", err)
		}
	}
	if cfg.BoundAccountID <= 0 {
		return fmt.Errorf("account %q is not authorized; run `%s` first", cfg.AccountName, cfg.LoginCommand())
	}
	stateDir, err := filepath.Abs(cfg.StateDir)
	if err != nil {
		return err
	}
	projectRoot, err := filepath.Abs(detectProjectRoot())
	if err != nil {
		return err
	}
	if err := ensureAccountStateOutsideRepo(projectRoot, stateDir); err != nil {
		return err
	}
	return withRuntimeLock(cfg, func() error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return client.RunAuthorized(ctx, func(ctx context.Context, session *mtproto.Session) error {
			state, err := harvest.RunAccountSync(ctx, session, harvest.AccountSyncOptions{
				StateDir:          stateDir,
				ExpectedAccountID: cfg.BoundAccountID,
				RefreshFrom:       refreshStart,
				Progress: func(update harvest.AccountSyncProgress) {
					printAccountSyncProgress(out, update, *progress)
				},
			})
			fmt.Fprintf(out, "account_id=%d dialogs=%d complete=%t index=%s\n", state.AccountID, len(state.Dialogs), state.Complete, harvest.AccountIndexPath(stateDir))
			return err
		})
	})
}

func printAccountSyncProgress(out io.Writer, update harvest.AccountSyncProgress, verbose bool) {
	if !verbose && update.Status == "complete" && update.Error == "" {
		return
	}
	fmt.Fprintf(out, "chat_id=%d status=%s records=%d", update.ChatID, update.Status, update.Records)
	if update.Error != "" {
		fmt.Fprintf(out, " error=%q", update.Error)
	}
	fmt.Fprintln(out)
}

func ensureAccountStateOutsideRepo(projectRoot string, stateDir string) error {
	paths := []string{stateDir}
	if resolved, err := filepath.EvalSymlinks(stateDir); err == nil {
		paths = append(paths, resolved)
	} else if resolvedParent, err := filepath.EvalSymlinks(filepath.Dir(stateDir)); err == nil {
		paths = append(paths, filepath.Join(resolvedParent, filepath.Base(stateDir)))
	}
	for _, path := range paths {
		if rel, err := filepath.Rel(projectRoot, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("account-wide state must be outside the telegram-harvest repository: %s", path)
		}
	}
	return nil
}

func runDaily(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	dateDefault := "today"
	dateLabelDefault, _, _, _ := parseDailyDate(dateDefault, time.Now())
	defaultJSONL, defaultMarkdown := harvest.DailyDefaultOutputPaths(cfg.StateDir, dateLabelDefault)
	defaults := dailyRuntimeDefaults()

	fs := flag.NewFlagSet("daily", flag.ContinueOnError)
	fs.SetOutput(out)
	dateRaw := fs.String("date", dateDefault, "day to harvest: today, yesterday, or YYYY-MM-DD in Europe/Moscow")
	output := fs.String("out", defaultJSONL, "JSONL output path; relative paths are resolved under state dir")
	markdownOut := fs.String("markdown-out", defaultMarkdown, "Markdown report output path; default writes to visible reports/daily")
	dailyFlags := addDailyOptionFlags(fs, defaults)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dateLabel, start, end, err := parseDailyDate(*dateRaw, time.Now())
	if err != nil {
		return err
	}
	if !flagWasSet(fs, "out") {
		jsonl, _ := harvest.DailyDefaultOutputPaths(cfg.StateDir, dateLabel)
		*output = jsonl
	}
	if !flagWasSet(fs, "markdown-out") {
		_, markdown := harvest.DailyDefaultOutputPaths(cfg.StateDir, dateLabel)
		*markdownOut = markdown
	}
	outputPath := resolveOutputPath(cfg.StateDir, *output)
	markdownPath := ""
	if strings.TrimSpace(*markdownOut) != "" {
		markdownPath = resolveOutputPath(cfg.StateDir, *markdownOut)
	}
	job := dailyJob{
		Date:         dateLabel,
		Start:        start,
		End:          end,
		OutputPath:   outputPath,
		MarkdownPath: markdownPath,
		ASRLogPath:   harvest.DailyDefaultASRLogPath(cfg.StateDir, dateLabel),
	}
	timings := newDailyStageTimingCollector("daily", dateLabel, dateLabel)
	runErr := runDailyJobs(cfg, client, []dailyJob{job}, dailyFlags.values(), timings, out)
	return finishDailyStageTimings(cfg.StateDir, timings, runErr, out)
}

func runDailyCatchup(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	requestedAt := time.Now()
	defaults := dailyRuntimeDefaults()
	defaultReportDir := harvest.DailyDefaultReportRoot(cfg.StateDir)

	fs := flag.NewFlagSet("daily-catchup", flag.ContinueOnError)
	fs.SetOutput(out)
	fromRaw := fs.String("from", "", "first day; with --recap: exact RFC3339 boundary or Moscow YYYY-MM-DD")
	reportDirRaw := fs.String("report-dir", defaultReportDir, "directory with daily Markdown reports")
	recap := fs.Bool("recap", false, "prepare personal recap sources through the request time, outside completed daily reports")
	toRaw := fs.String("to", "", "recap only: exclusive RFC3339 cutoff; default is command start")
	confirmRecap := fs.String("confirm-recap", "", "recap only: confirm a previously delivered prepared ID, without collecting")
	deliveryRef := fs.String("delivery-ref", "", "recap confirmation: reference to the observed final narrative in its chat")
	dailyFlags := addDailyOptionFlags(fs, defaults)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dailyOpts := dailyFlags.values()
	if *recap {
		if flagWasSet(fs, "report-dir") {
			return fmt.Errorf("--recap stores sources under the private state directory; --report-dir is for completed days")
		}
		return runDailyRecap(cfg, client, dailyOpts, *fromRaw, *toRaw, *confirmRecap, *deliveryRef, requestedAt, out)
	}
	if *toRaw != "" || *confirmRecap != "" || *deliveryRef != "" {
		return fmt.Errorf("--to, --confirm-recap and --delivery-ref require --recap")
	}
	if err := validateDailyOptions(dailyOpts); err != nil {
		return err
	}

	reportDir := resolveReportDirPath(*reportDirRaw)
	plan, err := buildDailyCatchupPlan(cfg, reportDir, *fromRaw, time.Now())
	if err != nil {
		return err
	}
	catchupDates := dailyCatchupDates(plan)
	startDate, endDate := dailyDateBounds(catchupDates)
	timings := newDailyStageTimingCollector("daily-catchup", startDate, endDate)
	if len(plan.Skipped) > 0 {
		for _, skipped := range plan.Skipped {
			fmt.Fprintf(out, "skip date=%s reason=markdown_exists\n", skipped)
		}
	}
	if len(plan.Jobs) == 0 {
		mergedPath := ""
		if len(catchupDates) > 0 {
			renderStart := time.Now()
			mergedPath, err = publishDailyCatchupMarkdown(reportDir, catchupDates)
			stages.ObserveSince(timings.Observe, stages.Render, renderStart)
			if err != nil {
				return finishDailyStageTimings(cfg.StateDir, timings, err, out)
			}
		}
		fmt.Fprintf(out, "catchup up_to_date=true last_report=%s today=%s report_dir=%s skipped=%d",
			plan.LastReport,
			plan.Today,
			reportDir,
			len(plan.Skipped),
		)
		if mergedPath != "" {
			fmt.Fprintf(out, " merged=%s", mergedPath)
		}
		fmt.Fprintln(out)
		return finishDailyStageTimings(cfg.StateDir, timings, nil, out)
	}
	fmt.Fprintf(out, "catchup start=%s end=%s today=%s report_dir=%s planned=%d skipped=%d\n",
		plan.Jobs[0].Date,
		plan.Jobs[len(plan.Jobs)-1].Date,
		plan.Today,
		reportDir,
		len(plan.Jobs),
		len(plan.Skipped),
	)
	checkpointPath := harvest.DailyDialogCheckpointPath(cfg.StateDir)
	previousCheckpoint, checkpointLoadErr := harvest.LoadDailyDialogCheckpoint(checkpointPath)
	checkpointRequest := &dailyCheckpointRequest{
		Previous:         previousCheckpoint,
		LoadErr:          checkpointLoadErr,
		ScopeFingerprint: dailyDialogCheckpointScopeFingerprint(cfg, dailyOpts),
		StartDate:        plan.Jobs[0].Date,
		VerifiedThrough:  plan.Jobs[len(plan.Jobs)-1].Date,
		ForceFull:        strings.TrimSpace(*fromRaw) != "",
	}
	dailyResult, err := runDailyJobsWithCheckpoint(cfg, client, plan.Jobs, dailyOpts, timings, checkpointRequest, out)
	if err != nil {
		return finishDailyStageTimings(cfg.StateDir, timings, err, out)
	}
	renderStart := time.Now()
	mergedPath, err := publishDailyCatchupCompletion(reportDir, catchupDates, checkpointPath, dailyResult.Checkpoint)
	stages.ObserveSince(timings.Observe, stages.Render, renderStart)
	if err != nil {
		return finishDailyStageTimings(cfg.StateDir, timings, err, out)
	}
	fmt.Fprintf(out, "catchup complete=true generated=%d skipped=%d merged=%s checkpoint=%s\n", len(plan.Jobs), len(plan.Skipped), mergedPath, checkpointPath)
	return finishDailyStageTimings(cfg.StateDir, timings, nil, out)
}

type dailyOptionFlags struct {
	dialogLimit         *int
	includeService      *bool
	downloadMedia       *bool
	mediaDir            *string
	mediaLimits         mediaLimitFlags
	transcribeMedia     *bool
	transcribeVideo     *string
	whisperCommand      *string
	whisperModelPath    *string
	whisperGateFilePath *string
	ffmpegCommand       *string
	transcriptDir       *string
	progress            *bool
}

func addDailyOptionFlags(fs *flag.FlagSet, defaults dailyRuntimeConfig) dailyOptionFlags {
	flags := dailyOptionFlags{
		dialogLimit:         fs.Int("dialog-limit", dailyDialogLimitDefault(), "diagnostic dialog cap (0 = all; capped runs are incomplete)"),
		includeService:      fs.Bool("include-service", false, "include Telegram service messages"),
		downloadMedia:       fs.Bool("download-media", true, "download photos and image documents; audio/video is downloaded temporarily for transcription"),
		mediaDir:            fs.String("media-dir", "media", "media output directory, relative to state dir unless absolute"),
		transcribeMedia:     fs.Bool("transcribe", defaults.TranscribeMedia, "transcribe voice/audio/video media; cached transcripts skip media download"),
		transcribeVideo:     fs.String("transcribe-video", harvest.VideoTranscribePhone, "generic video transcription mode: phone, all, or off"),
		whisperCommand:      fs.String("whisper-command", defaults.WhisperCommand, "whisper.cpp Metal server command"),
		whisperModelPath:    fs.String("whisper-model", defaults.WhisperModelPath, "whisper.cpp large-v3-turbo q5_0 model file"),
		whisperGateFilePath: fs.String("whisper-speech-gate-model", defaults.WhisperGateFilePath, "required Silero model for the production whole-file speech gate"),
		ffmpegCommand:       fs.String("ffmpeg-command", defaults.FFmpegCommand, "ffmpeg command for audio extraction and WAV conversion"),
		transcriptDir:       fs.String("transcript-dir", "transcripts", "transcript output directory, relative to state dir unless absolute"),
		progress:            fs.Bool("progress", false, "print per-dialog progress"),
	}
	flags.mediaLimits = addMediaLimitFlags(fs)
	return flags
}

func (f dailyOptionFlags) values() dailyOptions {
	return dailyOptions{
		DialogLimit:          *f.dialogLimit,
		IncludeService:       *f.includeService,
		DownloadMedia:        *f.downloadMedia,
		MediaDir:             *f.mediaDir,
		MaxPhotoBytes:        *f.mediaLimits.photo,
		MaxDocumentBytes:     *f.mediaLimits.document,
		MaxAudioBytes:        *f.mediaLimits.audio,
		MaxVideoBytes:        *f.mediaLimits.video,
		MaxGenericVideoBytes: harvest.DefaultMaxGenericVideoBytes,
		TranscribeMedia:      *f.transcribeMedia,
		VideoTranscribeMode:  *f.transcribeVideo,
		WhisperCommand:       *f.whisperCommand,
		WhisperModelPath:     *f.whisperModelPath,
		WhisperGateFilePath:  *f.whisperGateFilePath,
		FFmpegCommand:        *f.ffmpegCommand,
		TranscriptDir:        *f.transcriptDir,
		Progress:             *f.progress,
	}
}

type dailyOptions struct {
	DialogLimit          int
	IncludeService       bool
	DownloadMedia        bool
	MediaDir             string
	MaxPhotoBytes        int64
	MaxDocumentBytes     int64
	MaxAudioBytes        int64
	MaxVideoBytes        int64
	MaxGenericVideoBytes int64
	TranscribeMedia      bool
	VideoTranscribeMode  string
	WhisperCommand       string
	WhisperModelPath     string
	WhisperGateFilePath  string
	FFmpegCommand        string
	TranscriptDir        string
	Progress             bool
}

type dailyJob struct {
	Date            string
	Start           time.Time
	End             time.Time
	OutputPath      string
	MarkdownPath    string
	ASRLogPath      string
	FullTranscripts bool
}

type dailyCatchupPlan struct {
	Jobs       []dailyJob
	Skipped    []string
	LastReport string
	Today      string
}

func dailyCatchupDates(plan dailyCatchupPlan) []string {
	dates := make([]string, 0, len(plan.Jobs)+len(plan.Skipped))
	dates = append(dates, plan.Skipped...)
	for _, job := range plan.Jobs {
		dates = append(dates, job.Date)
	}
	sort.Strings(dates)
	return dates
}

func dailyDateBounds(dates []string) (string, string) {
	if len(dates) == 0 {
		return "", ""
	}
	return dates[0], dates[len(dates)-1]
}

func dailyCatchupResources(reportDir string, dates []string) []string {
	paths := []string{filepath.Join(reportDir, harvest.DailyLatestCatchupFilename)}
	for _, date := range dates {
		paths = append(paths, filepath.Join(reportDir, date+".md"))
	}
	return paths
}

func publishDailyCatchupMarkdown(reportDir string, dates []string) (path string, err error) {
	err = withOutputLocks(dailyCatchupResources(reportDir, dates), func() error {
		path, err = writeDailyCatchupMarkdown(reportDir, dates)
		return err
	})
	return path, err
}

func writeDailyCatchupMarkdown(reportDir string, dates []string) (string, error) {
	outputPath := filepath.Join(reportDir, harvest.DailyLatestCatchupFilename)
	tempPath, err := createAtomicTextPath(outputPath)
	if err != nil {
		return "", err
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(tempPath)
		}
	}()
	if err := harvest.WriteDailyCatchupMarkdown(harvest.DailyCatchupMarkdownOptions{
		OutputPath: tempPath,
		ReportDir:  reportDir,
		Dates:      dates,
	}); err != nil {
		return "", err
	}
	if err := publishAtomicOutput(tempPath, outputPath); err != nil {
		return "", err
	}
	published = true
	return outputPath, nil
}

func publishDailyCatchupCompletion(
	reportDir string,
	dates []string,
	checkpointPath string,
	checkpoint *harvest.DailyDialogCheckpoint,
) (string, error) {
	var mergedPath string
	paths := dailyCatchupResources(reportDir, dates)
	if checkpoint != nil {
		paths = append(paths, checkpointPath)
	}
	err := withOutputLocks(paths, func() error {
		var err error
		mergedPath, err = writeDailyCatchupMarkdown(reportDir, dates)
		if err != nil {
			return err
		}
		if checkpoint != nil {
			return harvest.SaveDailyDialogCheckpoint(checkpointPath, *checkpoint)
		}
		return nil
	})
	return mergedPath, err
}

func runDailyJobs(cfg config.Config, client *mtproto.Client, jobs []dailyJob, opts dailyOptions, timings *dailyStageTimingCollector, out io.Writer) error {
	_, err := runDailyJobsWithCheckpoint(cfg, client, jobs, opts, timings, nil, out)
	return err
}

type dailyCheckpointRequest struct {
	Previous         harvest.DailyDialogCheckpoint
	LoadErr          error
	ScopeFingerprint string
	StartDate        string
	VerifiedThrough  string
	ForceFull        bool
}

type dailyRunResult struct {
	Stats      harvest.OutgoingStats
	Checkpoint *harvest.DailyDialogCheckpoint
}

func runDailyJobsWithCheckpoint(
	cfg config.Config,
	client *mtproto.Client,
	jobs []dailyJob,
	opts dailyOptions,
	timings *dailyStageTimingCollector,
	checkpointRequest *dailyCheckpointRequest,
	out io.Writer,
) (dailyRunResult, error) {
	if len(jobs) == 0 {
		return dailyRunResult{}, nil
	}
	if err := validateDailyOptions(opts); err != nil {
		return dailyRunResult{}, err
	}
	history := dailyHistoryOptions(cfg, opts)
	if timings != nil {
		history.StageTiming = timings.Observe
		history.DownloadTiming = timings.ObserveDownloadTransfer
		history.DownloadQueueTiming = timings.ObserveDownloadQueueWait
		history.AudioDurationTiming = timings.ObserveAudioDuration
		history.MediaPipelineTiming = timings.ObserveMediaPipeline
	}
	additionalSenderIDsByChat := dailyAdditionalSenderIDsByChat(cfg)
	var result dailyRunResult
	err := withRuntimeLock(cfg, func() error {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return client.RunAuthorized(ctx, func(ctx context.Context, session *mtproto.Session) error {
			accountID := int64(0)
			if checkpointRequest != nil {
				accountStart := time.Now()
				profile, err := session.SelfProfile(ctx)
				stages.ObserveSince(history.StageTiming, stages.TelegramScan, accountStart)
				if err != nil {
					return fmt.Errorf("resolve checkpoint account: %w", err)
				}
				accountID = profile.ID
				history.DialogCheckpoint = evaluateDailyCheckpointRequest(*checkpointRequest, accountID)
				fmt.Fprintf(out, "dialog_checkpoint enabled=%t fallback=%s\n",
					history.DialogCheckpoint.Enabled,
					history.DialogCheckpoint.FallbackReason,
				)
			}
			rangeStats, err := runDailyRangeJobs(ctx, session, history, opts, jobs, additionalSenderIDsByChat, out)
			result.Stats = rangeStats
			if timings != nil {
				timings.ObserveOutgoingStats(rangeStats)
				if checkpointRequest != nil {
					timings.ObserveDialogCheckpoint(history.DialogCheckpoint, rangeStats)
				}
			}
			if err != nil {
				if errors.Is(err, context.Canceled) {
					fmt.Fprintf(out, "interrupted=true start=%s end=%s\n", jobs[0].Date, jobs[len(jobs)-1].Date)
				}
				return err
			}
			if checkpointRequest != nil && rangeStats.Complete {
				checkpoint := harvest.NewDailyDialogCheckpoint(
					accountID,
					checkpointRequest.ScopeFingerprint,
					checkpointRequest.VerifiedThrough,
					rangeStats.DialogHeads,
					time.Now(),
				)
				result.Checkpoint = &checkpoint
			}
			return nil
		})
	})
	return result, err
}

func evaluateDailyCheckpointRequest(request dailyCheckpointRequest, accountID int64) harvest.DailyDialogCheckpointDecision {
	if request.ForceFull {
		return harvest.DailyDialogCheckpointDecision{FallbackReason: "explicit_from"}
	}
	return harvest.EvaluateDailyDialogCheckpoint(
		request.Previous,
		request.LoadErr,
		accountID,
		request.ScopeFingerprint,
		request.StartDate,
	)
}

func validateDailyOptions(opts dailyOptions) error {
	switch strings.TrimSpace(opts.VideoTranscribeMode) {
	case "", harvest.VideoTranscribePhone, harvest.VideoTranscribeAll, harvest.VideoTranscribeOff:
	default:
		return fmt.Errorf("--transcribe-video must be one of: %s, %s, %s", harvest.VideoTranscribePhone, harvest.VideoTranscribeAll, harvest.VideoTranscribeOff)
	}
	if opts.TranscribeMedia {
		transcribeOpts := transcribe.ProductionOptions(
			opts.WhisperCommand,
			opts.WhisperModelPath,
			opts.WhisperGateFilePath,
			opts.FFmpegCommand,
			nil,
		)
		if err := transcribeOpts.Validate(); err != nil {
			return err
		}
	}
	return nil
}

func dailyHistoryOptions(cfg config.Config, opts dailyOptions) harvest.HistoryOptions {
	history := harvest.HistoryOptions{
		BatchSize:            config.DefaultBatchSize,
		MaxBatches:           0,
		DownloadMedia:        opts.DownloadMedia,
		TranscribeMedia:      opts.TranscribeMedia,
		WhisperCommand:       opts.WhisperCommand,
		WhisperModelPath:     opts.WhisperModelPath,
		WhisperGateFilePath:  opts.WhisperGateFilePath,
		FFmpegCommand:        opts.FFmpegCommand,
		MaxPhotoBytes:        opts.MaxPhotoBytes,
		MaxDocumentBytes:     opts.MaxDocumentBytes,
		MaxAudioBytes:        opts.MaxAudioBytes,
		MaxVideoBytes:        opts.MaxVideoBytes,
		MaxGenericVideoBytes: opts.MaxGenericVideoBytes,
		VideoTranscribeMode:  opts.VideoTranscribeMode,
	}
	history.ManualDownloadCommand = "telegram-harvest --profile " + cfg.ProfileName() + " daily-download-media"
	if opts.DownloadMedia {
		history.MediaDir = resolveOutputPath(cfg.StateDir, opts.MediaDir)
	}
	if opts.TranscribeMedia {
		history.TranscriptDir = resolveOutputPath(cfg.StateDir, opts.TranscriptDir)
	}
	return history
}

type dailyRangeDumper interface {
	DumpOutgoingRange(context.Context, harvest.OutgoingRangeOptions, func(harvest.MessageRecord) error) (harvest.OutgoingStats, error)
}

type dailyASRLogs struct {
	paths    map[string]string
	encoders map[string]*json.Encoder
	files    []*os.File
	firstErr error
}

func runDailyRangeJobs(
	ctx context.Context,
	dumper dailyRangeDumper,
	history harvest.HistoryOptions,
	opts dailyOptions,
	jobs []dailyJob,
	additionalSenderIDsByChat map[int64][]int64,
	out io.Writer,
) (result harvest.OutgoingStats, resultErr error) {
	if len(jobs) == 0 {
		return harvest.OutgoingStats{}, nil
	}
	paths := make([]string, 0, len(jobs)*3)
	for _, job := range jobs {
		paths = append(paths, job.OutputPath, job.MarkdownPath, job.ASRLogPath)
	}
	overlap, err := runlock.PathsOverlap(paths...)
	if err != nil {
		return harvest.OutgoingStats{}, err
	}
	if overlap {
		return harvest.OutgoingStats{}, fmt.Errorf("daily JSONL, Markdown and ASR log paths must differ")
	}
	lock, err := runlock.AcquireResources(paths...)
	if err != nil {
		return harvest.OutgoingStats{}, err
	}
	defer func() { resultErr = errors.Join(resultErr, lock.Release()) }()
	for _, path := range paths {
		if path != "" {
			if err := harvest.EnsurePublished(path); err != nil {
				return harvest.OutgoingStats{}, err
			}
		}
	}

	jobs = sortedDailyJobs(jobs)
	asrLogs := newDailyASRLogs(jobs)
	defer func() { _ = asrLogs.Close() }()

	rangeHistory := history
	rangeHistory.Limit = 0
	if len(asrLogs.paths) > 0 {
		rangeHistory.ASRLog = func(event harvest.ASRLogEvent) error {
			job, ok := dailyJobAt(jobs, event.Date)
			if !ok {
				return nil
			}
			return asrLogs.Encode(job.Date, event)
		}
	}
	progress := dailyRangeProgress(out, opts.Progress, jobs[0].Date, jobs[len(jobs)-1].Date)
	records := make([]harvest.MessageRecord, 0)
	rangeStats, err := dumper.DumpOutgoingRange(ctx, harvest.OutgoingRangeOptions{
		Start:                     jobs[0].Start,
		End:                       jobs[len(jobs)-1].End,
		DialogLimit:               opts.DialogLimit,
		IncludeService:            opts.IncludeService,
		AdditionalSenderIDsByChat: additionalSenderIDsByChat,
		IncludeRecord: func(record harvest.MessageRecord) bool {
			_, ok := dailyJobAt(jobs, record.Date)
			return ok
		},
		History:  rangeHistory,
		Progress: progress,
	}, func(record harvest.MessageRecord) error {
		records = append(records, record)
		return nil
	})
	asrErr := asrLogs.Err()
	if err != nil {
		return rangeStats, errors.Join(err, asrErr, asrLogs.Close())
	}
	if asrErr != nil {
		return rangeStats, errors.Join(asrErr, asrLogs.Close())
	}
	if rangeStats.Complete {
		if err := asrLogs.EnsureAll(); err != nil {
			return rangeStats, errors.Join(err, asrLogs.Close())
		}
	}
	if err := asrLogs.Close(); err != nil {
		return rangeStats, err
	}
	if !rangeStats.Complete {
		for _, dialogErr := range rangeStats.DialogErrors {
			fmt.Fprintf(out, "warning dialog_error=%s\n", dialogErr)
		}
		fmt.Fprintf(out, "range start=%s end=%s wrote=%d dialogs=%d attachments=%d transcripts=%d flood_waits=%d complete=false published=false\n",
			jobs[0].Date,
			jobs[len(jobs)-1].Date,
			rangeStats.Records,
			rangeStats.DialogsScanned,
			rangeStats.Attachments,
			rangeStats.Transcripts,
			rangeStats.FloodWaits,
		)
		return rangeStats, fmt.Errorf("daily range %s..%s incomplete; final reports were not published", jobs[0].Date, jobs[len(jobs)-1].Date)
	}

	recordsByDate := partitionDailyRecords(jobs, records)
	publishedRecords := 0
	for _, job := range jobs {
		dayRecords := recordsByDate[job.Date]
		publishedRecords += len(dayRecords)
		stats := dailyStatsFromRange(rangeStats, dayRecords)
		renderStart := time.Now()
		err := publishDailyJob(job, stats, dayRecords)
		stages.ObserveSince(history.StageTiming, stages.Render, renderStart)
		if err != nil {
			return rangeStats, err
		}
		writeDailyJobResult(out, job, stats)
	}
	fmt.Fprintf(out, "range start=%s end=%s collected=%d published=%d dialogs=%d history_dialogs=%d unchanged=%d changed=%d new=%d batches=%d history_data_pages=%d history_empty_proof_pages=%d history_sparse_continuations=%d checkpoint_proof_candidates=%d checkpoint_proof_stops=%d flood_waits=%d complete=true\n",
		jobs[0].Date,
		jobs[len(jobs)-1].Date,
		len(records),
		publishedRecords,
		rangeStats.DialogsScanned,
		rangeStats.DialogsHistoryRPC,
		rangeStats.DialogsUnchanged,
		rangeStats.DialogsChanged,
		rangeStats.DialogsNew,
		rangeStats.Batches,
		rangeStats.HistoryDataPages,
		rangeStats.HistoryEmptyProofPages,
		rangeStats.HistorySparseContinuations,
		rangeStats.CheckpointProofCandidates,
		rangeStats.CheckpointProofStops,
		rangeStats.FloodWaits,
	)
	return rangeStats, nil
}

func dailyRangeProgress(out io.Writer, enabled bool, start string, end string) func(harvest.OutgoingProgress) error {
	return func(progress harvest.OutgoingProgress) error {
		if !enabled {
			return nil
		}
		if progress.Skipped {
			fmt.Fprintf(out, "progress range=%s..%s skipped=true reason=%s chat=%s total=%d flood_waits=%d\n", start, end, progress.SkipReason, progress.Chat.Display, progress.Total, progress.FloodWaits)
			return nil
		}
		if progress.Error != "" {
			fmt.Fprintf(out, "progress range=%s..%s error=true chat=%s detail=%s total=%d batches=%d flood_waits=%d\n", start, end, progress.Chat.Display, progress.Error, progress.Total, progress.Batches, progress.FloodWaits)
			return nil
		}
		fmt.Fprintf(out, "progress range=%s..%s chat=%s records=%d total=%d batches=%d flood_waits=%d\n", start, end, progress.Chat.Display, progress.Records, progress.Total, progress.Batches, progress.FloodWaits)
		return nil
	}
}

func newDailyASRLogs(jobs []dailyJob) *dailyASRLogs {
	logs := &dailyASRLogs{
		paths:    map[string]string{},
		encoders: map[string]*json.Encoder{},
	}
	for _, job := range jobs {
		if strings.TrimSpace(job.ASRLogPath) == "" {
			continue
		}
		logs.paths[job.Date] = job.ASRLogPath
	}
	return logs
}

func (l *dailyASRLogs) Encode(date string, event harvest.ASRLogEvent) error {
	if l == nil {
		return nil
	}
	encoder, err := l.encoder(date)
	if err != nil || encoder == nil {
		l.noteError(err)
		return err
	}
	err = encoder.Encode(event)
	l.noteError(err)
	return err
}

func (l *dailyASRLogs) EnsureAll() error {
	if l == nil {
		return nil
	}
	for date := range l.paths {
		if _, err := l.encoder(date); err != nil {
			return err
		}
	}
	return nil
}

func (l *dailyASRLogs) encoder(date string) (*json.Encoder, error) {
	if encoder := l.encoders[date]; encoder != nil {
		return encoder, nil
	}
	path := strings.TrimSpace(l.paths[date])
	if path == "" {
		return nil, nil
	}
	encoder, file, err := harvest.OpenJSONL(path, false)
	if err != nil {
		return nil, err
	}
	l.encoders[date] = encoder
	l.files = append(l.files, file)
	return encoder, nil
}

func (l *dailyASRLogs) Err() error {
	if l == nil {
		return nil
	}
	return l.firstErr
}

func (l *dailyASRLogs) noteError(err error) {
	if l != nil && err != nil && l.firstErr == nil {
		l.firstErr = err
	}
}

func (l *dailyASRLogs) Close() error {
	if l == nil {
		return nil
	}
	var firstErr error
	for _, file := range l.files {
		if err := file.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	l.files = nil
	return firstErr
}

func sortedDailyJobs(jobs []dailyJob) []dailyJob {
	sorted := append([]dailyJob(nil), jobs...)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Start.Before(sorted[j].Start)
	})
	return sorted
}

func dailyJobAt(jobs []dailyJob, date time.Time) (dailyJob, bool) {
	index := sort.Search(len(jobs), func(i int) bool {
		return jobs[i].End.After(date)
	})
	if index < len(jobs) && !date.Before(jobs[index].Start) && date.Before(jobs[index].End) {
		return jobs[index], true
	}
	return dailyJob{}, false
}

func partitionDailyRecords(jobs []dailyJob, records []harvest.MessageRecord) map[string][]harvest.MessageRecord {
	recordsByDate := make(map[string][]harvest.MessageRecord, len(jobs))
	for _, record := range records {
		job, ok := dailyJobAt(jobs, record.Date)
		if !ok {
			continue
		}
		recordsByDate[job.Date] = append(recordsByDate[job.Date], record)
	}
	return recordsByDate
}

func dailyStatsFromRange(rangeStats harvest.OutgoingStats, records []harvest.MessageRecord) harvest.OutgoingStats {
	stats := rangeStats
	stats.Records = len(records)
	stats.DialogsWithRecords = 0
	stats.Attachments = 0
	stats.Transcripts = 0
	stats.Forwarded = 0
	stats.FirstAt = time.Time{}
	stats.LastAt = time.Time{}
	chats := map[int64]struct{}{}
	for _, record := range records {
		chats[record.Chat.ID] = struct{}{}
		if stats.FirstAt.IsZero() || record.Date.Before(stats.FirstAt) {
			stats.FirstAt = record.Date
		}
		if record.Date.After(stats.LastAt) {
			stats.LastAt = record.Date
		}
		if record.Forward != nil {
			stats.Forwarded++
		}
		for _, attachment := range record.Attachments {
			stats.Attachments++
			if strings.TrimSpace(attachment.Transcript) != "" {
				stats.Transcripts++
			}
		}
	}
	stats.DialogsWithRecords = len(chats)
	return stats
}

func publishDailyJob(job dailyJob, stats harvest.OutgoingStats, records []harvest.MessageRecord) error {
	jsonlTempPath, file, err := createAtomicOutput(job.OutputPath)
	if err != nil {
		return err
	}
	publishedJSONL := false
	defer func() {
		_ = file.Close()
		if !publishedJSONL {
			_ = os.Remove(jsonlTempPath)
		}
	}()
	encoder := json.NewEncoder(file)
	for _, record := range records {
		if err := encoder.Encode(record); err != nil {
			return err
		}
	}
	if err := file.Close(); err != nil {
		return err
	}

	markdownTempPath := ""
	publishedMarkdown := false
	if job.MarkdownPath != "" {
		markdownTempPath, err = createAtomicTextPath(job.MarkdownPath)
		if err != nil {
			return err
		}
		defer func() {
			if !publishedMarkdown {
				_ = os.Remove(markdownTempPath)
			}
		}()
		if err := harvest.WriteDailyMarkdown(harvest.DailyMarkdownOptions{
			OutputPath:      markdownTempPath,
			Date:            job.Date,
			Start:           job.Start,
			End:             job.End,
			Stats:           stats,
			Records:         records,
			FullTranscripts: job.FullTranscripts,
		}); err != nil {
			return err
		}
	}
	if err := publishAtomicOutput(jsonlTempPath, job.OutputPath); err != nil {
		return err
	}
	publishedJSONL = true
	if markdownTempPath != "" {
		if err := publishAtomicOutput(markdownTempPath, job.MarkdownPath); err != nil {
			return err
		}
		publishedMarkdown = true
	}
	return nil
}

func writeDailyJobResult(out io.Writer, job dailyJob, stats harvest.OutgoingStats) {
	fmt.Fprintf(out, "date=%s wrote=%d dialogs=%d dialogs_with_records=%d attachments=%d transcripts=%d out=%s",
		job.Date,
		stats.Records,
		stats.DialogsScanned,
		stats.DialogsWithRecords,
		stats.Attachments,
		stats.Transcripts,
		job.OutputPath,
	)
	if job.MarkdownPath != "" {
		fmt.Fprintf(out, " markdown=%s", job.MarkdownPath)
	}
	if job.ASRLogPath != "" {
		fmt.Fprintf(out, " asr_log=%s", job.ASRLogPath)
	}
	fmt.Fprintf(out, " flood_waits=%d complete=%t\n", stats.FloodWaits, stats.Complete)
}

func createAtomicOutput(path string) (string, *os.File, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil, fmt.Errorf("output path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", nil, fmt.Errorf("prepare output dir: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temp output: %w", err)
	}
	return file.Name(), file, nil
}

func createAtomicTextPath(path string) (string, error) {
	tempPath, file, err := createAtomicOutput(path)
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(tempPath)
		return "", err
	}
	return tempPath, nil
}

func publishAtomicOutput(tempPath string, finalPath string) error {
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o755); err != nil {
		return fmt.Errorf("prepare output dir: %w", err)
	}
	if err := os.Rename(tempPath, finalPath); err != nil {
		return fmt.Errorf("publish %s: %w", finalPath, err)
	}
	return nil
}

type mediaLimitFlags struct {
	photo    *int64
	document *int64
	audio    *int64
	video    *int64
}

func addMediaLimitFlags(fs *flag.FlagSet) mediaLimitFlags {
	return mediaLimitFlags{
		photo:    fs.Int64("max-photo-bytes", harvest.DefaultMaxPhotoBytes, "maximum photo/image bytes to download; 0 disables this cap"),
		document: fs.Int64("max-document-bytes", harvest.DefaultMaxDocumentBytes, "maximum generic document bytes to download; 0 disables this cap"),
		audio:    fs.Int64("max-audio-bytes", harvest.DefaultMaxAudioBytes, "maximum voice/audio bytes to download or transcribe; 0 disables this cap"),
		video:    fs.Int64("max-video-bytes", harvest.DefaultMaxVideoBytes, "maximum video/round-video bytes to download or transcribe; 0 disables this cap"),
	}
}

func applyMediaLimits(opts *harvest.HistoryOptions, limits mediaLimitFlags) {
	if opts == nil {
		return
	}
	opts.MaxPhotoBytes = *limits.photo
	opts.MaxDocumentBytes = *limits.document
	opts.MaxAudioBytes = *limits.audio
	opts.MaxVideoBytes = *limits.video
}

func runDownloadMedia(cfg config.Config, client *mtproto.Client, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("download-media", flag.ContinueOnError)
	fs.SetOutput(out)
	chat := fs.String("chat", "", "typed chat ID, numeric chat ID or @username")
	messageID := fs.Int("message-id", 0, "Telegram message id")
	index := fs.Int("index", 1, "1-based index in the message's attachments")
	outDir := fs.String("out-dir", "media-manual", "download output directory, relative to state dir unless absolute")
	overwrite := fs.Bool("overwrite", false, "replace an existing downloaded file")
	jsonOut := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*chat) == "" {
		return fmt.Errorf("--chat is required")
	}
	if cfg.Mode != config.ModeMain {
		if err := ensureAllowedChat(cfg, *chat); err != nil {
			return err
		}
	}
	if *messageID <= 0 {
		return fmt.Errorf("--message-id must be > 0")
	}
	if *index <= 0 {
		return fmt.Errorf("--index must be > 0")
	}
	if cfg.Mode == config.ModeAccount && cfg.BoundAccountID <= 0 {
		return fmt.Errorf("account %q is not authorized; run `%s` first", cfg.AccountName, cfg.LoginCommand())
	}
	mediaDir := resolveOutputPath(cfg.StateDir, *outDir)
	var result mtproto.DownloadMediaResult
	if err := withReadRuntimeLock(cfg, func() error {
		return client.RunAuthorized(context.Background(), func(ctx context.Context, session *mtproto.Session) error {
			if err := verifyRegisteredReadAccount(ctx, cfg, session); err != nil {
				return err
			}
			var err error
			result, err = session.DownloadMessageMedia(ctx, *chat, *messageID, mtproto.DownloadMediaOptions{
				MediaDir:  mediaDir,
				Index:     *index,
				Overwrite: *overwrite,
			})
			return err
		})
	}); err != nil {
		return err
	}
	if *jsonOut {
		encoder := json.NewEncoder(out)
		encoder.SetIndent("", "  ")
		return encoder.Encode(result)
	}
	fmt.Fprintf(out, "downloaded=true chat=%d message_id=%d index=%d kind=%s path=%s size=%d\n",
		result.Record.Chat.ID,
		result.Record.MessageID,
		*index,
		result.Attachment.Kind,
		result.Attachment.LocalPath,
		result.Attachment.Size,
	)
	return nil
}

func parseHistoryBounds(fromRaw string, toRaw string) (time.Time, time.Time, error) {
	start, err := parseCompactSince(fromRaw)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("--from: %w", err)
	}
	end, err := parseCompactSince(toRaw)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("--to: %w", err)
	}
	if !start.IsZero() && !end.IsZero() && !end.After(start) {
		return time.Time{}, time.Time{}, fmt.Errorf("--to must be after --from")
	}
	return start, end, nil
}

func runCompact(cfg config.Config, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	fs.SetOutput(out)
	input := fs.String("in", "messages.jsonl", "JSONL input path, relative to state dir unless absolute")
	output := fs.String("out", "messages.toon", "compact TOON-style output path, relative to state dir unless absolute")
	sinceRaw := fs.String("since", "", "optional lower date bound, YYYY-MM-DD or RFC3339")
	limit := fs.Int("limit", 0, "maximum newest records to write after filtering; 0 means all")
	includeService := fs.Bool("include-service", false, "include Telegram service messages")
	if err := fs.Parse(args); err != nil {
		return err
	}
	since, err := parseCompactSince(*sinceRaw)
	if err != nil {
		return err
	}
	inputPath := resolveOutputPath(cfg.StateDir, *input)
	outputPath := resolveOutputPath(cfg.StateDir, *output)
	stats, err := harvest.WriteCompactTOON(harvest.CompactOptions{
		InputPath:      inputPath,
		OutputPath:     outputPath,
		Since:          since,
		Limit:          *limit,
		IncludeService: *includeService,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "read=%d wrote=%d skipped=%d in=%s out=%s\n",
		stats.Records,
		stats.Written,
		stats.Skipped,
		inputPath,
		outputPath,
	)
	return nil
}

func runAgentView(cfg config.Config, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("agent-view", flag.ContinueOnError)
	fs.SetOutput(out)
	input := fs.String("in", "messages.jsonl", "JSONL input path, relative to state dir unless absolute")
	outputDir := fs.String("out-dir", "agent-view", "Markdown agent-view output directory, relative to state dir unless absolute")
	sinceRaw := fs.String("since", "", "optional lower date bound, YYYY-MM-DD or RFC3339")
	recent := fs.Int("recent", 300, "number of newest messages to include in all-recent.md")
	includeService := fs.Bool("include-service", false, "include Telegram service messages")
	rebuild := fs.Bool("rebuild", false, "force full agent-view rebuild instead of incremental update")
	if err := fs.Parse(args); err != nil {
		return err
	}
	since, err := parseCompactSince(*sinceRaw)
	if err != nil {
		return err
	}
	inputPath := resolveOutputPath(cfg.StateDir, *input)
	outputPath := resolveOutputPath(cfg.StateDir, *outputDir)
	opts := harvest.AgentViewOptions{
		ProfileName:    cfg.ProfileName(),
		InputPath:      inputPath,
		OutputDir:      outputPath,
		Since:          since,
		RecentLimit:    *recent,
		IncludeService: *includeService,
	}
	var stats harvest.AgentViewStats
	if *rebuild {
		stats, err = harvest.WriteAgentMarkdownView(opts)
	} else {
		stats, err = harvest.UpdateAgentMarkdownView(opts)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "mode=%s read=%d wrote=%d skipped=%d raw_added=%d visible_added=%d chats=%d topics=%d files=%d in=%s out=%s\n",
		stats.Mode,
		stats.Records,
		stats.Written,
		stats.Skipped,
		stats.RawAdded,
		stats.VisibleAdded,
		stats.Chats,
		stats.Topics,
		stats.Files,
		inputPath,
		outputPath,
	)
	return nil
}

func printSyncProgress(out io.Writer, progress harvest.SyncProgress) {
	backfill := progress.State.Backfill
	if backfill == nil {
		return
	}
	fmt.Fprintf(out, "progress complete=%t records=%d batch_records=%d batches=%d oldest_id=%d latest_id=%d next_offset_id=%d flood_waits=%d\n",
		backfill.Complete,
		backfill.Records,
		progress.History.BatchRecords,
		backfill.Batches,
		backfill.OldestID,
		backfill.LatestID,
		backfill.NextOffsetID,
		progress.History.FloodWaits,
	)
}

func printInterruptedSync(out io.Writer, statePath string) {
	state, err := harvest.LoadSyncState(statePath)
	if err != nil || state.Backfill == nil {
		fmt.Fprintln(out, "interrupted=true")
		return
	}
	fmt.Fprintf(out, "interrupted=true complete=%t records=%d batches=%d next_offset_id=%d resume=\"sync --all --chat <same> --name <same>\"\n",
		state.Backfill.Complete,
		state.Backfill.Records,
		state.Backfill.Batches,
		state.Backfill.NextOffsetID,
	)
}

func filterAllowedChats(cfg config.Config, chats []harvest.Chat) []harvest.Chat {
	if cfg.AllowedChatCount() == 0 {
		return chats
	}
	filtered := make([]harvest.Chat, 0, len(chats))
	for _, chat := range chats {
		if cfg.ChatAllowed(fmt.Sprintf("%d", chat.ID)) || (chat.Username != "" && cfg.ChatAllowed(chat.Username)) {
			filtered = append(filtered, chat)
		}
	}
	return filtered
}

func ensureAllowedChat(cfg config.Config, chat string) error {
	if cfg.ChatAllowed(chat) {
		return nil
	}
	kind, id, typed := strings.Cut(strings.TrimSpace(chat), ":")
	if typed && (kind == "user" || kind == "basic_group" || kind == "supergroup" || kind == "channel") {
		if n, err := strconv.ParseInt(id, 10, 64); err == nil && n > 0 && strconv.FormatInt(n, 10) == id && cfg.ChatAllowed(id) {
			return fmt.Errorf("typed selector %q is not allowed; verify the peer type and identity in chats --all --query %s, then use --chat %s only for that matching dialog", chat, id, id)
		}
	}
	return fmt.Errorf("chat %q is outside %s; refusing to read outside study scope; verify the profile and allowed ID or username with chats --all --query", chat, cfg.EnvName("ALLOWED_CHATS"))
}

func verifyRegisteredReadAccount(ctx context.Context, cfg config.Config, session *mtproto.Session) error {
	if cfg.Mode != config.ModeAccount {
		return nil
	}
	self, err := session.SelfProfile(ctx)
	if err != nil {
		return fmt.Errorf("identify authorized account: %w", err)
	}
	if self.ID != cfg.BoundAccountID {
		return fmt.Errorf("authorized Telegram session differs from the registered account")
	}
	return nil
}

func withRuntimeLock(cfg config.Config, fn func() error) (err error) {
	lockPath, err := cfg.RuntimeLockPath()
	if err != nil {
		return err
	}
	lock, err := runlock.Acquire(lockPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	return fn()
}

// Short interactive reads often overlap a collector using the same account.
func withReadRuntimeLock(cfg config.Config, fn func() error) (err error) {
	lockPath, err := cfg.RuntimeLockPath()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	lock, err := runlock.AcquireContext(ctx, lockPath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	return fn()
}

func withOutputLocks(paths []string, fn func() error) (err error) {
	lock, err := runlock.AcquireResources(paths...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Release()) }()
	for _, path := range paths {
		if path != "" {
			if err := harvest.EnsurePublished(path); err != nil {
				return err
			}
		}
	}
	return fn()
}

func resolveOutputPath(stateDir string, output string) string {
	if filepath.IsAbs(output) {
		return output
	}
	return filepath.Join(stateDir, output)
}

func resolveReportDirPath(reportDir string) string {
	reportDir = strings.TrimSpace(reportDir)
	if reportDir == "" || filepath.IsAbs(reportDir) {
		return reportDir
	}
	return filepath.Join(detectProjectRoot(), reportDir)
}

func flagWasSet(fs *flag.FlagSet, name string) bool {
	wasSet := false
	fs.Visit(func(flag *flag.Flag) {
		if flag.Name == name {
			wasSet = true
		}
	})
	return wasSet
}

func parseCompactSince(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	if parsed, err := time.ParseInLocation("2006-01-02", value, moscowLocation()); err == nil {
		return parsed, nil
	}
	return time.Time{}, fmt.Errorf("--since must be YYYY-MM-DD or RFC3339")
}

func parseDailyDate(value string, now time.Time) (string, time.Time, time.Time, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		value = "today"
	}
	moscow := moscowLocation()
	now = now.In(moscow)
	var day time.Time
	switch value {
	case "today":
		day = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, moscow)
	case "yesterday":
		base := now.AddDate(0, 0, -1)
		day = time.Date(base.Year(), base.Month(), base.Day(), 0, 0, 0, 0, moscow)
	default:
		parsed, err := time.ParseInLocation("2006-01-02", value, moscow)
		if err != nil {
			return "", time.Time{}, time.Time{}, fmt.Errorf("--date must be today, yesterday, or YYYY-MM-DD")
		}
		day = parsed
	}
	dateLabel := day.Format("2006-01-02")
	return dateLabel, day, day.AddDate(0, 0, 1), nil
}

func moscowLocation() *time.Location {
	return time.FixedZone("Europe/Moscow", 3*60*60)
}

func moscowDay(now time.Time) time.Time {
	moscow := moscowLocation()
	now = now.In(moscow)
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, moscow)
}

func parseDailyDay(value string) (time.Time, bool) {
	day, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(value), moscowLocation())
	return day, err == nil
}

func buildDailyCatchupPlan(cfg config.Config, reportDir string, fromRaw string, now time.Time) (dailyCatchupPlan, error) {
	today := moscowDay(now)
	plan := dailyCatchupPlan{Today: today.Format("2006-01-02")}

	var start time.Time
	if strings.TrimSpace(fromRaw) != "" {
		day, ok := parseDailyDay(fromRaw)
		if !ok {
			return dailyCatchupPlan{}, fmt.Errorf("--from must be YYYY-MM-DD")
		}
		start = day
		plan.LastReport = "manual:" + day.AddDate(0, 0, -1).Format("2006-01-02")
	} else {
		latest, ok, err := latestDailyReportDate(reportDir, today)
		if err != nil {
			return dailyCatchupPlan{}, err
		}
		if !ok {
			return dailyCatchupPlan{}, fmt.Errorf("no previous daily Markdown reports found in %s; pass --from YYYY-MM-DD for the first catch-up", reportDir)
		}
		start = latest.AddDate(0, 0, 1)
		plan.LastReport = latest.Format("2006-01-02")
	}

	for day := start; day.Before(today); day = day.AddDate(0, 0, 1) {
		date := day.Format("2006-01-02")
		markdownPath := filepath.Join(reportDir, date+".md")
		if fileExists(markdownPath) {
			plan.Skipped = append(plan.Skipped, date)
			continue
		}
		jsonlPath, _ := harvest.DailyDefaultOutputPaths(cfg.StateDir, date)
		plan.Jobs = append(plan.Jobs, dailyJob{
			Date:         date,
			Start:        day,
			End:          day.AddDate(0, 0, 1),
			OutputPath:   jsonlPath,
			MarkdownPath: markdownPath,
			ASRLogPath:   harvest.DailyDefaultASRLogPath(cfg.StateDir, date),
		})
	}
	return plan, nil
}

func latestDailyReportDate(reportDir string, before time.Time) (time.Time, bool, error) {
	entries, err := os.ReadDir(reportDir)
	if os.IsNotExist(err) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	var latest time.Time
	found := false
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if filepath.Ext(name) != ".md" {
			continue
		}
		day, ok := parseDailyDay(strings.TrimSuffix(name, filepath.Ext(name)))
		if !ok || !day.Before(before) {
			continue
		}
		if !found || day.After(latest) {
			latest = day
			found = true
		}
	}
	return latest, found, nil
}

func dailyDialogLimitDefault() int {
	return mtproto.DefaultDailyDialogLimit()
}

func dailyAdditionalSenderIDsByChat(cfg config.Config) map[int64][]int64 {
	if len(cfg.DailyAdditionalSenders) == 0 {
		return nil
	}
	result := make(map[int64][]int64)
	for _, source := range cfg.DailyAdditionalSenders {
		result[source.ChatID] = append(result[source.ChatID], source.SenderID)
	}
	return result
}

func dailyDialogCheckpointScopeFingerprint(cfg config.Config, opts dailyOptions) string {
	dialogLimit := opts.DialogLimit
	if dialogLimit <= 0 {
		dialogLimit = dailyDialogLimitDefault()
	}
	scope := harvest.DailyDialogCheckpointScope{
		Version:        harvest.DailyDialogCheckpointVersion,
		DialogLimit:    dialogLimit,
		IncludeService: opts.IncludeService,
	}
	for _, sender := range cfg.DailyAdditionalSenders {
		scope.AdditionalSenders = append(scope.AdditionalSenders, harvest.DailyDialogScopeSenderRef{
			ChatID:   sender.ChatID,
			SenderID: sender.SenderID,
		})
	}
	return harvest.DailyDialogScopeFingerprint(scope)
}

func dailyTranscribeOptions(opts harvest.HistoryOptions) transcribe.Options {
	return transcribe.ProductionOptions(
		opts.WhisperCommand,
		opts.WhisperModelPath,
		opts.WhisperGateFilePath,
		opts.FFmpegCommand,
		opts.StageTiming,
	)
}

const (
	transcribeFileContractVersion    = 4
	transcribeProfileAdaptiveMedia   = "adaptive-media-v2"
	transcribeValidationRuntimeReady = "runtime-ready"
	transcribeValidationTranscribed  = "transcribed"
	transcribeValidationNoSpeech     = "no-speech"
	transcribeValidationCoverage     = "coverage-validated"
	transcribeValidationFullCoverage = "full-speech-coverage-validated"
	transcribeValidationUnconfirmed  = "speech-coverage-unconfirmed"
)

type transcribeFileResponse struct {
	ContractVersion   int                     `json:"contract_version"`
	Status            string                  `json:"status"`
	ProfileID         string                  `json:"profile_id"`
	ValidationStatus  string                  `json:"validation_status"`
	Text              string                  `json:"text,omitempty"`
	SpeechDetected    bool                    `json:"speech_detected"`
	MetalConfirmed    bool                    `json:"metal_confirmed"`
	Engine            string                  `json:"engine"`
	Backend           transcribe.Descriptor   `json:"backend"`
	FFmpeg            time.Duration           `json:"ffmpeg"`
	ModelColdStart    time.Duration           `json:"model_cold_start"`
	SpeechGate        time.Duration           `json:"speech_gate"`
	LongFormPrep      time.Duration           `json:"long_form_preparation"`
	LanguageDetection time.Duration           `json:"language_detection"`
	LeadingOffset     float64                 `json:"leading_speech_offset_seconds,omitempty"`
	Diagnostics       *transcribe.Diagnostics `json:"diagnostics,omitempty"`
	Strategy          string                  `json:"strategy,omitempty"`
	RouteReason       string                  `json:"route_reason,omitempty"`
	Inference         time.Duration           `json:"inference"`
	Total             time.Duration           `json:"total"`
}

func runTranscribeFile(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("transcribe-file", flag.ContinueOnError)
	fs.SetOutput(out)
	inputPath := fs.String("input", "", "local audio or video input path")
	outputPath := fs.String("output", "", "plain UTF-8 transcript output path")
	language := fs.String("language", transcribe.ProductionLanguage, "spoken language: auto, ru, or en (no translation)")
	check := fs.Bool("check", false, "validate the configured production ASR runtime and exit")
	requireFullSpeech := fs.Bool("require-full-speech-coverage", false, "require timestamped transcript coverage of every detected speech interval")
	reportFullSpeech := fs.Bool("report-full-speech-coverage", false, "check full speech coverage and annotate uncertain parts of a usable transcript")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("transcribe-file takes no positional arguments")
	}
	if *requireFullSpeech && *reportFullSpeech {
		return fmt.Errorf("--require-full-speech-coverage and --report-full-speech-coverage are mutually exclusive")
	}
	switch *language {
	case "auto", "ru", "en":
	default:
		return fmt.Errorf("--language must be auto, ru, or en")
	}
	defaults := dailyRuntimeDefaults()
	opts := transcribe.ProductionOptions(
		defaults.WhisperCommand,
		defaults.WhisperModelPath,
		defaults.WhisperGateFilePath,
		defaults.FFmpegCommand,
		nil,
	)
	opts.RequireFullSpeechCoverage = *requireFullSpeech
	opts.ReportFullSpeechCoverage = *reportFullSpeech
	opts.Language = *language
	opts.DistributedLanguageProbe = *language == "auto"
	if err := opts.ValidateRuntime(); err != nil {
		return fmt.Errorf("production ASR runtime: %w", err)
	}
	if *check {
		return writeTranscribeFileResponse(out, transcribeFileResponse{
			ContractVersion:  transcribeFileContractVersion,
			Status:           "ok",
			ProfileID:        transcribeProfileAdaptiveMedia,
			ValidationStatus: transcribeValidationRuntimeReady,
			Engine:           opts.EngineName(),
			Backend:          opts.Descriptor(),
		})
	}
	if strings.TrimSpace(*inputPath) == "" || strings.TrimSpace(*outputPath) == "" {
		return fmt.Errorf("transcribe-file requires --input and --output")
	}
	inputAbs, err := filepath.Abs(*inputPath)
	if err != nil {
		return fmt.Errorf("resolve transcribe input: %w", err)
	}
	outputAbs, err := filepath.Abs(*outputPath)
	if err != nil {
		return fmt.Errorf("resolve transcript output: %w", err)
	}
	if samePath(inputAbs, outputAbs) {
		return fmt.Errorf("transcript output must differ from media input")
	}
	info, err := os.Stat(inputAbs)
	if err != nil {
		return fmt.Errorf("inspect transcribe input: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("transcribe input must be a non-empty regular file")
	}
	outputInfo, err := os.Stat(outputAbs)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect transcript output: %w", err)
	}
	if err == nil && os.SameFile(info, outputInfo) {
		return fmt.Errorf("transcript output must differ from media input")
	}
	if err := os.MkdirAll(filepath.Dir(outputAbs), 0o700); err != nil {
		return fmt.Errorf("prepare transcript dir: %w", err)
	}
	transcriptPath, err := createAtomicTextPath(outputAbs)
	if err != nil {
		return err
	}
	defer os.Remove(transcriptPath)
	result, err := transcribe.RunDetailed(ctx, opts, inputAbs, transcriptPath)
	if err != nil {
		return err
	}
	speechDetected := result.SpeechDetected
	if speechDetected && strings.TrimSpace(result.Text) == "" {
		return fmt.Errorf("speech detected but transcription returned no usable text")
	}
	validationStatus := transcribeValidationTranscribed
	if !speechDetected {
		validationStatus = transcribeValidationNoSpeech
	}
	if *requireFullSpeech || *reportFullSpeech {
		if !speechDetected || result.Diagnostics == nil ||
			result.Diagnostics.SourceAudioDurationSeconds <= 0 {
			return fmt.Errorf("adaptive result did not produce a usable timestamped transcript")
		}
		switch {
		case result.Diagnostics.FullSpeechCoverageValidated:
			validationStatus = transcribeValidationFullCoverage
		case *reportFullSpeech && result.Diagnostics.SpeechCoverageUnconfirmed:
			validationStatus = transcribeValidationUnconfirmed
		default:
			return fmt.Errorf("adaptive result did not prove full speech coverage")
		}
	} else if result.Strategy == transcribe.StrategyLongForm {
		if result.Diagnostics == nil || !result.Diagnostics.CoverageValidated {
			return fmt.Errorf("adaptive long-form result did not prove trailing speech coverage")
		}
		validationStatus = transcribeValidationCoverage
	}
	inference := result.ASRDuration - result.SpeechGateDuration - result.LongFormPreparationDuration
	if inference < 0 {
		inference = 0
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publishAtomicOutput(transcriptPath, outputAbs); err != nil {
		return err
	}
	return writeTranscribeFileResponse(out, transcribeFileResponse{
		ContractVersion:   transcribeFileContractVersion,
		Status:            "ok",
		ProfileID:         transcribeProfileAdaptiveMedia,
		ValidationStatus:  validationStatus,
		Text:              result.Text,
		SpeechDetected:    speechDetected,
		MetalConfirmed:    speechDetected,
		Engine:            result.Engine,
		Backend:           result.Backend,
		FFmpeg:            result.FFmpegDuration,
		ModelColdStart:    result.ModelColdStartDuration,
		SpeechGate:        result.SpeechGateDuration,
		LongFormPrep:      result.LongFormPreparationDuration,
		LanguageDetection: result.LanguageDetectionDuration,
		LeadingOffset:     result.LeadingSpeechOffset,
		Diagnostics:       result.Diagnostics,
		Strategy:          result.Strategy,
		RouteReason:       result.RouteReason,
		Inference:         inference,
		Total:             result.TotalDuration,
	})
}

func writeTranscribeFileResponse(out io.Writer, value transcribeFileResponse) error {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

type dailyRuntimeConfig struct {
	TranscribeMedia     bool
	WhisperCommand      string
	WhisperModelPath    string
	WhisperGateFilePath string
	FFmpegCommand       string
}

func dailyRuntimeDefaults() dailyRuntimeConfig {
	ffmpegCommand := firstEnvValue("TG_HARVEST_DAILY_FFMPEG_COMMAND")
	if ffmpegCommand == "" {
		ffmpegCommand = transcribe.DefaultFFmpegCommand
	}
	whisperCommand := firstEnvValue("TG_HARVEST_DAILY_WHISPER_COMMAND")
	if whisperCommand == "" {
		whisperCommand = defaultLocalWhisperCommandPath()
	}
	whisperModelPath := firstEnvValue("TG_HARVEST_DAILY_WHISPER_MODEL_PATH")
	if whisperModelPath == "" {
		whisperModelPath = defaultLocalWhisperModelPath()
	}
	whisperSpeechGatePath := firstEnvValue("TG_HARVEST_DAILY_WHISPER_SPEECH_GATE_MODEL_PATH")
	if whisperSpeechGatePath == "" {
		whisperSpeechGatePath = defaultLocalWhisperSpeechGateModelPath()
	}
	configured := strings.TrimSpace(whisperCommand) != "" &&
		strings.TrimSpace(whisperModelPath) != "" &&
		strings.TrimSpace(whisperSpeechGatePath) != ""
	return dailyRuntimeConfig{
		TranscribeMedia:     configured,
		WhisperCommand:      whisperCommand,
		WhisperModelPath:    whisperModelPath,
		WhisperGateFilePath: whisperSpeechGatePath,
		FFmpegCommand:       ffmpegCommand,
	}
}

func defaultLocalWhisperCommandPath() string {
	projectRoot := detectProjectRoot()
	if projectRoot == "" {
		return ""
	}
	candidates := []string{
		filepath.Join(projectRoot, "bin", "whisper-server-metal"),
		filepath.Join(projectRoot, ".state", "asr-runtime", "whisper.cpp", "build-metal", "bin", "whisper-server"),
	}
	for _, candidate := range candidates {
		if fileExists(candidate) {
			return candidate
		}
	}
	return ""
}

func defaultLocalWhisperModelPath() string {
	projectRoot := detectProjectRoot()
	if projectRoot == "" {
		return ""
	}
	candidate := filepath.Join(projectRoot, ".state", "asr-runtime", "whisper.cpp", "models", "ggml-large-v3-turbo-q5_0.bin")
	if fileExists(candidate) {
		return candidate
	}
	return ""
}

func defaultLocalWhisperSpeechGateModelPath() string {
	projectRoot := detectProjectRoot()
	if projectRoot == "" {
		return ""
	}
	candidate := filepath.Join(projectRoot, ".state", "asr-runtime", "whisper.cpp", "models", "ggml-silero-v6.2.0.bin")
	if fileExists(candidate) {
		return candidate
	}
	return ""
}

func firstEnvValue(keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

func resolveCommand(command string) (string, bool) {
	command = strings.TrimSpace(command)
	if command == "" {
		return "", false
	}
	if resolved, err := exec.LookPath(command); err == nil {
		return resolved, true
	}
	if fileExists(command) {
		return command, true
	}
	return "", false
}

func oneLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func detectProjectRoot() string {
	if executable, err := os.Executable(); err == nil {
		if path, err := filepath.EvalSymlinks(executable); err == nil {
			bin := filepath.Dir(path)
			root := filepath.Dir(bin)
			if filepath.Base(path) == "telegram-harvest" && filepath.Base(bin) == "bin" && isProjectRoot(root) {
				return root
			}
		}
	}
	if _, file, _, ok := runtime.Caller(0); ok && filepath.IsAbs(file) {
		root := filepath.Clean(filepath.Join(filepath.Dir(file), "../.."))
		if isProjectRoot(root) {
			return root
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return cwd
}

func isProjectRoot(path string) bool {
	data, err := os.ReadFile(filepath.Join(path, "go.mod"))
	if err != nil {
		return false
	}
	firstLine, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(firstLine)
	return len(fields) == 2 && fields[0] == "module" && fields[1] == "github.com/chupakobra6/telegram-harvest"
}

func loadToolDotEnv(projectRoot string) error {
	return config.LoadDotEnv(filepath.Join(projectRoot, ".env"))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func samePath(left, right string) bool {
	if left == "" || right == "" {
		return false
	}
	leftAbs, err := filepath.Abs(left)
	if err != nil {
		return false
	}
	rightAbs, err := filepath.Abs(right)
	if err != nil {
		return false
	}
	return leftAbs == rightAbs
}
