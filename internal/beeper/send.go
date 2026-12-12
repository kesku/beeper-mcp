package beeper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// prepareRoom makes sure the state store knows the room is encrypted and who
// is in it, so the group session is shared with the bridge before sending.
func (m *Matrix) prepareRoom(ctx context.Context, rid id.RoomID) error {
	ss := m.cli.StateStore
	if ss == nil {
		return errors.New("unexpected state store")
	}
	var enc event.EncryptionEventContent
	if err := m.cli.StateEvent(ctx, rid, event.StateEncryption, "", &enc); err == nil && enc.Algorithm != "" {
		if err = ss.SetEncryptionEvent(ctx, rid, &enc); err != nil {
			return err
		}
	}
	members, err := m.cli.JoinedMembers(ctx, rid)
	if err != nil {
		return fmt.Errorf("could not load chat members: %w", err)
	}
	for uid := range members.Joined {
		if err = ss.SetMembership(ctx, rid, uid, event.MembershipJoin); err != nil {
			return err
		}
	}
	return nil
}

func (m *Matrix) SendText(ctx context.Context, roomID, text string) (string, string, error) {
	rid := id.RoomID(roomID)
	if err := m.prepareRoom(ctx, rid); err != nil {
		return "", "", err
	}
	resp, err := m.cli.SendMessageEvent(ctx, rid, event.EventMessage, &event.MessageEventContent{MsgType: event.MsgText, Body: text})
	if err != nil {
		return "", "", err
	}
	ch := make(chan string, 4)
	m.statusMu.Lock()
	m.statusWaiters[resp.EventID] = ch
	m.statusMu.Unlock()
	defer func() {
		m.statusMu.Lock()
		delete(m.statusWaiters, resp.EventID)
		m.statusMu.Unlock()
	}()
	status := "accepted by Beeper; bridge confirmation not received yet"
	timeout := time.After(20 * time.Second)
	for {
		select {
		case s := <-ch:
			if s == "PENDING" {
				status = "pending at bridge"
				continue
			} else if s == "SUCCESS" {
				status = "delivered to network"
			} else {
				status = s
			}
			return resp.EventID.String(), status, nil
		case <-timeout:
			return resp.EventID.String(), status, nil
		case <-ctx.Done():
			return resp.EventID.String(), status, nil
		}
	}
}

func (m *Matrix) onStatus(ctx context.Context, evt *event.Event) {
	rel, _ := evt.Content.Raw["m.relates_to"].(map[string]any)
	target, _ := rel["event_id"].(string)
	status, _ := evt.Content.Raw["status"].(string)
	if reason, _ := evt.Content.Raw["reason"].(string); reason != "" && status != "SUCCESS" {
		status += " (" + reason + ")"
	}
	m.statusMu.Lock()
	ch := m.statusWaiters[id.EventID(target)]
	m.statusMu.Unlock()
	if ch != nil {
		select {
		case ch <- status:
		default:
		}
	}
}
