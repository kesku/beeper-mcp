package beeper

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kesku/beeper-mcp/internal/bridge"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func messageText(c *event.MessageEventContent) string {
	switch c.MsgType {
	case event.MsgText, event.MsgNotice, event.MsgEmote:
		return c.Body
	case event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile:
		label := "[" + strings.TrimPrefix(string(c.MsgType), "m.") + "]"
		if c.FileName != "" && c.Body != c.FileName {
			return label + " " + c.Body
		}
		return label
	case event.MsgLocation:
		return "[location]"
	}
	if c.Body != "" {
		return c.Body
	}
	return "[" + string(c.MsgType) + "]"
}

func (m *Matrix) cacheMessage(evt *event.Event) *bridge.Msg {
	_ = evt.Content.ParseRaw(evt.Type)
	c := evt.Content.AsMessage()
	if c == nil {
		return nil
	}
	if c.RelatesTo != nil && c.RelatesTo.Type == event.RelReplace {
		if c.NewContent != nil {
			m.cache.EditMessage(c.RelatesTo.EventID.String(), messageText(c.NewContent))
		}
		return nil
	}
	sender := evt.Sender.String()
	if dn, ok := evt.Content.Raw["com.beeper.sender_name"].(string); ok && dn != "" {
		sender = dn
	}
	msg := bridge.Msg{EventID: evt.ID.String(), RoomID: evt.RoomID.String(), Sender: sender,
		IsMe: evt.Sender == m.cli.UserID, TS: evt.Timestamp, Text: messageText(c)}
	if msg.IsMe {
		msg.Sender = "me"
	}
	m.cache.PutMessage(msg)
	return &msg
}

func (m *Matrix) ReadRoom(ctx context.Context, roomID string, limit int, before string) ([]bridge.Msg, string, error) {
	rid := id.RoomID(roomID)
	filter := &mautrix.FilterPart{Types: []event.Type{event.EventMessage, event.EventEncrypted}, LazyLoadMembers: true}
	var out []bridge.Msg
	from := before
	// Pages can be mostly non-message events, so keep going until we have
	// enough messages or run out of history.
	for page := 0; page < 5 && len(out) < limit; page++ {
		resp, err := m.cli.Messages(ctx, rid, from, "", mautrix.DirectionBackward, filter, limit*2)
		if err != nil {
			return nil, "", fmt.Errorf("could not load messages: %w", err)
		}
		for _, evt := range resp.Chunk {
			evt.RoomID = rid
			if evt.Type == event.EventEncrypted {
				dec, err := m.decrypt(ctx, evt)
				if err != nil {
					out = append(out, bridge.Msg{EventID: evt.ID.String(), Sender: senderLabel(evt, m.cli.UserID), IsMe: evt.Sender == m.cli.UserID, TS: evt.Timestamp, Text: "[encrypted message; key not available]"})
					continue
				}
				evt = dec
			}
			if evt.Type != event.EventMessage {
				continue
			}
			if msg := m.cacheMessage(evt); msg != nil {
				out = append(out, *msg)
			}
		}
		if resp.End == "" || len(resp.Chunk) == 0 {
			from = ""
			break
		}
		from = resp.End
	}
	if len(out) > limit {
		out = out[:limit]
	}
	slices.Reverse(out)
	return out, from, nil
}

func senderLabel(evt *event.Event, me id.UserID) string {
	if evt.Sender == me {
		return "me"
	}
	return evt.Sender.String()
}

// backfill gently loads recent history for active chats so search and style
// examples work without the owner having opened each chat first.
func (m *Matrix) backfill(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-m.synced:
	}
	m.fillRoomMeta(ctx)
	rooms, err := m.cache.RoomsToBackfill(m.networks, time.Now().AddDate(0, 0, -120).UnixMilli())
	if err != nil {
		return
	}
	m.log.Info().Int("rooms", len(rooms)).Msg("backfilling recent history")
	for _, rid := range rooms {
		if _, _, err := m.ReadRoom(ctx, rid, 60, ""); err == nil {
			m.cache.MarkBackfilled(rid)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
	m.log.Info().Msg("backfill finished")
}

var bridgeBotRe = regexp.MustCompile(`^@[a-z0-9]+bot:`)

// Beeper direct messages can arrive without a room name.
func (m *Matrix) fillRoomMeta(ctx context.Context) {
	rooms, err := m.cache.RoomsNeedingMeta(m.networks)
	if err != nil || len(rooms) == 0 {
		return
	}
	m.log.Info().Int("rooms", len(rooms)).Msg("filling chat names and activity")
	for _, r := range rooms {
		if ctx.Err() != nil {
			return
		}
		rid := id.RoomID(r.ID)
		if r.Name == "" {
			if members, err := m.cli.JoinedMembers(ctx, rid); err == nil {
				var names []string
				for uid, mem := range members.Joined {
					if uid == m.cli.UserID || bridgeBotRe.MatchString(uid.String()) {
						continue
					}
					if mem.DisplayName != "" {
						names = append(names, mem.DisplayName)
					}
				}
				sort.Strings(names)
				if len(names) > 4 {
					names = append(names[:4], fmt.Sprintf("+%d", len(names)-4))
				}
				if len(names) > 0 {
					m.cache.SetRoomName(r.ID, strings.Join(names, ", "))
				}
			}
		}
		if r.LastTS == 0 {
			if resp, err := m.cli.Messages(ctx, rid, "", "", mautrix.DirectionBackward, nil, 1); err == nil && len(resp.Chunk) > 0 {
				m.cache.TouchRoom(r.ID, resp.Chunk[0].Timestamp)
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	m.log.Info().Msg("chat names and activity filled")
}
