package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/chupakobra6/telegram-harvest/internal/runlock"
)

const (
	DefaultSessionPath     = ".sessions/study.json"
	DefaultStateDir        = ".state"
	DefaultMainSessionPath = ".sessions/main.json"
	DefaultMainStateDir    = ".state/daily"
	// Static floor selected by live sequential calibration. Lower
	// 400-450 ms candidates produced FloodWait under a sustained 103-RPC burst.
	DefaultRPCSpacingMS = 500
	// Project cap for Telegram history/search requests.
	DefaultBatchSize = 100
	// One full history batch for non-backfill reads; use --all for exhaustive scans.
	DefaultHistoryLimit = 100
)

type Config struct {
	Mode                   Mode
	AccountName            string
	BoundAccountID         int64
	AppID                  int
	AppHash                string
	Phone                  string
	Password               string
	SessionPath            string
	StateDir               string
	AllowedChats           []string
	DailyAdditionalSenders []DailyAdditionalSender
	RPCSpacing             time.Duration
}

type DailyAdditionalSender struct {
	ChatID   int64
	SenderID int64
}

type Mode string

const (
	ModeStudy   Mode = "study"
	ModeMain    Mode = "main"
	ModeAccount Mode = "account"
)

func LoadStudy() (Config, error) {
	return loadMode(ModeStudy, DefaultSessionPath, DefaultStateDir)
}

func LoadMain() (Config, error) {
	return loadMode(ModeMain, DefaultMainSessionPath, DefaultMainStateDir)
}

func LoadProfile(profile string) (Config, error) {
	switch profile {
	case "main":
		return LoadMain()
	case "study":
		return LoadStudy()
	case "":
		return Config{}, fmt.Errorf("profile is required; use main, study, or a registered account name")
	default:
		return LoadAccount(profile)
	}
}

func LoadAccount(name string) (Config, error) {
	account, dir, err := ReadAccount(name)
	if err != nil {
		return Config{}, err
	}
	var api Config
	switch account.APIProfile {
	case "main":
		api, err = LoadMain()
	case "study":
		api, err = LoadStudy()
	default:
		return Config{}, fmt.Errorf("account %q has invalid API profile", name)
	}
	if err != nil {
		return Config{}, err
	}
	return Config{
		Mode: ModeAccount, AccountName: name, BoundAccountID: account.AccountID,
		AppID: api.AppID, AppHash: api.AppHash,
		SessionPath: filepath.Join(dir, "session.json"),
		StateDir:    filepath.Join(dir, "state"),
		RPCSpacing:  time.Duration(DefaultRPCSpacingMS) * time.Millisecond,
	}, nil
}

func (c Config) ProfileName() string {
	switch c.Mode {
	case ModeMain, ModeStudy:
		return string(c.Mode)
	case ModeAccount:
		if validateAccountName(c.AccountName) == nil {
			return c.AccountName
		}
	}
	return ""
}

func loadMode(mode Mode, defaultSessionPath string, defaultStateDir string) (Config, error) {
	if mode != ModeMain && mode != ModeStudy {
		return Config{}, fmt.Errorf("invalid built-in profile mode %q", mode)
	}
	get := func(suffix string) string { return strings.TrimSpace(os.Getenv(envKey(mode, suffix))) }
	var appID int
	if raw := get("APP_ID"); raw != "" {
		id, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("%s must be an integer: %w", envKey(mode, "APP_ID"), err)
		}
		appID = id
	}
	allowedChatsRaw := get("ALLOWED_CHATS")
	allowedChats := splitList(allowedChatsRaw)
	if allowedChatsRaw != "" && len(allowedChats) == 0 {
		return Config{}, fmt.Errorf("%s must contain at least one chat", envKey(mode, "ALLOWED_CHATS"))
	}
	additionalSenders := []DailyAdditionalSender(nil)
	if mode == ModeMain {
		senders, err := parseDailyAdditionalSenders(get("ADDITIONAL_SENDERS"))
		if err != nil {
			return Config{}, fmt.Errorf("%s: %w", envKey(mode, "ADDITIONAL_SENDERS"), err)
		}
		additionalSenders = senders
	}
	return Config{
		Mode:                   mode,
		AppID:                  appID,
		AppHash:                get("APP_HASH"),
		Phone:                  get("PHONE"),
		Password:               get("PASSWORD"),
		SessionPath:            defaultString(get("SESSION_PATH"), defaultSessionPath),
		StateDir:               defaultString(get("STATE_DIR"), defaultStateDir),
		AllowedChats:           allowedChats,
		DailyAdditionalSenders: additionalSenders,
		RPCSpacing:             time.Duration(DefaultRPCSpacingMS) * time.Millisecond,
	}, nil
}

func envKey(mode Mode, suffix string) string {
	if mode == ModeMain {
		return "TG_HARVEST_DAILY_" + suffix
	}
	if mode == ModeStudy {
		return "TG_HARVEST_STUDY_" + suffix
	}
	return ""
}

func (c Config) ValidateLogin() error {
	return c.ValidateRuntime()
}

func (c Config) ChatAllowed(chat string) bool {
	if len(c.AllowedChats) == 0 {
		return true
	}
	key := chatKey(chat)
	if key == "" {
		return false
	}
	for _, allowed := range c.AllowedChats {
		if chatKey(allowed) == key {
			return true
		}
	}
	return false
}

func (c Config) AllowedChatCount() int {
	return len(c.AllowedChats)
}

func (c Config) DailyAdditionalSenderCount() int {
	return len(c.DailyAdditionalSenders)
}

func (c Config) ValidateRuntime() error {
	if c.ProfileName() == "" {
		return fmt.Errorf("invalid or missing profile for mode %q", c.Mode)
	}
	if c.AppID == 0 {
		return fmt.Errorf("%s is required", c.EnvName("APP_ID"))
	}
	if strings.TrimSpace(c.AppHash) == "" {
		return fmt.Errorf("%s is required", c.EnvName("APP_HASH"))
	}
	if strings.TrimSpace(c.SessionPath) == "" {
		return fmt.Errorf("%s is required", c.EnvName("SESSION_PATH"))
	}
	if strings.TrimSpace(c.StateDir) == "" {
		return fmt.Errorf("%s is required", c.EnvName("STATE_DIR"))
	}
	if c.RPCSpacing <= 0 {
		return fmt.Errorf("rpc spacing must be > 0")
	}
	return nil
}

func (c Config) WithRoot(root string) Config {
	if root == "" {
		return c
	}
	c.SessionPath = resolvePath(root, c.SessionPath)
	c.StateDir = resolvePath(root, c.StateDir)
	return c
}

func (c Config) EnvName(suffix string) string {
	if c.Mode == ModeAccount {
		return "API credentials of the account's selected main/study profile"
	}
	return envKey(c.Mode, suffix)
}

func (c Config) LoginCommand() string {
	return "telegram-harvest --profile " + c.ProfileName() + " login"
}

func (c Config) RuntimeLockPath() (string, error) {
	sessionPath := strings.TrimSpace(c.SessionPath)
	if sessionPath == "" {
		switch c.Mode {
		case ModeMain:
			sessionPath = DefaultMainSessionPath
		case ModeStudy:
			sessionPath = DefaultSessionPath
		case ModeAccount:
			return "", nil
		default:
			return "", fmt.Errorf("no default session for mode %q", c.Mode)
		}
	}
	info, err := os.Lstat(sessionPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect session for runtime lock: %w", err)
	}
	// A symlink on the final component needs the target's sidecar. For a
	// directory symlink the original sidecar already resolves to the same inode.
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		sessionPath, err = runlock.CanonicalPath(sessionPath)
		if err != nil {
			return "", fmt.Errorf("resolve session for runtime lock: %w", err)
		}
	}
	return sessionPath + ".runtime.lock", nil
}

func defaultString(value string, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

func parseDailyAdditionalSenders(value string) ([]DailyAdditionalSender, error) {
	items := splitList(value)
	result := make([]DailyAdditionalSender, 0, len(items))
	seen := make(map[DailyAdditionalSender]struct{}, len(items))
	for _, item := range items {
		parts := strings.Split(item, ":")
		if len(parts) != 2 {
			return nil, fmt.Errorf("expected comma-separated chat_id:sender_id pairs")
		}
		chatID, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil || chatID == 0 {
			return nil, fmt.Errorf("invalid chat id in %q", item)
		}
		senderID, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || senderID == 0 {
			return nil, fmt.Errorf("invalid sender id in %q", item)
		}
		source := DailyAdditionalSender{ChatID: chatID, SenderID: senderID}
		if _, ok := seen[source]; ok {
			continue
		}
		seen[source] = struct{}{}
		result = append(result, source)
	}
	return result, nil
}

func splitList(value string) []string {
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\t' || r == ' '
	})
	result := make([]string, 0, len(fields))
	seen := map[string]struct{}{}
	for _, field := range fields {
		trimmed := strings.TrimSpace(field)
		key := chatKey(trimmed)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, trimmed)
	}
	return result
}

func chatKey(value string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "@"))
}

func resolvePath(root string, value string) string {
	if value == "" || filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(root, value)
}
