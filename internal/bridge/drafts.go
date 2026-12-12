package bridge

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

type Limits struct {
	MinDraftAge    time.Duration
	MaxPending     int
	SendsPerHour   int
	SendsPerDay    int
	PerChatPer10m  int
	MaxTextRunes   int
	KillSwitchPath string
}

func DefaultLimits(stateDir string) Limits {
	return Limits{
		MinDraftAge:    5 * time.Second,
		MaxPending:     10,
		SendsPerHour:   10,
		SendsPerDay:    40,
		PerChatPer10m:  3,
		MaxTextRunes:   2000,
		KillSwitchPath: filepath.Join(stateDir, "SENDING_DISABLED"),
	}
}

func newDraftID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return "d_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

func (t *Tools) sendingDisabled() bool {
	_, err := os.Stat(t.Limits.KillSwitchPath)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

func (t *Tools) setSending(enabled bool, source string) error {
	path := t.Limits.KillSwitchPath
	if !enabled {
		return os.WriteFile(path, []byte("disabled by "+source+"\n"), 0o600)
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (t *Tools) draft(_ context.Context, args map[string]any) (any, error) {
	now := t.Now()
	t.Store.mu.Lock()
	defer t.Store.mu.Unlock()
	r, err := t.allowedRoom(argStr(args, "chat_id"))
	if err != nil {
		return nil, err
	}
	text, _ := args["text"].(string)
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, refuse("text is empty")
	} else if utf8.RuneCountInString(text) > t.Limits.MaxTextRunes {
		return nil, refuse("text is longer than %d characters", t.Limits.MaxTextRunes)
	}
	replaces := argStr(args, "replaces_draft_id")
	if replaces != "" {
		prev, err := t.Store.Draft(replaces)
		if err != nil {
			return nil, err
		} else if prev == nil || prev.RoomID != r.ID {
			return nil, refuse("replaces_draft_id does not match a draft for this chat")
		}
		if prev.Status == "pending" {
			t.Store.SetDraftStatus(prev.ID, "superseded")
		}
	}
	if t.Store.CountDrafts("pending") >= t.Limits.MaxPending {
		return nil, refuse("there are already %d drafts waiting; send or discard one first (list_drafts, discard_draft)", t.Limits.MaxPending)
	}
	d := &Draft{ID: newDraftID(), RoomID: r.ID, Text: text, Created: now, Status: "pending", Replaces: replaces}
	if err = t.Store.InsertDraft(d); err != nil {
		return nil, err
	}
	t.Store.Audit("draft", map[string]any{"draft": d.ID, "chat": r.ID, "chars": utf8.RuneCountInString(text), "replaces": replaces})
	return map[string]any{
		"draft_id":  d.ID,
		"chat":      r,
		"text":      d.Text,
		"sent":      false,
		"next_step": "Show the owner the chat name, network, and exact text. Call send_draft only after they explicitly approve this draft.",
	}, nil
}

func (t *Tools) send(ctx context.Context, args map[string]any) (any, error) {
	now := t.Now()
	t.Store.mu.Lock()
	d, err := t.Store.Draft(argStr(args, "draft_id"))
	if err != nil {
		t.Store.mu.Unlock()
		return nil, err
	}
	reject := func(reason string, a ...any) (any, error) {
		t.Store.mu.Unlock()
		id := ""
		if d != nil {
			id = d.ID
		}
		t.Store.Audit("send_refused", map[string]any{"draft": id, "reason": fmt.Sprintf(reason, a...)})
		return nil, refuse(reason, a...)
	}
	switch {
	case d == nil:
		return reject("unknown draft_id")
	case d.Status != "pending":
		return reject("draft is %s, not pending; make a new draft", d.Status)
	case t.sendingDisabled():
		return reject("sending is switched off on the server")
	case now.Sub(d.Created) < t.Limits.MinDraftAge:
		return reject("draft is too new; the owner must see it before it is sent")
	}
	r, err := t.allowedRoom(d.RoomID)
	if err != nil {
		t.Store.mu.Unlock()
		return nil, err
	}
	if n := t.Store.CountSentSince(now.Add(-time.Hour), ""); n >= t.Limits.SendsPerHour {
		return reject("hourly send limit (%d) reached", t.Limits.SendsPerHour)
	}
	if n := t.Store.CountSentSince(now.Add(-24*time.Hour), ""); n >= t.Limits.SendsPerDay {
		return reject("daily send limit (%d) reached", t.Limits.SendsPerDay)
	}
	if n := t.Store.CountSentSince(now.Add(-10*time.Minute), r.ID); n >= t.Limits.PerChatPer10m {
		return reject("limit of %d messages per chat in 10 minutes reached", t.Limits.PerChatPer10m)
	}
	// Claim the draft before the network call so a retry can't double-send.
	t.Store.SetDraftStatus(d.ID, "sending")
	t.Store.mu.Unlock()

	eventID, status, err := t.M.SendText(ctx, r.ID, d.Text)
	if err != nil {
		t.Store.SetDraftStatus(d.ID, "failed")
		t.Store.Audit("send_failed", map[string]any{"draft": d.ID, "chat": r.ID, "error": err.Error()})
		return nil, refuse("send failed: %v. Nothing was retried; make a new draft if the owner wants to try again", err)
	}
	t.Store.MarkSent(d.ID, eventID, t.Now())
	t.Store.recordCorrection(d)
	t.Store.Audit("sent", map[string]any{"draft": d.ID, "chat": r.ID, "event": eventID, "status": status})
	return map[string]any{"sent": true, "draft_id": d.ID, "chat": r, "message_id": eventID, "delivery_status": status}, nil
}

func (t *Tools) listDrafts(_ context.Context, args map[string]any) (any, error) {
	status := argStr(args, "status")
	if status == "" {
		status = "pending"
	}
	ds, err := t.Store.Drafts(status, draftListPage.read(args["limit"]))
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, d := range ds {
		r, err := t.allowedRoom(d.RoomID)
		if err != nil {
			continue
		}
		item := map[string]any{"draft_id": d.ID, "status": d.Status, "chat": r, "text": d.Text,
			"created_at": d.Created.UTC().Format(time.RFC3339)}
		if d.Status == "pending" {
			item["new_messages_since"] = t.Store.CountIncomingSince(d.RoomID, d.Created)
		}
		if !d.SentAt.IsZero() {
			item["sent_at"] = d.SentAt.UTC().Format(time.RFC3339)
		}
		out = append(out, item)
	}
	return map[string]any{"drafts": out}, nil
}

func (t *Tools) discard(_ context.Context, args map[string]any) (any, error) {
	t.Store.mu.Lock()
	defer t.Store.mu.Unlock()
	d, err := t.Store.Draft(argStr(args, "draft_id"))
	if err != nil {
		return nil, err
	} else if d == nil {
		return nil, refuse("unknown draft_id")
	} else if d.Status != "pending" {
		return nil, refuse("draft is %s, not pending", d.Status)
	}
	t.Store.SetDraftStatus(d.ID, "discarded")
	t.Store.Audit("discard", map[string]any{"draft": d.ID, "chat": d.RoomID})
	return map[string]any{"draft_id": d.ID, "discarded": true}, nil
}
