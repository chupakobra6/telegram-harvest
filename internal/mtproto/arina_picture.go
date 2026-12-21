package mtproto

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

const (
	arinaPictureBotID = 9102828744
	fatherID          = 93372553
)

type PictureResult struct {
	Action   string
	PNG      string
	Preview  string
	Stage    int
	Verified bool
}
type pictureBase struct{ Avatar, Photo, Document int64 }
type pictureJournal struct {
	Base     pictureBase
	Preview  string
	Stage    int
	Anchor   int
	Started  int64
	Verified bool
}

func ValidateArinaPicture(data []byte) error {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if len(data) > 10<<20 || err != nil || cfg.Width != 640 || cfg.Height != 360 {
		return errors.New("expected 640x360 PNG up to 10 MiB")
	}
	_, err = png.Decode(bytes.NewReader(data))
	if err != nil {
		return errors.New("invalid PNG")
	}
	return nil
}

func (s *Session) picturePeer(ctx context.Context, name string, id int64) (*tg.InputPeerUser, error) {
	var r *tg.ContactsResolvedPeer
	err := s.performRPC(ctx, "resolve_username", func(ctx context.Context) error {
		var err error
		r, err = s.raw.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: name})
		return err
	})
	fail := errors.New("cannot verify @" + name)
	if err != nil {
		return nil, fail
	}
	peer, ok := r.Peer.(*tg.PeerUser)
	if !ok || peer.UserID != id {
		return nil, fail
	}
	for _, u := range r.Users {
		b, ok := u.(*tg.User)
		if ok && b.ID == id && b.Bot && !b.Deleted && !b.Min && !b.Scam && !b.Fake && b.AccessHash != 0 && strings.EqualFold(b.Username, name) && (id != fatherID || b.Verified) {
			return &tg.InputPeerUser{UserID: id, AccessHash: b.AccessHash}, nil
		}
	}
	return nil, fail
}

func (s *Session) pictureState(ctx context.Context, bot *tg.InputPeerUser) (pictureBase, *tg.Photo, error) {
	var full *tg.UsersUserFull
	err := s.performRPC(ctx, "get_bot_picture", func(ctx context.Context) error {
		var err error
		full, err = s.raw.UsersGetFullUser(ctx, &tg.InputUser{UserID: bot.UserID, AccessHash: bot.AccessHash})
		return err
	})
	var base pictureBase
	fail := errors.New("cannot verify target bot info")
	if err != nil || full.FullUser.ID != arinaPictureBotID {
		return base, nil, fail
	}
	info, ok := full.FullUser.GetBotInfo()
	if !ok || (info.UserID != 0 && info.UserID != arinaPictureBotID) {
		return base, nil, fail
	}
	if p, ok := full.FullUser.GetProfilePhotoAsNotEmpty(); ok {
		base.Avatar = p.ID
	}
	if d, ok := info.GetDescriptionDocumentAsNotEmpty(); ok {
		base.Document = d.ID
	}
	photo, ok := info.GetDescriptionPhotoAsNotEmpty()
	if ok {
		base.Photo = photo.ID
	}
	return base, photo, nil
}

// Only the newest BotFather screen can authorize the next step. Never persist
// text, callback data, access hashes, or any unrelated history.
func (s *Session) pictureHead(ctx context.Context, peer *tg.InputPeerUser) ([]*tg.Message, error) {
	var history tg.MessagesMessagesClass
	err := s.performRPC(ctx, "get_history", func(ctx context.Context) error {
		var err error
		history, err = s.raw.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: peer, Limit: 2})
		return err
	})
	fail := errors.New("cannot verify BotFather screen")
	if err != nil {
		return nil, fail
	}
	rows, ok := history.AsModified()
	if !ok {
		return nil, fail
	}
	var messages []*tg.Message
	for _, row := range rows.GetMessages() {
		m, ok := row.(*tg.Message)
		if !ok {
			break
		}
		p, ok := m.PeerID.(*tg.PeerUser)
		if !ok || p.UserID != fatherID || m.ID <= 0 {
			return nil, fail
		}
		messages = append(messages, m)
	}
	return messages, nil
}

func pictureButton(m *tg.Message, label string) []byte {
	keyboard, ok := m.ReplyMarkup.(*tg.ReplyInlineMarkup)
	if !ok {
		return nil
	}
	var result []byte
	for _, row := range keyboard.Rows {
		for _, b := range row.Buttons {
			cb, ok := b.Type.(*tg.InlineButtonTypeCallback)
			if !ok || !strings.EqualFold(strings.TrimSpace(b.Text), label) {
				continue
			}
			if cb.RequiresPassword || len(cb.Data) == 0 || result != nil {
				return nil
			}
			result = cb.Data
		}
	}
	return result
}

var pictureTarget = regexp.MustCompile(`(?i)@([a-z0-9_]+bot)\b`)

func pictureNext(j pictureJournal, rows []*tg.Message) (*tg.Message, []byte) {
	if len(rows) == 0 {
		return nil, nil
	}
	m := rows[0]
	if m.Out || m.FwdFrom.Date != 0 || m.ViaBotID != 0 || m.ID < j.Anchor {
		return nil, nil
	}
	if j.Stage == 1 {
		if len(rows) < 2 || !rows[1].Out || rows[1].Message != "/mybots" || rows[1].ID <= j.Anchor || m.ID <= rows[1].ID {
			return nil, nil
		}
	} else if m.ID != j.Anchor && (len(rows) < 2 || rows[1].ID != j.Anchor) {
		return nil, nil
	}
	if j.Stage >= 2 {
		matches := pictureTarget.FindAllStringSubmatch(m.Message, -1)
		if j.Stage == 2 && len(matches) == 0 {
			return nil, nil
		}
		for _, match := range matches {
			if !strings.EqualFold(match[1], arinaBotUsername) {
				return nil, nil
			}
		}
	}
	switch j.Stage {
	case 1, 2, 3:
		label := []string{"", "@" + arinaBotUsername, "Edit Bot", "Edit Description Picture"}[j.Stage]
		if b := pictureButton(m, label); b != nil {
			return m, b
		}
	case 4:
		t := strings.ToLower(strings.ReplaceAll(m.Message, "×", "x"))
		if (strings.Contains(t, "send") || strings.Contains(t, "please upload a description photo for the bot,")) && strings.Contains(t, "640x360") && (strings.Contains(t, "description photo") || strings.Contains(t, "description picture")) {
			return m, nil
		}
	}
	return nil, nil
}

func pictureMatch(src, got image.Image) bool {
	if src.Bounds() != image.Rect(0, 0, 640, 360) || src.Bounds() != got.Bounds() {
		return false
	}
	var diff int64
	for y := 0; y < 360; y++ {
		for x := 0; x < 640; x++ {
			r, g, b, _ := src.At(x, y).RGBA()
			rr, gg, bb, _ := got.At(x, y).RGBA()
			for _, v := range []int64{int64(r) - int64(rr), int64(g) - int64(gg), int64(b) - int64(bb)} {
				if v < 0 {
					v = -v
				}
				diff += v
			}
		}
	}
	return diff < 640*360*3*257*8
}

func (s *Session) pictureMatches(ctx context.Context, p *tg.Photo, data []byte) bool {
	if p == nil {
		return false
	}
	media := &tg.MessageMediaPhoto{}
	media.SetPhoto(p)
	location, _, _, size, ok := photoDownload(media)
	if !ok || size <= 0 || size > 10<<20 {
		return false
	}
	var buf bytes.Buffer
	if _, err := s.client.Download(location).WithThreads(1).Stream(ctx, &buf); err != nil {
		return false
	}
	got, err := jpeg.Decode(&buf)
	if err != nil {
		return false
	}
	src, err := png.Decode(bytes.NewReader(data))
	return err == nil && pictureMatch(src, got)
}

func picturePreview(base pictureBase, pngHash string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("arina-description-picture/v1/%d/%d/%d/%v/%s", mainAccountID, fatherID, arinaPictureBotID, base, pngHash))))
}

// ArinaPicture requires the main runtime lock. Reserve each mutation before
// issuing it; even when Telegram times out, advance only on observed state.
func (s *Session) ArinaPicture(ctx context.Context, data []byte, path, apply string) (PictureResult, error) {
	result := PictureResult{Action: "main → @BotFather /mybots → @ArinaMathMaterialsBot → Edit Bot → Edit Description Picture → photo 640x360", PNG: fmt.Sprintf("%x", sha256.Sum256(data))}
	if err := ValidateArinaPicture(data); err != nil {
		return result, err
	}
	self, err := s.SelfProfile(ctx)
	if err != nil || self.ID != mainAccountID || !strings.EqualFold(self.Username, SavedMessagesMainUsername) {
		return result, errors.New("cannot verify main account")
	}
	bot, err := s.picturePeer(ctx, arinaBotUsername, arinaPictureBotID)
	if err != nil {
		return result, err
	}
	father, err := s.picturePeer(ctx, "BotFather", fatherID)
	if err != nil {
		return result, err
	}
	current, photo, err := s.pictureState(ctx, bot)
	if err != nil {
		return result, err
	}
	j := pictureJournal{Base: current, Preview: picturePreview(current, result.PNG)}
	saved, e := os.ReadFile(path)
	if e == nil {
		var old pictureJournal
		if json.Unmarshal(saved, &old) != nil || old.Stage < 1 || old.Stage > 5 || old.Preview == "" || old.Started <= 0 || old.Anchor < 0 || old.Verified && old.Stage != 5 {
			return result, errors.New("invalid picture receipt")
		}
		if !old.Verified || old.Preview == apply {
			if old.Preview != picturePreview(old.Base, result.PNG) {
				return result, errors.New("picture operation already pending for a different file")
			}
			j = old
		}
	} else if !os.IsNotExist(e) {
		return result, errors.New("cannot read picture receipt")
	}
	result.Preview = j.Preview
	result.Stage = j.Stage
	if apply != "" && apply != j.Preview {
		return result, errors.New("preview mismatch")
	}
	save := func() error {
		if os.MkdirAll(filepath.Dir(path), 0700) != nil || savePrivateJournal(path, j) != nil {
			return errors.New("cannot save picture receipt")
		}
		return nil
	}
	for {
		if current.Avatar != j.Base.Avatar {
			return result, errors.New("avatar changed; stopped")
		}
		if j.Stage == 5 || j.Stage == 0 && photo != nil {
			if current.Document == 0 && (j.Stage != 5 || current.Photo != j.Base.Photo) && s.pictureMatches(ctx, photo, data) {
				result.Verified = true
				if apply != "" && j.Stage == 5 && !j.Verified {
					j.Verified = true
					return result, save()
				}
				return result, nil
			}
			if j.Stage == 5 {
				return result, errors.New("picture unconfirmed; repeat same command for readback only")
			}
		}
		if current != j.Base {
			return result, errors.New("description media changed; stopped")
		}
		if apply == "" {
			return result, nil
		}
		if j.Stage != 0 && time.Since(time.Unix(j.Started, 0)) > 15*time.Minute {
			return result, errors.New("BotFather session expired; inspect pending receipt")
		}
		if j.Stage == 0 {
			rows, e := s.pictureHead(ctx, father)
			if e != nil {
				return result, e
			}
			if len(rows) > 0 {
				j.Anchor = rows[0].ID
			}
			j.Started = time.Now().Unix()
			j.Stage = 1
			result.Stage = 1
			if e := save(); e != nil {
				return result, e
			}
			_ = s.performRPC(ctx, "picture_start", func(ctx context.Context) error {
				_, err := s.raw.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: father, Message: "/mybots", RandomID: messageRandomID(j.Preview, 0)})
				return err
			})
			continue
		}
		var screen *tg.Message
		var button []byte
		for range 8 {
			rows, e := s.pictureHead(ctx, father)
			if e != nil {
				return result, e
			}
			screen, button = pictureNext(j, rows)
			if screen != nil {
				break
			}
			if sleepContext(ctx, time.Second) != nil {
				break
			}
		}
		if screen == nil {
			return result, errors.New("expected BotFather screen not confirmed; repeat with same preview to check next step only")
		}
		if j.Stage < 4 {
			j.Stage++
			j.Anchor = screen.ID
			result.Stage = j.Stage
			if e := save(); e != nil {
				return result, e
			}
			req := &tg.MessagesGetBotCallbackAnswerRequest{Peer: father, MsgID: screen.ID}
			req.SetData(button)
			_ = s.performRPC(ctx, "picture_menu", func(ctx context.Context) error { _, err := s.raw.MessagesGetBotCallbackAnswer(ctx, req); return err })
			continue
		}
		file, e := uploader.NewUploader(s.raw).Upload(ctx, uploader.NewUpload("cover.png", bytes.NewReader(data), int64(len(data))))
		if e != nil {
			return result, errors.New("picture upload unavailable")
		}
		base, _, e := s.pictureState(ctx, bot)
		if e != nil || base != j.Base {
			return result, errors.New("target changed before publication")
		}
		rows, e := s.pictureHead(ctx, father)
		if e != nil {
			return result, e
		}
		check, _ := pictureNext(j, rows)
		if check == nil || check.ID != screen.ID || check.Message != screen.Message {
			return result, errors.New("BotFather prompt changed before publication")
		}
		j.Stage = 5
		result.Stage = 5
		if e := save(); e != nil {
			return result, e
		}
		_ = s.performRPC(ctx, "picture_send", func(ctx context.Context) error {
			_, err := s.raw.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{Peer: father, RandomID: messageRandomID(j.Preview, 1), Media: &tg.InputMediaUploadedPhoto{File: file}})
			return err
		})
		for range 8 {
			current, photo, err = s.pictureState(ctx, bot)
			if err != nil {
				return result, err
			}
			if current != j.Base || sleepContext(ctx, time.Second) != nil {
				break
			}
		}
	}
}
