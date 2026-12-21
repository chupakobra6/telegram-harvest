package mtproto

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

func pictureFixture(t *testing.T) []byte {
	var b bytes.Buffer
	src := image.NewRGBA(image.Rect(0, 0, 640, 360))
	draw.Draw(src, src.Bounds(), image.NewUniform(color.RGBA{150, 120, 31, 255}), image.Point{}, draw.Src)
	if err := png.Encode(&b, src); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestArinaPictureMatch(t *testing.T) {
	data := pictureFixture(t)
	if ValidateArinaPicture(data) != nil || ValidateArinaPicture(data[:80]) == nil {
		t.Fatal("PNG validation")
	}
	var buf bytes.Buffer
	src, _ := png.Decode(bytes.NewReader(data))
	if err := jpeg.Encode(&buf, src, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := jpeg.Decode(&buf)
	if !pictureMatch(src, got) || pictureMatch(src, image.NewRGBA(src.Bounds())) || pictureMatch(src, image.NewRGBA(image.Rect(0, 0, 320, 180))) {
		t.Fatal("readback mismatch")
	}
}
func pictureScreen(label string) *tg.Message {
	m := &tg.Message{ID: 5, PeerID: &tg.PeerUser{UserID: fatherID}, Message: "@" + arinaBotUsername}
	m.SetReplyMarkup(&tg.ReplyInlineMarkup{Rows: []tg.KeyboardInlineButtonRow{{Buttons: []tg.KeyboardInlineButton{{Text: label, Type: &tg.InlineButtonTypeCallback{Data: []byte("private-" + label)}}}}}})
	return m
}
func TestArinaPictureGates(t *testing.T) {
	j := pictureJournal{Stage: 3, Anchor: 5}
	m := pictureScreen("Edit Botpic")
	check := func(want bool) {
		t.Helper()
		got, _ := pictureNext(j, []*tg.Message{m})
		if (got != nil) != want {
			t.Fatal("incorrect screen decision")
		}
	}
	check(false)
	j.Stage = 2
	m = pictureScreen("Edit Bot")
	check(true)
	m.Message = "What do you want to do?"
	check(false)
	m.Message = "@" + arinaBotUsername + " @OtherBot"
	check(false)
	j.Stage = 3
	m = pictureScreen("Edit Description Picture")
	check(true)
	m.Message = "@otherbot"
	check(false)
	m.Message = "@" + arinaBotUsername
	k := m.ReplyMarkup.(*tg.ReplyInlineMarkup)
	k.Rows = append(k.Rows, k.Rows[0])
	check(false)
	j.Stage = 4
	m.Message = "Send me a new profile picture 640x360"
	check(false)
	m.Message = "OK. Send me the new description picture for the bot, 640x360 pixels."
	check(true)
	m.ID = 9
	check(false)
	m.ID = 5
	m.Out = true
	check(false)
}

type pictureWire struct {
	t     *testing.T
	stage int
	pause bool
	wrong bool
}

func (w *pictureWire) Invoke(_ context.Context, input bin.Encoder, out bin.Decoder) error {
	var answer bin.Encoder
	switch req := input.(type) {
	case *tg.UsersGetFullUserRequest:
		if _, self := req.ID.(*tg.InputUserSelf); self {
			answer = &tg.UsersUserFull{FullUser: tg.UserFull{ID: mainAccountID}, Users: []tg.UserClass{&tg.User{ID: mainAccountID, Username: SavedMessagesMainUsername}}}
		} else {
			full := tg.UserFull{ID: arinaPictureBotID}
			info := tg.BotInfo{}
			info.SetUserID(arinaPictureBotID)
			full.SetBotInfo(info)
			answer = &tg.UsersUserFull{FullUser: full}
		}
	case *tg.ContactsResolveUsernameRequest:
		id := int64(arinaPictureBotID)
		if req.Username == "BotFather" {
			id = fatherID
		}
		answer = &tg.ContactsResolvedPeer{Peer: &tg.PeerUser{UserID: id}, Users: []tg.UserClass{&tg.User{ID: id, Bot: true, Verified: !w.wrong, Username: req.Username, AccessHash: 77}}}
	case *tg.MessagesGetHistoryRequest:
		if req.Peer.(*tg.InputPeerUser).UserID != fatherID || req.Limit != 2 {
			w.t.Fatal("wrong history")
		}
		rows := &tg.MessagesMessages{}
		if w.stage == 2 && w.pause {
			return errors.New("private-history-error")
		}
		if w.stage > 0 {
			label := []string{"", "@" + arinaBotUsername, "Edit Bot", "Edit Description Picture", ""}[w.stage]
			m := pictureScreen(label)
			if w.stage == 4 {
				m.Message = "OK. Please upload a description photo for the bot, 640x360 pixels."
			}
			rows.Messages = []tg.MessageClass{m, &tg.Message{ID: 4, Out: true, PeerID: &tg.PeerUser{UserID: fatherID}, Message: "/mybots"}}
		}
		answer = rows
	case *tg.MessagesSendMessageRequest:
		if req.Peer.(*tg.InputPeerUser).UserID != fatherID || req.Message != "/mybots" || w.stage != 0 {
			w.t.Fatal("unexpected send")
		}
		w.stage++
		return errors.New("private-timeout")
	case *tg.MessagesGetBotCallbackAnswerRequest:
		if req.Peer.(*tg.InputPeerUser).UserID != fatherID || req.MsgID != 5 || w.stage < 1 || w.stage > 3 || string(req.Data) != "private-"+[]string{"", "@" + arinaBotUsername, "Edit Bot", "Edit Description Picture"}[w.stage] {
			w.t.Fatal("unexpected menu")
		}
		w.stage++
		return errors.New("private-timeout")
	case *tg.UploadSaveFilePartRequest:
		answer = &tg.BoolTrue{}
	case *tg.MessagesSendMediaRequest:
		if req.Peer.(*tg.InputPeerUser).UserID != fatherID || req.Message != "" || w.stage != 4 {
			w.t.Fatal("unexpected photo")
		}
		if _, ok := req.Media.(*tg.InputMediaUploadedPhoto); !ok {
			w.t.Fatal("not a photo")
		}
		w.stage++
		return errors.New("private-timeout")
	default:
		w.t.Fatalf("unexpected RPC %T", req)
	}
	var buf bin.Buffer
	if err := answer.Encode(&buf); err != nil {
		return err
	}
	return out.Decode(&buf)
}
func TestArinaPictureResume(t *testing.T) {
	w := &pictureWire{t: t, wrong: true, pause: true}
	s := &Session{raw: tg.NewClient(w)}
	path := filepath.Join(t.TempDir(), "receipt")
	data := pictureFixture(t)
	run := func(token string) (PictureResult, error) {
		return s.ArinaPicture(context.Background(), data, path, token)
	}
	if _, err := run(""); err == nil {
		t.Fatal("unverified BotFather")
	}
	w.wrong = false
	r, err := run("")
	if err != nil || r.Preview == "" || w.stage != 0 {
		t.Fatal("preview", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("preview wrote receipt")
	}
	if _, err := run("wrong"); err == nil || w.stage != 0 {
		t.Fatal("bad confirmation")
	}
	if _, err := run(r.Preview); err == nil || strings.Contains(err.Error(), "private") || w.stage != 2 {
		t.Fatal("interrupted", err, w.stage)
	}
	w.pause = false
	if _, err := run(""); err != nil || w.stage != 2 {
		t.Fatal("read-only resume", err)
	}
	if _, err := run(r.Preview); err == nil || strings.Contains(err.Error(), "private") || w.stage != 5 {
		t.Fatal("unexpected resume", err, w.stage)
	}
	if _, err := run(r.Preview); err == nil || w.stage != 5 {
		t.Fatal("retried uncertain send")
	}
	b, err := os.ReadFile(path)
	if err != nil || bytes.Contains(b, []byte("private")) {
		t.Fatal("receipt leak")
	}
}
