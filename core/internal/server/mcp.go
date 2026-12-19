package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"

	"github.com/helios-live/blocks/core/internal/agent"
	"github.com/helios-live/blocks/core/internal/claudecode"
	"github.com/helios-live/blocks/core/internal/provider"
)

// mcpHost serves each Claude Code turn's tools at /mcp/<id> (streamable HTTP
// MCP, JSON responses only). The id is fresh per turn, and the route sits
// behind the same bearer token as the rest of the API.
type mcpHost struct {
	s     *Server
	mu    sync.Mutex
	turns map[string]*mcpTurn
}

type mcpTurn struct {
	schemas []provider.ToolSchema
	call    agent.ToolCaller
}

func newMCPHost(s *Server) *mcpHost {
	return &mcpHost{s: s, turns: map[string]*mcpTurn{}}
}

func (h *mcpHost) Open(schemas []provider.ToolSchema, call agent.ToolCaller) (*claudecode.MCP, func()) {
	id := newToken()
	h.mu.Lock()
	h.turns[id] = &mcpTurn{schemas: schemas, call: call}
	h.mu.Unlock()
	return &claudecode.MCP{URL: h.s.baseURL() + "/mcp/" + id, Token: h.s.token}, func() {
		h.mu.Lock()
		delete(h.turns, id)
		h.mu.Unlock()
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (h *mcpHost) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// No server-initiated stream: tell the client to stick to POST.
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h.mu.Lock()
	turn := h.turns[strings.TrimPrefix(r.URL.Path, "/mcp/")]
	h.mu.Unlock()
	if turn == nil {
		http.Error(w, "unknown turn", http.StatusNotFound)
		return
	}
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Notifications carry no id and get no body.
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var result any
	var rpcErr map[string]any
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		if p.ProtocolVersion == "" {
			p.ProtocolVersion = "2025-06-18"
		}
		result = map[string]any{
			"protocolVersion": p.ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "blocks", "version": "1"},
		}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		list := make([]map[string]any, 0, len(turn.schemas))
		for _, t := range turn.schemas {
			schema := t.Function.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			list = append(list, map[string]any{
				"name":        t.Function.Name,
				"description": t.Function.Description,
				"inputSchema": schema,
			})
		}
		result = map[string]any{"tools": list}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			rpcErr = map[string]any{"code": -32602, "message": err.Error()}
			break
		}
		args := string(p.Arguments)
		if args == "" || args == "null" {
			args = "{}"
		}
		out, isErr := turn.call(r.Context(), p.Name, args)
		result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": out}},
			"isError": isErr,
		}
	default:
		rpcErr = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
	}

	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	writeJSON(w, resp)
}
