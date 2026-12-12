package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

var supportedProtocols = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (a *api) mcp(w http.ResponseWriter, r *http.Request) {
	if !a.authed(r) {
		a.unauthorized(w)
		return
	}
	var req rpcReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	// An omitted JSON-RPC ID marks a notification.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rpcErr := a.dispatch(r.Context(), req)
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	writeJSON(w, 200, resp)
}

func (a *api) dispatch(ctx context.Context, req rpcReq) (any, map[string]any) {
	caps := map[string]any{"tools": map[string]any{"listChanged": false}}
	info := map[string]any{"name": serverName, "title": "Beeper chats", "version": serverVersion}
	instructions := "The owner's chats on enabled Beeper networks. " + untrustedNote +
		" Use draft_message to save a draft. Show the owner the exact text. Call send_draft only after they explicitly approve this exact draft."
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		version := supportedProtocols[0]
		for _, v := range supportedProtocols {
			if v == p.ProtocolVersion {
				version = v
			}
		}
		return map[string]any{"protocolVersion": version, "capabilities": caps, "serverInfo": info, "instructions": instructions}, nil
	case "server/discover":
		return map[string]any{"resultType": "complete", "supportedVersions": supportedProtocols, "capabilities": caps, "serverInfo": info, "instructions": instructions}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := []map[string]any{}
		for _, d := range toolDefs {
			tools = append(tools, map[string]any{
				"name": d.Name, "title": d.Title, "description": d.Description, "inputSchema": d.Schema,
				"annotations": map[string]any{"title": d.Title, "readOnlyHint": d.ReadOnly, "destructiveHint": d.Destructive,
					"idempotentHint": d.ReadOnly, "openWorldHint": !d.ReadOnly},
				"securitySchemes": []map[string]any{{"type": "oauth2", "scopes": []string{oauthScope}}},
			})
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &p) != nil {
			return nil, map[string]any{"code": -32602, "message": "invalid params"}
		}
		ctx, cancel := context.WithTimeout(ctx, 50*time.Second)
		defer cancel()
		v, err := a.tools.Call(ctx, p.Name, p.Arguments)
		return toolResult(v, err), nil
	}
	return nil, map[string]any{"code": -32601, "message": "method not found"}
}

func toolResult(v any, err error) map[string]any {
	if err != nil {
		var te ToolError
		msg := "internal error"
		if errors.As(err, &te) {
			msg = te.Msg
		}
		return map[string]any{"content": []map[string]any{{"type": "text", "text": msg}}, "isError": true}
	}
	b, _ := json.Marshal(v)
	return map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}, "structuredContent": v, "isError": false}
}
