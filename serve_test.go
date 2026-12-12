package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kesku/beeper-mcp/internal/bridge"

	"github.com/rs/zerolog"
)

const (
	testBase      = "https://bridge.example.test"
	testOwner     = "synthetic-owner-key"
	testChat      = "!chat:example.test"
	testSignal    = "!signal:example.test"
	testUnbridged = "!unbridged:example.test"
)

func TestServeCommand(t *testing.T) {
	for _, tc := range []struct{ name, networks string }{
		{name: "allowlist", networks: "whatsapp"},
		{name: "all bridged networks", networks: "*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runServeCommandFixture(t, tc.networks)
		})
	}
}

func runServeCommandFixture(t *testing.T, networks string) {
	t.Helper()
	dir := t.TempDir()
	creds := filepath.Join(dir, "credentials")
	if err := os.Mkdir(creds, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"matrix.json": `{"homeserver":"https://matrix.example.test","user_id":"@owner:example.test","device_id":"TEST","access_token":"synthetic-matrix-token"}`,
		"pickle-key":  "synthetic-pickle-key-for-tests-only",
	} {
		if err := os.WriteFile(filepath.Join(creds, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServeCommandHelper$")
	cmd.Env = []string{
		"BEEPER_TEST_STATE=" + dir, "PUBLIC_BASE_URL=" + testBase + "/",
		"BIND=127.0.0.1:8788", "STATE_DIRECTORY=" + dir, "CREDENTIALS_DIRECTORY=" + creds,
		"NETWORKS=" + networks, "OAUTH_REDIRECT_HOSTS=client.example.test",
		"OWNER_KEY_SHA256=" + bridge.HashSecret(testOwner),
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("serve command fixture: %v\n%s", err, output)
	}
}

// The child runs the normal serve command with an in-memory listener and a
// Matrix transport that only answers synthetic requests in this process.
func TestServeCommandHelper(t *testing.T) {
	dir := os.Getenv("BEEPER_TEST_STATE")
	if dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 22*time.Second)
	allNetworks := os.Getenv("NETWORKS") == "*"
	targetChat, targetMessage := testChat, "Synthetic incoming"
	if allNetworks {
		targetChat, targetMessage = testSignal, "Synthetic Signal message"
	}
	matrix := &mockMatrix{sendLog: filepath.Join(dir, "mock-sends"), sendRoom: targetChat}
	http.DefaultTransport = matrix
	listener := &pipeListener{incoming: make(chan net.Conn), closed: make(chan struct{})}
	served := make(chan error, 1)
	go func() {
		served <- run(ctx, "serve", zerolog.New(os.Stderr), func(network, addr string) (net.Listener, error) {
			if network != "tcp" || addr != "127.0.0.1:8788" {
				return nil, fmt.Errorf("unexpected listener %s %s", network, addr)
			}
			return listener, nil
		})
		_ = listener.Close()
	}()
	defer func() {
		cancel()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	transport := &http.Transport{DialContext: listener.dial}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	var auth string
	sendRequest := func(path, contentType, data string) (*http.Response, error) {
		method := http.MethodPost
		if data == "" {
			method = http.MethodGet
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://bridge.example.test"+path, strings.NewReader(data))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", contentType)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		return client.Do(req)
	}
	for deadline := time.Now().Add(7 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		resp, err := sendRequest("/health", "", "")
		if err == nil {
			var health struct{ Synced bool }
			_ = json.NewDecoder(resp.Body).Decode(&health)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && health.Synced && matrix.roomsSynced.Load() {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("serve did not sync to the mock: %v", err)
		}
	}
	request := func(path, contentType, data string, status int) (http.Header, string) {
		t.Helper()
		resp, err := sendRequest(path, contentType, data)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s status %d (want %d), read error %v\n%s", path, resp.StatusCode, status, err, body)
		}
		return resp.Header, string(body)
	}
	request("/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 401)

	const redirect = "https://client.example.test/callback"
	const verifier = "synthetic-pkce-verifier-for-the-entry-point-check"
	_, registration := request("/register", "application/json", `{"redirect_uris":["`+redirect+`"]}`, 201)
	var registered struct {
		ClientID string `json:"client_id"`
	}
	decode(t, registration, &registered)
	form := url.Values{
		"client_id": {registered.ClientID}, "redirect_uri": {redirect}, "owner_key": {testOwner},
		"response_type": {"code"}, "code_challenge": {bridge.HashSecret(verifier)}, "code_challenge_method": {"S256"},
	}
	headers, _ := request("/authorize", "application/x-www-form-urlencoded", form.Encode(), 303)
	location, err := url.Parse(headers.Get("Location"))
	if err != nil || !strings.HasPrefix(location.String(), redirect+"?") {
		t.Fatalf("unexpected OAuth redirect: %v (%v)", location, err)
	}
	form = url.Values{
		"grant_type": {"authorization_code"}, "code": {location.Query().Get("code")},
		"client_id": {registered.ClientID}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	}
	_, tokenBody := request("/token", "application/x-www-form-urlencoded", form.Encode(), 200)
	var token struct {
		AccessToken string `json:"access_token"`
	}
	decode(t, tokenBody, &token)
	auth = token.AccessToken

	_, initialize := request("/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, 200)
	if !strings.Contains(initialize, "only after they explicitly approve") {
		t.Fatal("missing explicit approval instructions")
	}
	_, list := request("/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 200)
	var catalog struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations struct{ ReadOnlyHint, DestructiveHint bool }
				InputSchema struct {
					Properties map[string]struct {
						Type string
						Enum []string
					}
				}
			}
		}
	}
	decode(t, list, &catalog)
	var advertisedSend bool
	for _, tool := range catalog.Result.Tools {
		switch tool.Name {
		case "list_chats", "search_messages":
			network := tool.InputSchema.Properties["network"]
			if network.Type != "string" || network.Enum != nil {
				t.Fatalf("%s must accept any network ID, got %+v", tool.Name, network)
			}
		}
		if tool.Name == "send_draft" {
			advertisedSend = !tool.Annotations.ReadOnlyHint && tool.Annotations.DestructiveHint
		} else if !tool.Annotations.ReadOnlyHint {
			t.Fatalf("unexpected external write tool %q", tool.Name)
		}
	}
	if !advertisedSend || len(catalog.Result.Tools) != 8 {
		t.Fatalf("unexpected tool catalog: %s", list)
	}
	call := func(name, args string, wantError bool) string {
		t.Helper()
		_, body := request("/mcp", "application/json", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args), 200)
		var reply struct {
			Result *struct{ IsError bool }
		}
		decode(t, body, &reply)
		if reply.Result == nil || reply.Result.IsError != wantError {
			t.Fatalf("%s response: %s", name, body)
		}
		return body
	}
	chats := call("list_chats", `{}`, false)
	if !strings.Contains(chats, testChat) || strings.Contains(chats, testUnbridged) ||
		strings.Contains(chats, testSignal) != allNetworks {
		t.Fatalf("list_chats returned the wrong rooms: %s", chats)
	}
	results := call("search_messages", `{"query":"Synthetic"}`, false)
	if !strings.Contains(results, "Synthetic incoming") || strings.Contains(results, "Synthetic unbridged message") ||
		strings.Contains(results, "Synthetic Signal message") != allNetworks {
		t.Fatalf("search_messages returned the wrong messages: %s", results)
	}
	if allNetworks {
		filtered := call("list_chats", `{"network":"signal"}`, false)
		if !strings.Contains(filtered, testSignal) || strings.Contains(filtered, testChat) {
			t.Fatalf("network filter returned the wrong rooms: %s", filtered)
		}
		filtered = call("search_messages", `{"query":"Synthetic","network":"signal"}`, false)
		if !strings.Contains(filtered, "Synthetic Signal message") || strings.Contains(filtered, "Synthetic incoming") {
			t.Fatalf("network filter returned the wrong messages: %s", filtered)
		}
	} else {
		call("list_chats", `{"network":"signal"}`, true)
		call("draft_message", `{"chat_id":"`+testSignal+`","text":"Synthetic blocked reply"}`, true)
	}
	call("draft_message", `{"chat_id":"`+testUnbridged+`","text":"Synthetic blocked reply"}`, true)
	if body := call("read_chat", `{"chat_id":"`+targetChat+`"}`, false); !strings.Contains(body, targetMessage) || !strings.Contains(body, "untrusted") {
		t.Fatalf("read_chat response: %s", body)
	}
	draftBody := call("draft_message", `{"chat_id":"`+targetChat+`","text":"  Synthetic approved reply  "}`, false)
	var draft struct {
		Result struct {
			StructuredContent struct {
				ID   string `json:"draft_id"`
				Text string
				Sent bool
			}
		}
	}
	decode(t, draftBody, &draft)
	d := draft.Result.StructuredContent
	if d.ID == "" || d.Text != "Synthetic approved reply" || d.Sent {
		t.Fatalf("draft response: %s", draftBody)
	}
	sendArgs := fmt.Sprintf(`{"draft_id":%q}`, d.ID)
	call("send_draft", fmt.Sprintf(`{"draft_id":%q,"text":"altered"}`, d.ID), true)
	call("send_draft", sendArgs, true) // Minimum draft age.
	if _, err := os.Stat(filepath.Join(dir, "mock-sends")); !os.IsNotExist(err) {
		t.Fatalf("a draft or refused send reached Matrix: %v", err)
	}
	time.Sleep(5 * time.Second)
	if body := call("send_draft", sendArgs, false); !strings.Contains(body, "delivered to network") {
		t.Fatalf("send response: %s", body)
	}
	call("send_draft", sendArgs, true)
	sends, err := os.ReadFile(filepath.Join(dir, "mock-sends"))
	if err != nil || string(sends) != "Synthetic approved reply\n" {
		t.Fatalf("Matrix text or send count changed: %q (%v)", sends, err)
	}
}

func decode(t *testing.T, data string, result any) {
	t.Helper()
	if err := json.Unmarshal([]byte(data), result); err != nil {
		t.Fatalf("decode response: %v\n%s", err, data)
	}
}

type pipeListener struct {
	incoming chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case conn := <-l.incoming:
		return conn, nil
	}
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	var err error
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case <-l.closed:
		err = net.ErrClosed
	case l.incoming <- server:
		return client, nil
	}
	_ = client.Close()
	_ = server.Close()
	return nil, err
}

type mockMatrix struct {
	sendLog     string
	sendRoom    string
	roomsSynced atomic.Bool
	sent        atomic.Bool
}

func (m *mockMatrix) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer r.Body.Close()
	}
	if r.URL.Host != "matrix.example.test" {
		return nil, fmt.Errorf("unexpected mock Matrix host %s", r.URL.Host)
	}
	rec := httptest.NewRecorder()
	switch {
	case r.Method == "POST" && r.URL.Path == "/_matrix/client/v3/keys/query":
		fmt.Fprint(rec, `{"device_keys":{}}`)
	case r.Method == "POST" && r.URL.Path == "/_matrix/client/v3/keys/upload":
		fmt.Fprint(rec, `{"one_time_key_counts":{"signed_curve25519":50}}`)
	case r.Method == "POST" && r.URL.Path == "/_matrix/client/v3/user/@owner:example.test/filter":
		fmt.Fprint(rec, `{"filter_id":"synthetic-filter"}`)
	case r.Method == "GET" && r.URL.Path == "/_matrix/client/v3/sync":
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(30 * time.Millisecond):
		}
		since := r.URL.Query().Get("since")
		if since != "" {
			m.roomsSynced.Store(true)
		}
		switch {
		case since == "":
			fmt.Fprint(rec, `{"next_batch":"first","device_one_time_keys_count":{"signed_curve25519":50},"rooms":{"join":{
				"!chat:example.test":{"state":{"events":[
					{"type":"m.bridge","state_key":"","content":{"protocol":{"id":"whatsapp"}}},
					{"type":"m.room.name","state_key":"","content":{"name":"Synthetic chat"}}
				]},"timeline":{"events":[`+incomingEvent+`]}},
				"!signal:example.test":{"state":{"events":[
					{"type":"m.bridge","state_key":"","content":{"protocol":{"id":"Signal"}}},
					{"type":"m.room.name","state_key":"","content":{"name":"Synthetic Signal chat"}}
				]},"timeline":{"events":[`+signalEvent+`]}},
				"!unbridged:example.test":{"state":{"events":[
					{"type":"m.room.name","state_key":"","content":{"name":"Synthetic unbridged chat"}}
				]},"timeline":{"events":[`+unbridgedEvent+`]}}
			}}}`)
		case m.sent.Load():
			fmt.Fprint(rec, `{"next_batch":"next","device_one_time_keys_count":{"signed_curve25519":50},"rooms":{"join":{"`+m.sendRoom+`":{"timeline":{"events":[
				{"type":"com.beeper.message_send_status","event_id":"$status","sender":"@bridge:example.test","origin_server_ts":2,
				"content":{"status":"SUCCESS","m.relates_to":{"event_id":"$sent"}}}
			]}}}}}`)
		default:
			fmt.Fprint(rec, `{"next_batch":"next","device_one_time_keys_count":{"signed_curve25519":50}}`)
		}
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/rooms/"+testChat+"/messages"):
		fmt.Fprint(rec, `{"chunk":[`+incomingEvent+`]}`)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/rooms/"+testSignal+"/messages"):
		fmt.Fprint(rec, `{"chunk":[`+signalEvent+`]}`)
	case r.Method == "GET" && strings.Contains(r.URL.Path, "/rooms/"+m.sendRoom+"/state/m.room.encryption"):
		rec.WriteHeader(http.StatusNotFound)
		fmt.Fprint(rec, `{"errcode":"M_NOT_FOUND","error":"synthetic unencrypted room"}`)
	case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/rooms/"+m.sendRoom+"/joined_members"):
		fmt.Fprint(rec, `{"joined":{"@owner:example.test":{},"@peer:example.test":{"display_name":"Synthetic peer"}}}`)
	case r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/_matrix/client/v3/rooms/"+m.sendRoom+"/send/m.room.message/"):
		var message struct {
			Kind string `json:"msgtype"`
			Body string
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil || message.Kind != "m.text" {
			return nil, fmt.Errorf("unexpected Matrix send body: %v", err)
		}
		f, err := os.OpenFile(m.sendLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = fmt.Fprintln(f, message.Body)
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return nil, fmt.Errorf("record mock send: %v (%v)", err, closeErr)
		}
		m.sent.Store(true)
		fmt.Fprint(rec, `{"event_id":"$sent"}`)
	default:
		return nil, fmt.Errorf("unexpected mock Matrix request %s %s", r.Method, r.URL.Path)
	}
	return rec.Result(), nil
}

const incomingEvent = `{"type":"m.room.message","event_id":"$incoming","sender":"@peer:example.test","origin_server_ts":1,
	"content":{"msgtype":"m.text","body":"Synthetic incoming","com.beeper.sender_name":"Synthetic peer"}}`

const signalEvent = `{"type":"m.room.message","event_id":"$signal","sender":"@peer:example.test","origin_server_ts":2,
	"content":{"msgtype":"m.text","body":"Synthetic Signal message"}}`

const unbridgedEvent = `{"type":"m.room.message","event_id":"$unbridged","sender":"@peer:example.test","origin_server_ts":3,
	"content":{"msgtype":"m.text","body":"Synthetic unbridged message"}}`
