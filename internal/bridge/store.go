package bridge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "go.mau.fi/util/dbutil/litestream" // registers the sqlite3-fk-wal driver
)

// Store holds the server's own state: chat index, message cache, drafts,
// style corrections, OAuth records and the audit log. Matrix crypto state
// lives in a separate database owned by mautrix.
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

type Room struct {
	ID      string `json:"chat_id"`
	Network string `json:"network"`
	Name    string `json:"name"`
	LastTS  int64  `json:"last_activity_ms"`
}

type Msg struct {
	EventID string `json:"message_id"`
	RoomID  string `json:"-"`
	Sender  string `json:"sender"`
	IsMe    bool   `json:"from_me"`
	TS      int64  `json:"timestamp_ms"`
	Text    string `json:"text"`
}

type Draft struct {
	ID       string
	RoomID   string
	Text     string
	Created  time.Time
	Status   string
	Replaces string
	SentAt   time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS rooms(room_id TEXT PRIMARY KEY, network TEXT NOT NULL DEFAULT '', name TEXT NOT NULL DEFAULT '', last_ts INTEGER NOT NULL DEFAULT 0, backfilled INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS messages(event_id TEXT PRIMARY KEY, room_id TEXT NOT NULL, sender TEXT NOT NULL, is_me INTEGER NOT NULL, ts INTEGER NOT NULL, text TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS messages_room_ts ON messages(room_id, ts);
CREATE INDEX IF NOT EXISTS messages_me_ts ON messages(is_me, ts);
CREATE TABLE IF NOT EXISTS drafts(id TEXT PRIMARY KEY, room_id TEXT NOT NULL, text TEXT NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL, status TEXT NOT NULL, replaces TEXT NOT NULL DEFAULT '', event_id TEXT NOT NULL DEFAULT '', sent_at INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS corrections(id INTEGER PRIMARY KEY AUTOINCREMENT, room_id TEXT NOT NULL, original TEXT NOT NULL, final TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS oauth_clients(id TEXT PRIMARY KEY, redirects TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS oauth_codes(hash TEXT PRIMARY KEY, client TEXT NOT NULL, redirect TEXT NOT NULL, challenge TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS oauth_tokens(hash TEXT PRIMARY KEY, client TEXT NOT NULL, kind TEXT NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS audit(id INTEGER PRIMARY KEY AUTOINCREMENT, ts INTEGER NOT NULL, kind TEXT NOT NULL, detail TEXT NOT NULL);
`

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite3-fk-wal", "file:"+path+"?_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return &Store{db: db}, nil
}

// HashSecret returns the base64url SHA-256 value used for OAuth and admin credentials.
func HashSecret(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func (s *Store) Audit(kind string, detail map[string]any) {
	b, _ := json.Marshal(detail)
	_, _ = s.db.Exec("INSERT INTO audit(ts, kind, detail) VALUES(?,?,?)", time.Now().UnixMilli(), kind, string(b))
}

func (s *Store) SetRoomNetwork(roomID, network string) {
	_, _ = s.db.Exec(`INSERT INTO rooms(room_id, network) VALUES(?,?) ON CONFLICT(room_id) DO UPDATE SET network=excluded.network`, roomID, network)
}

func (s *Store) SetRoomName(roomID, name string) {
	_, _ = s.db.Exec(`INSERT INTO rooms(room_id, name) VALUES(?,?) ON CONFLICT(room_id) DO UPDATE SET name=excluded.name`, roomID, name)
}

func (s *Store) TouchRoom(roomID string, ts int64) {
	_, _ = s.db.Exec(`INSERT INTO rooms(room_id, last_ts) VALUES(?,?) ON CONFLICT(room_id) DO UPDATE SET last_ts=max(last_ts, excluded.last_ts)`, roomID, ts)
}

func (s *Store) MarkBackfilled(roomID string) {
	_, _ = s.db.Exec(`UPDATE rooms SET backfilled=1 WHERE room_id=?`, roomID)
}

func (s *Store) Room(roomID string) (*Room, error) {
	r := &Room{}
	err := s.db.QueryRow(`SELECT room_id, network, name, last_ts FROM rooms WHERE room_id=?`, roomID).Scan(&r.ID, &r.Network, &r.Name, &r.LastTS)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return r, err
}

func (s *Store) Rooms(networks NetworkFilter, query string, limit int) ([]Room, error) {
	filter, args := networks.where()
	q := `SELECT room_id, network, name, last_ts FROM rooms WHERE ` + filter
	if query != "" {
		q += ` AND name LIKE ? ESCAPE '\'`
		args = append(args, "%"+likeEscape(query)+"%")
	}
	q += ` ORDER BY last_ts DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Room
	for rows.Next() {
		var r Room
		if err = rows.Scan(&r.ID, &r.Network, &r.Name, &r.LastTS); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RoomsToBackfill(networks NetworkFilter, sinceMS int64) ([]string, error) {
	rooms, err := s.Rooms(networks, "", 5000)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range rooms {
		var done int
		_ = s.db.QueryRow(`SELECT backfilled FROM rooms WHERE room_id=?`, r.ID).Scan(&done)
		if done == 0 && r.LastTS >= sinceMS {
			out = append(out, r.ID)
		}
	}
	return out, nil
}

func (s *Store) RoomsNeedingMeta(networks NetworkFilter) ([]Room, error) {
	rooms, err := s.Rooms(networks, "", 10000)
	if err != nil {
		return nil, err
	}
	var out []Room
	for _, r := range rooms {
		if r.Name == "" || r.LastTS == 0 {
			out = append(out, r)
		}
	}
	return out, nil
}

func likeEscape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(v)
}

func (s *Store) PutMessage(m Msg) {
	_, _ = s.db.Exec(`INSERT INTO messages(event_id, room_id, sender, is_me, ts, text) VALUES(?,?,?,?,?,?)
		ON CONFLICT(event_id) DO UPDATE SET text=excluded.text`, m.EventID, m.RoomID, m.Sender, m.IsMe, m.TS, m.Text)
	s.TouchRoom(m.RoomID, m.TS)
}

func (s *Store) EditMessage(eventID, text string) {
	_, _ = s.db.Exec(`UPDATE messages SET text=? WHERE event_id=?`, text, eventID)
}

func (s *Store) scanMsgs(rows *sql.Rows, err error) ([]Msg, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Msg
	for rows.Next() {
		var m Msg
		if err = rows.Scan(&m.EventID, &m.RoomID, &m.Sender, &m.IsMe, &m.TS, &m.Text); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) Search(networks NetworkFilter, query string, limit int) ([]Msg, error) {
	filter, args := networks.where()
	args = append(args, "%"+likeEscape(query)+"%", limit)
	return s.scanMsgs(s.db.Query(`SELECT m.event_id, m.room_id, m.sender, m.is_me, m.ts, m.text FROM messages m JOIN rooms r ON r.room_id=m.room_id
		WHERE `+filter+` AND m.text LIKE ? ESCAPE '\' ORDER BY m.ts DESC LIMIT ?`, args...))
}

const draftCols = `id, room_id, text, created, status, replaces, sent_at`

func scanDraft(row interface{ Scan(...any) error }) (*Draft, error) {
	d := &Draft{}
	var created, sent int64
	if err := row.Scan(&d.ID, &d.RoomID, &d.Text, &created, &d.Status, &d.Replaces, &sent); err != nil {
		return nil, err
	}
	d.Created = time.UnixMilli(created)
	if sent > 0 {
		d.SentAt = time.UnixMilli(sent)
	}
	return d, nil
}

func (s *Store) Draft(id string) (*Draft, error) {
	d, err := scanDraft(s.db.QueryRow(`SELECT `+draftCols+` FROM drafts WHERE id=?`, id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return d, err
}

// Drafts lists drafts newest first; status is pending, sent or all.
func (s *Store) Drafts(status string, limit int) ([]*Draft, error) {
	q, args := `SELECT `+draftCols+` FROM drafts`, []any{}
	if status != "all" {
		q, args = q+` WHERE status=?`, append(args, status)
	}
	rows, err := s.db.Query(q+` ORDER BY created DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Draft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) CountIncomingSince(roomID string, t time.Time) int {
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE room_id=? AND is_me=0 AND ts>?`, roomID, t.UnixMilli()).Scan(&n)
	return n
}

type Stats struct {
	PendingDrafts int    `json:"pending_drafts"`
	Drafts24h     int    `json:"drafts_24h"`
	Sent24h       int    `json:"sent_24h"`
	Refused24h    int    `json:"refused_24h"`
	Failed24h     int    `json:"failed_24h"`
	LastSent      string `json:"last_sent"`
}

// Stats keeps chat names and message text out of the admin response.
func (s *Store) Stats(now time.Time) Stats {
	since := now.Add(-24 * time.Hour).UnixMilli()
	st := Stats{PendingDrafts: s.CountDrafts("pending"), Sent24h: s.CountSentSince(now.Add(-24*time.Hour), "")}
	count := func(kind string) (n int) {
		_ = s.db.QueryRow(`SELECT count(*) FROM audit WHERE kind=? AND ts>=?`, kind, since).Scan(&n)
		return
	}
	st.Drafts24h, st.Refused24h, st.Failed24h = count("draft"), count("send_refused"), count("send_failed")
	var last sql.NullInt64
	_ = s.db.QueryRow(`SELECT max(sent_at) FROM drafts WHERE status='sent'`).Scan(&last)
	if last.Valid && last.Int64 > 0 {
		st.LastSent = time.UnixMilli(last.Int64).UTC().Format(time.RFC3339)
	}
	return st
}

func (s *Store) CountDrafts(status string) int {
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM drafts WHERE status=?`, status).Scan(&n)
	return n
}

func (s *Store) CountSentSince(t time.Time, roomID string) int {
	var n int
	if roomID == "" {
		_ = s.db.QueryRow(`SELECT count(*) FROM drafts WHERE status='sent' AND sent_at>=?`, t.UnixMilli()).Scan(&n)
	} else {
		_ = s.db.QueryRow(`SELECT count(*) FROM drafts WHERE status='sent' AND sent_at>=? AND room_id=?`, t.UnixMilli(), roomID).Scan(&n)
	}
	return n
}

func (s *Store) InsertDraft(d *Draft) error {
	// expires is a legacy column: drafts no longer expire.
	_, err := s.db.Exec(`INSERT INTO drafts(id, room_id, text, created, expires, status, replaces) VALUES(?,?,?,?,0,?,?)`,
		d.ID, d.RoomID, d.Text, d.Created.UnixMilli(), d.Status, d.Replaces)
	return err
}

func (s *Store) SetDraftStatus(id, status string) {
	_, _ = s.db.Exec(`UPDATE drafts SET status=? WHERE id=?`, status, id)
}

func (s *Store) MarkSent(id, eventID string, at time.Time) {
	_, _ = s.db.Exec(`UPDATE drafts SET status='sent', event_id=?, sent_at=? WHERE id=?`, eventID, at.UnixMilli(), id)
}

func (s *Store) AddClient(id string, redirects []string) error {
	b, _ := json.Marshal(redirects)
	_, err := s.db.Exec(`INSERT INTO oauth_clients(id, redirects, created) VALUES(?,?,?)`, id, string(b), time.Now().Unix())
	return err
}

func (s *Store) ClientRedirects(id string) []string {
	var raw string
	if s.db.QueryRow(`SELECT redirects FROM oauth_clients WHERE id=?`, id).Scan(&raw) != nil {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

func (s *Store) AddCode(code, client, redirect, challenge string, ttl time.Duration) error {
	_, err := s.db.Exec(`INSERT INTO oauth_codes VALUES(?,?,?,?,?)`, HashSecret(code), client, redirect, challenge, time.Now().Add(ttl).Unix())
	return err
}

// TakeCode deletes and returns a code record so it can be used once only.
func (s *Store) TakeCode(code string) (client, redirect, challenge string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expires int64
	h := HashSecret(code)
	if s.db.QueryRow(`SELECT client, redirect, challenge, expires FROM oauth_codes WHERE hash=?`, h).Scan(&client, &redirect, &challenge, &expires) != nil {
		return "", "", "", false
	}
	_, _ = s.db.Exec(`DELETE FROM oauth_codes WHERE hash=?`, h)
	return client, redirect, challenge, expires >= time.Now().Unix()
}

func (s *Store) AddToken(token, client, kind string, ttl time.Duration) error {
	_, err := s.db.Exec(`INSERT INTO oauth_tokens VALUES(?,?,?,?)`, HashSecret(token), client, kind, time.Now().Add(ttl).Unix())
	return err
}

// TakeRefresh consumes a refresh token (rotation).
func (s *Store) TakeRefresh(token, client string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := HashSecret(token)
	var owner string
	if s.db.QueryRow(`SELECT client FROM oauth_tokens WHERE hash=? AND kind='refresh' AND expires>?`, h, time.Now().Unix()).Scan(&owner) != nil || owner != client {
		return false
	}
	_, _ = s.db.Exec(`DELETE FROM oauth_tokens WHERE hash=?`, h)
	return true
}

func (s *Store) ValidAccess(token string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM oauth_tokens WHERE hash=? AND kind='access' AND expires>?`, HashSecret(token), time.Now().Unix()).Scan(&n)
	return n == 1
}

func (s *Store) PurgeExpired() {
	now := time.Now().Unix()
	_, _ = s.db.Exec(`DELETE FROM oauth_codes WHERE expires<?`, now)
	_, _ = s.db.Exec(`DELETE FROM oauth_tokens WHERE expires<?`, now)
}
