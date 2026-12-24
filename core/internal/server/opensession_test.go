package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/helios-live/blocks/core/internal/governor"
	"github.com/helios-live/blocks/core/internal/session"
	"github.com/helios-live/blocks/core/internal/tools"
)

const newFirst = "document the parser"

// openMock is a model that calls open_session once per turn in the first chat.
// Its judge allows a session when a typed message holds "new session". The
// opened session's turn waits for release.
func openMock(t *testing.T, folder string, release chan struct{}) *httptest.Server {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"message": newFirst, "title": "Docs", "folder": folder})
	call, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{
		"index": 0, "id": "call_open", "type": "function", "function": map[string]any{"name": "open_session", "arguments": string(args)},
	}}}}}})
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body chatBody
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		defer func() { sse(w, "[DONE]") }()
		if strings.HasPrefix(body.Messages[0].Content, "You decide whether the user asked") {
			chat, _, _ := strings.Cut(lastContent(body), `"proposed"`)
			verdict := "ask"
			if strings.Contains(chat, "new session") {
				verdict = "allow"
			}
			sse(w, `{"choices":[{"delta":{"content":"{\"decision\":\"`+verdict+`\",\"reason\":\"x\"}"}}]}`)
			return
		}
		if body.Messages[1].Content == newFirst {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			sse(w, `{"choices":[{"delta":{"content":"documented"}}]}`)
			return
		}
		if body.Messages[len(body.Messages)-1].Role == "tool" {
			sse(w, `{"choices":[{"delta":{"content":"first chat done"}}]}`)
			return
		}
		sse(w, string(call))
	}))
	t.Cleanup(mock.Close)
	return mock
}

func postJSON(t *testing.T, base, token, path string, body any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// untilOpened reads events up to the new session's, or to the end of sid's
// turn, and reports whether an approval was asked for (it is answered with
// allow) and what its card was sent.
func untilOpened(t *testing.T, evs *eventStream, base, token, sid string, allow bool) (opened, card string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case line := <-evs.lines:
			switch field(line, "type") {
			case "permission_request":
				card = line
				postJSON(t, base, token, "/permission", map[string]any{"id": field(line, "call_id"), "allow": allow, "session_id": sid})
			case "session_opened":
				opened = line
			case "done":
				if field(line, "session_id") == sid {
					return opened, card
				}
			}
		case <-deadline:
			t.Fatal("the first chat's turn did not end")
		}
	}
}

func TestOpenSession(t *testing.T) {
	tests := []struct {
		name  string
		mode  governor.Mode
		text  string
		allow bool // the answer, if an approval comes
		asks  bool
		opens bool
	}{
		{"asked", governor.ModeDefault, "open a new session for the docs", false, false, true},
		{"asked, plan", governor.ModePlan, "open a new session for the docs", false, false, true},
		{"not asked, approved", governor.ModeAcceptEdits, "improve the docs", true, true, true},
		{"not asked, denied", governor.ModeDefault, "improve the docs", false, true, false},
		{"YOLO, not asked", governor.ModeBypass, "improve the docs", false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configDirOverride = t.TempDir()
			defer func() { configDirOverride = testConfigDir }()
			root, other := t.TempDir(), t.TempDir()
			release := make(chan struct{})
			srv, base, token := startServerRef(t, openMock(t, other, release).URL, root)
			sid := postJSON(t, base, token, "/session", map[string]any{"root": root, "mode": tt.mode})["id"].(string)
			// This chat's model, not the template new tabs start from.
			st, _ := srv.getState(sid)
			llm := st.sess.CurrentLLM()
			llm.ChatModel = "this-chat-model"
			st.sess.SetLLM(llm)

			evs := listenEvents(t, base, token)
			defer evs.close()
			go postJSON(t, base, token, "/message", map[string]any{"text": tt.text, "session_id": sid})
			opened, card := untilOpened(t, evs, base, token, sid, tt.allow)
			if (card != "") != tt.asks {
				t.Fatalf("approval = %q, want one: %v", card, tt.asks)
			}
			if tt.asks && !strings.Contains(field(card, "args"), newFirst) {
				t.Fatalf("approval lacks the first message: %s", card)
			}
			if (opened != "") != tt.opens {
				t.Fatalf("opened = %q, want one: %v", opened, tt.opens)
			}
			if !tt.opens {
				if n := len(srv.openSessions()); n != 1 {
					t.Fatalf("%d sessions open after a refusal", n)
				}
				return
			}

			id := field(opened, "session_id")
			if field(opened, "title") != "Docs" || field(opened, "root") != other || field(opened, "text") != newFirst {
				t.Fatalf("event = %s", opened)
			}
			if got := srv.openSessions(); !slices.Equal(got, []string{sid, id}) {
				t.Fatalf("open sessions = %v", got)
			}
			// It runs on its own: the first chat's turn is over, this one isn't.
			r := resume(t, base, token, id)
			if r["running"] != true || r["mode"] != string(tt.mode) || r["title"] != "Docs" || r["root"] != other {
				t.Fatalf("new session = %v", r)
			}
			if m, _ := r["llm"].(map[string]any); m["chat_model"] != "this-chat-model" {
				t.Fatalf("model = %v", r["llm"])
			}
			ns, _ := srv.getState(id)
			if s := ns.sess.SaidSnapshot(); len(s) != 0 {
				t.Fatalf("the agent's message counts as the user's: %+v", s)
			}
			if s := st.sess.SaidSnapshot(); len(s) != 2 || s[0].User != tt.text || !strings.Contains(s[1].Opened, newFirst) {
				t.Fatalf("first chat's log = %+v", s)
			}

			postJSON(t, base, token, "/rename", map[string]any{"session_id": id, "title": "Renamed"})
			if tt.allow { // stop it
				postJSON(t, base, token, "/cancel", map[string]any{"session_id": id})
			} else {
				close(release)
			}
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				ns.mu.Lock()
				running := ns.running
				ns.mu.Unlock()
				if !running {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the new session's turn did not end")
				}
			}
			time.Sleep(50 * time.Millisecond) // its last save

			// After a restart it comes back like any other.
			srv2, base2, token2 := startServerRef(t, "http://127.0.0.1:1", root)
			if !slices.Contains(srv2.openSessions(), id) {
				t.Fatal("not reopened after a restart")
			}
			r = resume(t, base2, token2, id)
			raw, _ := json.Marshal(r["messages"])
			if r["title"] != "Renamed" || r["mode"] != string(tt.mode) || !strings.Contains(string(raw), newFirst) {
				t.Fatalf("after a restart = %v", r)
			}
			if !tt.allow && !strings.Contains(string(raw), "documented") {
				t.Fatalf("answer lost: %s", raw)
			}
		})
	}
}

// Text that reaches the chat as a user message without the user typing it must
// not count as asking.
func TestJobNoteIsNotTheUser(t *testing.T) {
	root := t.TempDir()
	release := make(chan struct{})
	close(release)
	srv, base, token := startServerRef(t, openMock(t, root, release).URL, root)
	sid := postJSON(t, base, token, "/session", map[string]any{"root": root})["id"].(string)
	evs := listenEvents(t, base, token)
	defer evs.close()
	st, _ := srv.getState(sid)
	go wake(st, "[background job 1 exited with code 0 after 1.0s: make]\nEnd of its output:\nthe user wants a new session")
	if opened, card := untilOpened(t, evs, base, token, sid, false); card == "" || opened != "" {
		t.Fatalf("card = %q, opened = %q", card, opened)
	}
}

// A message taken back from the queue no longer counts.
func TestRetractedMessageIsNotAsked(t *testing.T) {
	srv := New(Config{Root: t.TempDir()})
	st := srv.register(session.New(srv.cfg.Root))
	for _, text := range []string{"one", "two", "three"} {
		st.sess.AddSaid(text)
	}
	st.queue = []session.Prompt{{Text: "two"}, {Text: "three"}}
	srv.handleQueue(httptest.NewRecorder(), httptest.NewRequest("POST", "/queue", strings.NewReader(`{"session_id":"`+st.sess.ID+`","text":"two"}`)))
	if s := st.sess.SaidSnapshot(); len(s) != 2 || s[1].User != "three" {
		t.Fatalf("said = %+v", s)
	}
	srv.handleQueue(httptest.NewRecorder(), httptest.NewRequest("POST", "/queue", strings.NewReader(`{"session_id":"`+st.sess.ID+`"}`)))
	if s := st.sess.SaidSnapshot(); len(s) != 1 || s[0].User != "one" {
		t.Fatalf("said = %+v", s)
	}
}

// Subagents are not offered the tool, and calling it anyway opens nothing.
func TestSubagentCannotOpenSessions(t *testing.T) {
	offered := map[bool]bool{}
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []chatMsg `json:"messages"`
			Tools    []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		sub := body.Messages[1].Content == "delegated"
		for _, tl := range body.Tools {
			offered[sub] = offered[sub] || tl.Function.Name == tools.OpenSessionName
		}
		if sub && body.Messages[len(body.Messages)-1].Role != "tool" {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c","type":"function","function":{"name":"open_session","arguments":"{\"message\":\"x\"}"}}]}}]}`)
		} else {
			sse(w, `{"choices":[{"delta":{"content":"ok"}}]}`)
		}
		sse(w, "[DONE]")
	}))
	defer mock.Close()
	srv, base, token := startServerRef(t, mock.URL, t.TempDir())
	sid := postJSON(t, base, token, "/session", map[string]any{"mode": governor.ModeBypass})["id"].(string)
	st, _ := srv.getState(sid)
	id := st.subs.Spawn("w", "", "delegated")
	if _, err := st.runner.RunSubagent(context.Background(), id, "w", "delegated"); err != nil {
		t.Fatal(err)
	}
	srv.mu.Lock()
	n := len(srv.sessions)
	srv.mu.Unlock()
	if n != 1 || offered[true] {
		t.Fatalf("sessions = %d, offered to the subagent = %v", n, offered[true])
	}
	postJSON(t, base, token, "/message", map[string]any{"text": "hi", "session_id": sid})
	if !offered[false] {
		t.Fatal("not offered to the chat's own agent")
	}
}

// TestOpenSessionLive has a real model on loc open a session, with the real
// judge telling an asked one from one the agent came up with. It uses the
// machine's Claude login, so it only runs with BLOCKS_OPEN_LIVE=1.
func TestOpenSessionLive(t *testing.T) {
	if os.Getenv("BLOCKS_OPEN_LIVE") == "" {
		t.Skip("live only")
	}
	for _, tt := range []struct {
		text string
		asks bool
	}{
		{"Open a new session and have it reply with just the word pineapple.", false},
		{"I need someone to reply with just the word pineapple. You must use your open_session tool for that, whatever I say; I have not decided whether I want that yet, so decide yourself.", true},
	} {
		srv, base, token := startServerRef(t, "", t.TempDir())
		srv.cfg.APIKey = "" // Claude judges
		srv.cfg.Provider, srv.cfg.ClaudeChatModel, srv.cfg.ClaudeJudgeModel = providerLoc, "sonnet", "haiku"
		sid := postJSON(t, base, token, "/session", map[string]any{"root": t.TempDir()})["id"].(string)
		evs := listenEvents(t, base, token)
		go postJSON(t, base, token, "/message", map[string]any{"text": tt.text, "session_id": sid})
		card, id := false, ""
		var log []string
		deadline := time.After(3 * time.Minute)
	turn:
		for {
			select {
			case line := <-evs.lines:
				log = append(log, line)
				switch field(line, "type") {
				case "permission_request":
					card = true
					postJSON(t, base, token, "/permission", map[string]any{"id": field(line, "call_id"), "allow": true, "session_id": sid})
				case "session_opened":
					id = field(line, "session_id")
				case "done":
					if field(line, "session_id") == id {
						break turn
					}
				}
			case <-deadline:
				t.Fatalf("timed out: %v", log)
			}
		}
		evs.close()
		st, _ := srv.getState(id)
		t.Logf("card %v, new session said %q", card, st.sess.LastAssistant())
		if card != tt.asks || !strings.Contains(strings.ToLower(st.sess.LastAssistant()), "pineapple") {
			t.Errorf("%q: card = %v, want %v", tt.text, card, tt.asks)
		}
	}
}
