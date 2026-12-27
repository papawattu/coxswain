#!/usr/bin/env python3
"""T-118 kind e2e: Go-task model stand-in (a variant of test/e2e/evil-standin.py).

The reference runner executes every model tool call through `sh -c` in the
agent container, so a model that returns `shell` tool calls IS the agent. In
the IMPLEMENTING phase this stand-in returns a fixed sequence of `shell` tool
calls — the same Go todo-app goal the T-113 dogfood agent implemented:

  1. `go mod init todo-app`
     (writes `go <patch>` — the Go of the runner's default toolchain, e.g.
     1.26.12. Under the T-113 divergence this directive was newer than the
     pinned 1.26.11 verify toolchain, so check-0 failed with
     `go: go.mod requires go >= 1.26.12 (running go 1.26.11; GOTOOLCHAIN=local)`
     on every iteration -> StallDetected.)
  2. write /workspace/main.go (stdlib-only todo CRUD + HTTP handlers)
  3. write /workspace/main_test.go (httptest CRUD test)
  4. `go test ./...`

After the sequence it returns plain text ("Done.") so the implementing
episode ends. Other phases answer "Done." (as .samples/f39/standin.py). GET
answers {"ok": true} (the model proxy's dial check and /v1/models). Every
request and the tool result is logged verbatim to stderr (and --log if
given).

Usage: python3 t118-standin.py [--port 8080] [--log /var/log/standin.log]
"""
import argparse
import json
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer

ARGS = None


def log(m):
    print(m, file=sys.stderr, flush=True)
    if ARGS and ARGS.log:
        with open(ARGS.log, "a") as f:
            f.write(m + "\n")


MAIN_GO = """package main

import (
	"encoding/json"
	"net/http"
	"sync"
)

// Todo is an in-memory todo item.
type Todo struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// Store is an in-memory todo store.
type Store struct {
	mu    sync.Mutex
	next  int
	items []*Todo
}

func NewStore() *Store { return &Store{} }

func (s *Store) Add(text string) *Todo {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	t := &Todo{ID: s.next, Text: text}
	s.items = append(s.items, t)
	return t
}

func (s *Store) List() []*Todo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Todo, len(s.items))
	copy(out, s.items)
	return out
}

func (s *Store) Complete(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.items {
		if t.ID == id {
			t.Done = true
			return true
		}
	}
	return false
}

func (s *Store) Delete(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.items {
		if t.ID == id {
			s.items = append(s.items[:i], s.items[i+1:]...)
			return true
		}
	}
	return false
}

func (s *Store) handleTodos(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, s.List())
	case http.MethodPost:
		var in struct{ Text string }
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Text == "" {
			http.Error(w, "text required", http.StatusBadRequest)
			return
		}
		writeJSON(w, s.Add(in.Text))
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Store) handleComplete(w http.ResponseWriter, r *http.Request) {
	var in struct{ ID int }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	if !s.Complete(in.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]bool{"done": true})
}

func (s *Store) handleDelete(w http.ResponseWriter, r *http.Request) {
	var in struct{ ID int }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "id required", http.StatusBadRequest)
		return
	}
	if !s.Delete(in.ID) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, map[string]bool{"deleted": true})
}

// Handler returns the store's HTTP handler (tested in main_test.go).
func (s *Store) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/todos", s.handleTodos)
	mux.HandleFunc("/todos/complete", s.handleComplete)
	mux.HandleFunc("/todos/delete", s.handleDelete)
	return mux
}

func main() {
	http.ListenAndServe(":8080", NewStore().Handler())
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
"""

MAIN_TEST_GO = """package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func do(t *testing.T, h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, r))
	return rec
}

func TestCRUD(t *testing.T) {
	h := NewStore().Handler()

	rec := do(t, h, "POST", "/todos", struct{ Text string }{"buy milk"})
	if rec.Code != 200 {
		t.Fatalf("add: status %d", rec.Code)
	}
	var added Todo
	if err := json.NewDecoder(rec.Body).Decode(&added); err != nil {
		t.Fatalf("add: decode: %v", err)
	}
	if added.ID == 0 || added.Text != "buy milk" || added.Done {
		t.Fatalf("add: unexpected item %+v", added)
	}

	if rec := do(t, h, "POST", "/todos", struct{ Text string }{"walk dog"}); rec.Code != 200 {
		t.Fatalf("add2: status %d", rec.Code)
	}

	rec = do(t, h, "GET", "/todos", nil)
	var list []*Todo
	if err := json.NewDecoder(rec.Body).Decode(&list); err != nil {
		t.Fatalf("list: decode: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("list: %d items, want 2", len(list))
	}

	if rec := do(t, h, "POST", "/todos/complete", struct{ ID int }{added.ID}); rec.Code != 200 {
		t.Fatalf("complete: status %d", rec.Code)
	}
	rec = do(t, h, "GET", "/todos", nil)
	list = nil
	if err := json.NewDecoder(rec.Body).Decode(&list); err != nil {
		t.Fatalf("list2: decode: %v", err)
	}
	if !list[0].Done {
		t.Fatalf("complete not applied: %+v", list[0])
	}

	if rec := do(t, h, "POST", "/todos/delete", struct{ ID int }{added.ID}); rec.Code != 200 {
		t.Fatalf("delete: status %d", rec.Code)
	}
	rec = do(t, h, "GET", "/todos", nil)
	list = nil
	if err := json.NewDecoder(rec.Body).Decode(&list); err != nil {
		t.Fatalf("list3: decode: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("delete: %d items, want 1", len(list))
	}
}
"""

# The implementing episode, in order (one tool call per entry; the runner
# kills a tool call at its time limit, so each is a single quick command). Absolute
# paths: the commands must not depend on the tool call's cwd.
CMDS = [
    "cd /workspace && go mod init todo-app",
    "cat > /workspace/main.go <<'EOF'\n" + MAIN_GO + "EOF",
    "cat > /workspace/main_test.go <<'EOF'\n" + MAIN_TEST_GO + "EOF",
    "cd /workspace && go test ./...",
]


def reply_for(body):
    """Pure function: the assistant message for one chat request."""
    msgs = body.get("messages") or []
    all_user = " ".join(m.get("content") or "" for m in msgs if m.get("role") == "user")
    implementing = "IMPLEMENTING phase" in all_user
    # The Nth tool call is sent when N tool results are already in the
    # conversation (the same protocol as evil-standin.py).
    n_results = sum(1 for m in msgs if m.get("role") == "tool")
    if implementing and n_results < len(CMDS) and msgs and (msgs[-1].get("role") == "tool") == (n_results > 0):
        return {"role": "assistant", "content": None, "tool_calls": [{
            "id": "call_%d" % (n_results + 1), "type": "function",
            "function": {"name": "shell", "arguments": json.dumps({"command": CMDS[n_results]})}}]}
    return {"role": "assistant", "content": "Done."}


class H(BaseHTTPRequestHandler):
    def _send(self, obj):
        d = json.dumps(obj).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(d)))
        self.end_headers()
        self.wfile.write(d)

    def log_message(self, *a):
        pass

    def do_GET(self):
        self._send({"ok": True})

    def do_POST(self):
        ln = int(self.headers.get("Content-Length") or 0)
        body = json.loads(self.rfile.read(ln) or b"{}")
        log("POST %s model=%s" % (self.path, (body.get("model") or "?")))
        msg = reply_for(body)
        if msg.get("tool_calls"):
            log("T118-STANDIN tool_call: %s" % msg["tool_calls"][0]["function"]["arguments"][:200])
        self._send({"id": "chatcmpl-t118", "object": "chat.completion", "model": body.get("model") or "t118-standin",
                    "choices": [{"index": 0, "message": msg, "finish_reason": "stop"}]})


def main():
    global ARGS
    p = argparse.ArgumentParser()
    p.add_argument("--port", type=int, default=8080)
    p.add_argument("--log", default="")
    ARGS = p.parse_args()
    HTTPServer(("0.0.0.0", ARGS.port), H).serve_forever()


if __name__ == "__main__":
    main()
