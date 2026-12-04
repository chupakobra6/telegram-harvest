package mtproto

import (
	"context"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"

	"github.com/gotd/td/tg"
)

const (
	arinaBotUsername = "ArinaMathMaterialsBot"
	arinaMenuURL     = "https://arina.starskyproject.com/"
	arinaMenuLabel   = "Материалы"
)

// RequestArinaWebView accepts only the confirmed main account and Arina's bot
// menu. The result is a credential, which the caller must keep off diagnostics.
func (s *Session) RequestArinaWebView(ctx context.Context) (string, error) {
	self, err := s.SelfProfile(ctx)
	if err != nil {
		return "", errors.New("cannot verify the authorized main account")
	}
	if self.ID != mainAccountID || !strings.EqualFold(self.Username, SavedMessagesMainUsername) {
		return "", errors.New("active session differs from the authorized main account")
	}

	var resolved *tg.ContactsResolvedPeer
	if err := s.performRPC(ctx, "resolve_username", func(ctx context.Context) error {
		var err error
		resolved, err = s.raw.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: arinaBotUsername})
		return err
	}); err != nil {
		return "", errors.New("cannot resolve the Arina materials bot")
	}
	peer, ok := resolved.Peer.(*tg.PeerUser)
	if !ok || peer.UserID <= 0 {
		return "", errors.New("unexpected peer for the Arina materials bot")
	}
	var user *tg.InputUser
	for _, entry := range resolved.Users {
		bot, ok := entry.(*tg.User)
		if ok && bot.ID == peer.UserID && bot.Bot && !bot.Deleted && !bot.Min && bot.AccessHash != 0 && strings.EqualFold(bot.Username, arinaBotUsername) {
			user = &tg.InputUser{UserID: bot.ID, AccessHash: bot.AccessHash}
			break
		}
	}
	if user == nil {
		return "", errors.New("resolved account is not the Arina materials bot")
	}

	var full *tg.UsersUserFull
	if err := s.performRPC(ctx, "get_bot_menu", func(ctx context.Context) error {
		var err error
		full, err = s.raw.UsersGetFullUser(ctx, user)
		return err
	}); err != nil {
		return "", errors.New("cannot read the Arina materials bot menu")
	}
	info, hasInfo := full.FullUser.GetBotInfo()
	infoID, hasInfoID := info.GetUserID()
	menu, _ := info.GetMenuButton()
	button, ok := menu.(*tg.BotMenuButton)
	if !hasInfo || full.FullUser.ID != user.UserID || (hasInfoID && infoID != user.UserID) || !ok || button.Text != arinaMenuLabel || button.URL != arinaMenuURL {
		return "", errors.New("unexpected Arina materials menu button")
	}

	request := &tg.MessagesRequestWebViewRequest{
		FromBotMenu: true,
		Bot:         user,
		Peer:        &tg.InputPeerUser{UserID: user.UserID, AccessHash: user.AccessHash},
		Platform:    "tdesktop",
	}
	request.SetURL(button.URL)
	var view *tg.WebViewResultURL
	if err := s.performRPC(ctx, "request_webview", func(ctx context.Context) error {
		var err error
		view, err = s.raw.MessagesRequestWebView(ctx, request)
		return err
	}); err != nil {
		return "", errors.New("cannot request the Arina WebView launch from Telegram")
	}
	if !validArinaLaunchURL(view.URL) {
		return "", errors.New("invalid Arina WebView launch returned by Telegram")
	}
	return view.URL, nil
}

func validArinaLaunchURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "arina.starskyproject.com" || u.User != nil || u.EscapedPath() != "/" {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return false
	}
	for _, key := range []string{"tgWebAppData", "hash", "signature", "auth_date", "user", "query_id"} {
		if query.Has(key) {
			return false
		}
	}
	fragment, err := url.ParseQuery(u.EscapedFragment())
	if err != nil || len(fragment["tgWebAppData"]) != 1 {
		return false
	}
	data, err := url.ParseQuery(fragment.Get("tgWebAppData"))
	if err != nil || len(data["hash"]) != 1 {
		return false
	}
	for _, key := range []string{"signature", "auth_date", "user", "query_id"} {
		if len(data[key]) > 1 {
			return false
		}
	}
	hash := data.Get("hash")
	_, err = hex.DecodeString(hash)
	return err == nil && len(hash) == 64
}
