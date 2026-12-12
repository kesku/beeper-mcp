package beeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kesku/beeper-mcp/internal/bridge"

	"github.com/rs/zerolog"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/cryptohelper"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

type credentials struct {
	Homeserver  string `json:"homeserver"`
	UserID      string `json:"user_id"`
	DeviceID    string `json:"device_id"`
	AccessToken string `json:"access_token"`
}

type roomCache interface {
	Room(roomID string) (*bridge.Room, error)
	SetRoomNetwork(roomID, network string)
	SetRoomName(roomID, name string)
	TouchRoom(roomID string, ts int64)
	PutMessage(bridge.Msg)
	EditMessage(eventID, text string)
	RoomsToBackfill(networks bridge.NetworkFilter, sinceMS int64) ([]string, error)
	MarkBackfilled(roomID string)
	RoomsNeedingMeta(networks bridge.NetworkFilter) ([]bridge.Room, error)
}

type Matrix struct {
	cli      *mautrix.Client
	helper   *cryptohelper.CryptoHelper
	mach     *crypto.OlmMachine
	cache    roomCache
	networks bridge.NetworkFilter
	log      zerolog.Logger
	stateDir string

	backupKey     *backup.MegolmBackupKey
	backupVersion id.KeyBackupVersion

	statusMu      sync.Mutex
	statusWaiters map[id.EventID]chan string
	synced        chan struct{}
	syncOnce      sync.Once
}

func loadCreds(path string) (*credentials, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c credentials
	if err = json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.Homeserver == "" || c.UserID == "" || c.DeviceID == "" || c.AccessToken == "" {
		return nil, errors.New("matrix credentials are incomplete")
	}
	return &c, nil
}

func Open(ctx context.Context, stateDir, credsDir string, networks bridge.NetworkFilter, cache roomCache, log zerolog.Logger) (*Matrix, error) {
	creds, err := loadCreds(filepath.Join(credsDir, "matrix.json"))
	if err != nil {
		return nil, fmt.Errorf("matrix credentials: %w", err)
	}
	pickle, err := os.ReadFile(filepath.Join(credsDir, "pickle-key"))
	pickleKey := []byte(strings.TrimSpace(string(pickle)))
	if err != nil || len(pickleKey) < 32 {
		return nil, errors.New("pickle-key credential missing or too short")
	}
	cli, err := mautrix.NewClient(creds.Homeserver, id.UserID(creds.UserID), creds.AccessToken)
	if err != nil {
		return nil, err
	}
	cli.DeviceID = id.DeviceID(creds.DeviceID)
	cli.Log = log.With().Str("component", "matrix").Logger()
	m := &Matrix{cli: cli, cache: cache, log: log, stateDir: stateDir, networks: networks,
		statusWaiters: map[id.EventID]chan string{}, synced: make(chan struct{})}
	// The crypto helper normally decrypts every event of every room as it
	// syncs. We only want the enabled networks, so it is
	// initialised against a throwaway syncer and the useful handlers are
	// registered on the real one by hand.
	real := mautrix.NewDefaultSyncer()
	cli.Syncer = mautrix.NewDefaultSyncer()
	helper, err := cryptohelper.NewCryptoHelper(cli, pickleKey, filepath.Join(stateDir, "crypto.db"))
	if err != nil {
		return nil, err
	}
	if err = helper.Init(ctx); err != nil {
		return nil, fmt.Errorf("crypto init: %w", err)
	}
	cli.Crypto = helper
	cli.Syncer = real
	m.helper, m.mach = helper, helper.Machine()
	if ss, ok := m.mach.CryptoStore.(*crypto.SQLCryptoStore); ok {
		cli.Store = ss
	}

	real.OnSync(m.mach.ProcessSyncResponse)
	real.OnSync(func(ctx context.Context, resp *mautrix.RespSync, since string) bool {
		m.syncOnce.Do(func() { close(m.synced) })
		return true
	})
	real.OnEvent(cli.StateStoreSyncHandler)
	real.OnEventType(event.StateMember, m.mach.HandleMemberEvent)
	real.OnEventType(event.StateHistoryVisibility, m.mach.HandleHistoryVisibility)
	real.OnEventType(event.StateBridge, m.onBridge)
	real.OnEventType(event.StateHalfShotBridge, m.onBridge)
	real.OnEventType(event.StateRoomName, m.onName)
	real.OnEventType(event.EventMessage, m.onMessage)
	real.OnEventType(event.BeeperMessageStatus, m.onStatus)
	real.OnEventType(event.EventEncrypted, m.onEncrypted)
	real.OnEvent(func(ctx context.Context, evt *event.Event) {
		if evt.Mautrix.EventSource&event.SourceTimeline != 0 && evt.StateKey == nil && m.allowed(evt.RoomID) {
			m.cache.TouchRoom(evt.RoomID.String(), evt.Timestamp)
		}
	})
	real.FilterJSON = &mautrix.Filter{
		Presence:    &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		AccountData: &mautrix.FilterPart{Types: []event.Type{event.AccountDataCrossSigningMaster}},
		Room: &mautrix.RoomFilter{
			State:       &mautrix.FilterPart{LazyLoadMembers: true},
			Timeline:    &mautrix.FilterPart{Limit: 3, LazyLoadMembers: true},
			Ephemeral:   &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
			AccountData: &mautrix.FilterPart{NotTypes: []event.Type{{Type: "*"}}},
		},
	}
	m.loadBackupKey(ctx)
	return m, nil
}

func (m *Matrix) Run(ctx context.Context) {
	go m.backfill(ctx)
	for ctx.Err() == nil {
		if err := m.cli.SyncWithContext(ctx); err != nil && ctx.Err() == nil {
			m.log.Warn().Err(err).Msg("sync stopped, retrying in 15s")
			select {
			case <-ctx.Done():
			case <-time.After(15 * time.Second):
			}
		}
	}
}

func (m *Matrix) Ready() bool {
	select {
	case <-m.synced:
		return true
	default:
		return false
	}
}

func (m *Matrix) allowed(roomID id.RoomID) bool {
	r, _ := m.cache.Room(roomID.String())
	return r != nil && m.networks.Allows(r.Network)
}

func (m *Matrix) onBridge(ctx context.Context, evt *event.Event) {
	proto, _ := evt.Content.Raw["protocol"].(map[string]any)
	pid, _ := proto["id"].(string)
	if network := strings.ToLower(strings.TrimSpace(pid)); network != "" {
		m.cache.SetRoomNetwork(evt.RoomID.String(), network)
	}
}

func (m *Matrix) onName(ctx context.Context, evt *event.Event) {
	if name, _ := evt.Content.Raw["name"].(string); name != "" {
		m.cache.SetRoomName(evt.RoomID.String(), name)
	}
}

func (m *Matrix) onMessage(ctx context.Context, evt *event.Event) {
	if m.allowed(evt.RoomID) {
		m.cacheMessage(evt)
	}
}

func (m *Matrix) onEncrypted(ctx context.Context, evt *event.Event) {
	if !m.allowed(evt.RoomID) {
		return
	}
	dec, err := m.decrypt(ctx, evt)
	if errors.Is(err, cryptohelper.NoSessionFound) {
		// Room keys often arrive a moment after the message.
		go func() {
			c := evt.Content.AsEncrypted()
			if m.helper.WaitForSession(context.Background(), evt.RoomID, c.SenderKey, c.SessionID, 20*time.Second) {
				if dec, err := m.helper.Decrypt(context.Background(), evt); err == nil {
					m.dispatchDecrypted(dec)
				}
			}
		}()
		return
	} else if err != nil {
		m.log.Debug().Err(err).Str("room", evt.RoomID.String()).Msg("decrypt failed")
		return
	}
	m.dispatchDecrypted(dec)
}

func (m *Matrix) dispatchDecrypted(dec *event.Event) {
	switch dec.Type {
	case event.EventMessage:
		m.cacheMessage(dec)
	case event.BeeperMessageStatus:
		m.onStatus(context.Background(), dec)
	}
}
