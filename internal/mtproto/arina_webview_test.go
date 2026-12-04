package mtproto

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func TestRequestArinaWebViewChecksKnownMenuAndReturnsOriginal(t *testing.T) {
	data := "auth_date=42&query_id=synthetic&hash=" + strings.Repeat("a", 64)
	fragment := "#tgWebAppVersion=9.0&tgWebAppData=" + url.QueryEscape(data)
	original := arinaMenuURL + "?source=menu" + fragment
	for _, tc := range []struct {
		name  string
		stage string
		alter func(*arinaWebViewWire)
	}{
		{"matched", "", nil},
		{"wrong numeric self", "self", func(w *arinaWebViewWire) { w.self.ID++ }},
		{"wrong username", "self", func(w *arinaWebViewWire) { w.self.Username = "other" }},
		{"unmatched peer", "bot", func(w *arinaWebViewWire) { w.peerID++ }},
		{"not a bot", "bot", func(w *arinaWebViewWire) { w.bot.Bot = false }},
		{"different bot handle", "bot", func(w *arinaWebViewWire) { w.bot.Username = "other" }},
		{"wrong full user", "menu", func(w *arinaWebViewWire) { w.botFull.ID++ }},
		{"unexpected BotInfo id", "menu", func(w *arinaWebViewWire) { w.botFull.BotInfo.SetUserID(99) }},
		{"missing menu", "menu", func(w *arinaWebViewWire) { w.botFull.BotInfo = tg.BotInfo{} }},
		{"wrong menu label", "menu", func(w *arinaWebViewWire) { w.button.Text = "Other" }},
		{"foreign menu origin", "menu", func(w *arinaWebViewWire) { w.button.URL = "https://elsewhere.invalid/" }},
		{"menu supplied query or fragment", "menu", func(w *arinaWebViewWire) { w.button.URL += "?x=1#data" }},
		{"API refusal", "webview", func(w *arinaWebViewWire) { w.denied = true }},
		{"foreign result origin", "webview", func(w *arinaWebViewWire) { w.result = "https://elsewhere.invalid/" + fragment }},
		{"HTTP result", "webview", func(w *arinaWebViewWire) { w.result = "http://arina.starskyproject.com/" + fragment }},
		{"userinfo in result", "webview", func(w *arinaWebViewWire) { w.result = "https://elsewhere.invalid@arina.starskyproject.com/" + fragment }},
		{"escaped result path", "webview", func(w *arinaWebViewWire) { w.result = "https://arina.starskyproject.com%2F" + fragment }},
		{"other result path", "webview", func(w *arinaWebViewWire) { w.result = arinaMenuURL + "foreign" + fragment }},
		{"credential in result query", "webview", func(w *arinaWebViewWire) { w.result = arinaMenuURL + "?tgWebAppData=synthetic" + fragment }},
		{"malformed result", "webview", func(w *arinaWebViewWire) { w.result += "%" }},
		{"duplicate credentials", "webview", func(w *arinaWebViewWire) { w.result += "&tgWebAppData=duplicate" }},
		{"duplicate hash", "webview", func(w *arinaWebViewWire) { w.result += url.QueryEscape("&hash=duplicate") }},
		{"missing signature material", "webview", func(w *arinaWebViewWire) { w.result = arinaMenuURL + "#tgWebAppData=empty" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := newArinaWebViewWire(t, original)
			if tc.alter != nil {
				tc.alter(wire)
			}
			session := &Session{raw: tg.NewClient(wire)}
			result, err := session.RequestArinaWebView(context.Background())
			want := []string{"self", "bot", "menu", "webview"}
			for i, call := range want {
				if call == tc.stage {
					want = want[:i+1]
					break
				}
			}
			if !reflect.DeepEqual(wire.calls, want) {
				t.Fatalf("unexpected calls: %v; want %v", wire.calls, want)
			}
			if tc.stage == "" {
				if err != nil || result != original {
					t.Fatal("original launch was not returned unchanged")
				}
				return
			}
			if err == nil || result != "" || strings.Contains(err.Error(), original) {
				t.Fatal("refusal passed a credential to the caller or diagnostics")
			}
		})
	}
}

type arinaWebViewWire struct {
	t       *testing.T
	self    *tg.User
	bot     *tg.User
	peerID  int64
	botFull *tg.UserFull
	button  *tg.BotMenuButton
	result  string
	denied  bool
	calls   []string
}

func newArinaWebViewWire(t *testing.T, result string) *arinaWebViewWire {
	bot := &tg.User{ID: 47, AccessHash: 63, Bot: true, Username: arinaBotUsername}
	button := &tg.BotMenuButton{Text: arinaMenuLabel, URL: arinaMenuURL}
	info := tg.BotInfo{}
	info.SetMenuButton(button)
	info.SetUserID(bot.ID)
	full := &tg.UserFull{ID: bot.ID}
	full.SetBotInfo(info)
	return &arinaWebViewWire{
		t: t, bot: bot, botFull: full, peerID: bot.ID, button: button, result: result,
		self: &tg.User{ID: mainAccountID, Username: SavedMessagesMainUsername},
	}
}

func (w *arinaWebViewWire) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	var response bin.Encoder
	switch req := input.(type) {
	case *tg.UsersGetFullUserRequest:
		switch target := req.ID.(type) {
		case *tg.InputUserSelf:
			w.calls = append(w.calls, "self")
			response = &tg.UsersUserFull{FullUser: tg.UserFull{ID: w.self.ID}, Users: []tg.UserClass{w.self}}
		case *tg.InputUser:
			w.calls = append(w.calls, "menu")
			if target.UserID != w.bot.ID || target.AccessHash != w.bot.AccessHash {
				w.t.Fatal("menu requested for a different bot")
			}
			response = &tg.UsersUserFull{FullUser: *w.botFull}
		default:
			w.t.Fatal("unknown full user request")
		}
	case *tg.ContactsResolveUsernameRequest:
		w.calls = append(w.calls, "bot")
		if req.Username != arinaBotUsername {
			w.t.Fatal("wrong bot handle requested")
		}
		response = &tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: w.peerID}, Users: []tg.UserClass{w.bot}}
	case *tg.MessagesRequestWebViewRequest:
		w.calls = append(w.calls, "webview")
		bot, botOK := req.Bot.(*tg.InputUser)
		peer, peerOK := req.Peer.(*tg.InputPeerUser)
		if !botOK || !peerOK || bot.UserID != w.bot.ID || peer.UserID != bot.UserID || peer.AccessHash != bot.AccessHash ||
			!req.FromBotMenu || req.Platform != "tdesktop" || req.URL != arinaMenuURL || req.SendAs != nil || req.ReplyTo != nil || req.Silent {
			w.t.Fatal("WebView request differs from the verified menu and peer")
		}
		if w.denied {
			return errors.New(w.result)
		}
		response = &tg.WebViewResultURL{URL: w.result}
	default:
		w.t.Fatalf("unexpected RPC: %T", input)
	}
	var buf bin.Buffer
	if err := response.Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}
