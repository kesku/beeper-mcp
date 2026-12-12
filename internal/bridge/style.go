package bridge

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func (t *Tools) myStyle(ctx context.Context, args map[string]any) (any, error) {
	r, err := t.allowedRoom(argStr(args, "chat_id"))
	if err != nil {
		return nil, err
	}
	inChat, _ := t.Store.myMessagesInRoom(r.ID, 40)
	// A new cache may not contain enough of the owner's messages.
	before := ""
	for page := 0; len(inChat) < 25 && page < 6; page++ {
		_, next, err := t.M.ReadRoom(ctx, r.ID, 100, before)
		if err != nil || next == "" || next == before {
			break
		}
		before = next
		inChat, _ = t.Store.myMessagesInRoom(r.ID, 40)
	}
	onNetwork, _ := t.Store.myMessagesOnNetwork(r.Network, 40)
	corr, _ := t.Store.Corrections(r.ID, 10)
	texts := func(ms []Msg) []string {
		out := []string{}
		for _, m := range ms {
			if m.Text != "" && !strings.HasPrefix(m.Text, "[") {
				out = append(out, m.Text)
			}
		}
		return out
	}
	corrections := []map[string]string{}
	for _, c := range corr {
		corrections = append(corrections, map[string]string{"draft": c[0], "owner_sent": c[1]})
	}
	chatTexts, networkTexts := texts(inChat), texts(onNetwork)
	return map[string]any{
		"chat":                  r,
		"my_messages_this_chat": chatTexts,
		"my_messages_network":   networkTexts,
		"corrections":           corrections,
		"stats":                 styleStats(append(chatTexts, networkTexts...)),
		"instruction":           "Match the length, casing, punctuation, emoji, and slang in these examples. Follow the owner's corrections and keep their level of formality.",
	}, nil
}

func styleStats(texts []string) map[string]any {
	if len(texts) == 0 {
		return map[string]any{"samples": 0}
	}
	var runes, lower, endPunct, emoji int
	for _, s := range texts {
		runes += utf8.RuneCountInString(s)
		hasUpper := false
		for _, r := range s {
			if unicode.IsUpper(r) {
				hasUpper = true
			}
			if r >= 0x1F000 || (r >= 0x2600 && r <= 0x27BF) {
				emoji++
			}
		}
		if !hasUpper {
			lower++
		}
		if strings.ContainsAny(s[len(s)-1:], ".!?") {
			endPunct++
		}
	}
	n := len(texts)
	return map[string]any{
		"samples":                  n,
		"avg_chars":                runes / n,
		"share_all_lowercase":      fmt.Sprintf("%d%%", lower*100/n),
		"share_ending_punctuation": fmt.Sprintf("%d%%", endPunct*100/n),
		"emoji_per_message_x100":   emoji * 100 / n,
	}
}

func (s *Store) myMessagesInRoom(roomID string, limit int) ([]Msg, error) {
	return s.scanMsgs(s.db.Query(`SELECT event_id, room_id, sender, is_me, ts, text FROM messages WHERE is_me=1 AND room_id=? ORDER BY ts DESC LIMIT ?`, roomID, limit))
}

func (s *Store) myMessagesOnNetwork(network string, limit int) ([]Msg, error) {
	return s.scanMsgs(s.db.Query(`SELECT m.event_id, m.room_id, m.sender, m.is_me, m.ts, m.text FROM messages m JOIN rooms r ON r.room_id=m.room_id
		WHERE m.is_me=1 AND r.network=? ORDER BY m.ts DESC LIMIT ?`, network, limit))
}

func (s *Store) Corrections(roomID string, limit int) ([][2]string, error) {
	rows, err := s.db.Query(`SELECT original, final FROM corrections ORDER BY (room_id=?) DESC, created DESC LIMIT ?`, roomID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var c [2]string
		if err = rows.Scan(&c[0], &c[1]); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// recordCorrection stores the first draft of a chain next to the text that was
// finally sent, so later drafts can learn from the owner's edits.
func (s *Store) recordCorrection(d *Draft) {
	original := ""
	cur := d.Replaces
	for i := 0; cur != "" && i < 20; i++ {
		prev, err := s.Draft(cur)
		if err != nil || prev == nil {
			break
		}
		original, cur = prev.Text, prev.Replaces
	}
	if original != "" && original != d.Text {
		_, _ = s.db.Exec(`INSERT INTO corrections(room_id, original, final, created) VALUES(?,?,?,?)`, d.RoomID, original, d.Text, time.Now().UnixMilli())
	}
}
