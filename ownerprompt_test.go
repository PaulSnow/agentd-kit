package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// fakePrompts answers prompts as the hub would, and records them.
func fakePrompts(t *testing.T, d ErrandDone) *[]Errand {
	t.Helper()
	var asked []Errand
	old := promptRequester
	promptRequester = func(_, host string, e Errand) (ErrandDone, error) {
		if host != "laptop" {
			t.Errorf("asked on %s", host)
		}
		asked = append(asked, e)
		return d, nil
	}
	t.Cleanup(func() { promptRequester = old })
	return &asked
}

func decodeReply(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("reply %q: %v", text, err)
	}
	return out
}

// The ops agent, which acts on the owner's messages alone, runs a prompt
// on the owner's machine directly and gets its answer.
func TestOwnerPromptDirect(t *testing.T) {
	h := newOpsH(t)
	asked := fakePrompts(t, ErrandDone{OK: true, Output: "report.pdf is in ~/Downloads\n"})
	srv := h.server()
	if contains(srv.tools(), ToolOwnerPrompt) {
		t.Error("offered with no host marked owner")
	}
	if _, refused := h.call(ToolOwnerPrompt, `{"text": "find report.pdf"}`); !refused {
		t.Error("ran with no host marked owner")
	}
	h.cfg.Hosts = map[string]HostConfig{"laptop": {Owner: true}, "buildhost": {}}
	if !contains(h.server().tools(), ToolOwnerPrompt) || !strings.Contains(opsAllowed(h.cfg, "/clone"), "mcp__agentd__"+ToolOwnerPrompt) {
		t.Errorf("not offered: %v", h.server().tools())
	}
	out, refused := h.call(ToolOwnerPrompt, `{"text": "find report.pdf in Downloads", "dir": "~/Downloads", "timeout": "2m"}`)
	if refused || out["answer"] != "report.pdf is in ~/Downloads\n" || out["host"] != "laptop" {
		t.Fatalf("reply %v", out)
	}
	if len(*asked) != 1 || (*asked)[0].Text != "find report.pdf in Downloads" || (*asked)[0].Dir != "~/Downloads" || (*asked)[0].TimeoutSec != 120 {
		t.Errorf("asked %+v", *asked)
	}
	for _, bad := range []string{`{"text": ""}`, `{"text": "x", "timeout": "2h"}`, `{"text": "x", "entry": "o:1"}`} {
		if _, refused := h.call(ToolOwnerPrompt, bad); !refused {
			t.Errorf("%s was not refused", bad)
		}
	}
	if len(*asked) != 1 {
		t.Errorf("a refused call ran: %+v", *asked)
	}
	if len(h.logState().Ops) != 0 {
		t.Error("a direct prompt was proposed")
	}
}

// A console thread's agent runs it directly too, and is allowed it, but
// not on a public repository.
func TestOwnerPromptConsoleAgent(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Hosts = map[string]HostConfig{"laptop": {Owner: true}}
	cfg.Repositories = map[string]Repository{"widgets": {}, "site": {Public: true}}
	srv := &MCPServer{cfg: &cfg, sess: Session{Repository: "widgets", Role: RoleQuery}}
	if !contains(srv.tools(), ToolOwnerPrompt) || !srv.ownerPromptDirect() || !strings.Contains(withOwnerPrompt(&cfg, "widgets", "x"), ToolOwnerPrompt) {
		t.Errorf("console agent: %v", srv.tools())
	}
	pub := &MCPServer{cfg: &cfg, sess: Session{Repository: "site", Role: RoleQuery}}
	if contains(pub.tools(), ToolOwnerPrompt) || withOwnerPrompt(&cfg, "site", "x") != "x" {
		t.Error("offered on a public repository")
	}
	if _, refused := pub.call(ToolOwnerPrompt, json.RawMessage(`{"text": "x"}`)); !refused {
		t.Error("ran on a public repository")
	}
}

// A working session only proposes a prompt; it runs on the owner's yes,
// and the session reads its answer with the entry.
func TestOwnerPromptSessionNeedsTheOwnersYes(t *testing.T) {
	h := newOpsH(t)
	h.cfg.Hosts = map[string]HostConfig{"laptop": {Owner: true}}
	var asked []Errand
	h.env.prompt = func(_, host string, e Errand) (ErrandDone, error) {
		asked = append(asked, e)
		return ErrandDone{OK: true, Output: "found it: ~/Downloads/spec.pdf"}, nil
	}
	read := func() ([]Event, error) { return h.events(), nil }
	srv := &MCPServer{cfg: h.cfg, name: "w1", log: NewLogWriter(h.buf), read: read, now: h.clock.Now}
	if !contains(srv.tools(), ToolOwnerPrompt) || srv.ownerPromptDirect() {
		t.Fatalf("session: %v", srv.tools())
	}
	if _, refused := srv.call(ToolOwnerPrompt, json.RawMessage(`{"text": "find spec.pdf"}`)); !refused {
		t.Error("a proposal without why was not refused")
	}
	text, refused := srv.call(ToolOwnerPrompt, json.RawMessage(`{"text": "find spec.pdf in Downloads", "why": "the issue cites it"}`))
	if refused {
		t.Fatalf("refused: %s", text)
	}
	id := decodeReply(t, text)["proposed"].(string)
	r := h.record(id)
	if r.Op != OpsPrompt || r.By != "w1" || r.Host != "laptop" || !strings.HasPrefix(r.Summary, "w1 asks:") || !strings.Contains(r.Summary, "find spec.pdf in Downloads") || !r.open() {
		t.Errorf("proposed %+v", r)
	}
	entry := func() map[string]any {
		text, refused := srv.call(ToolOwnerPrompt, json.RawMessage(`{"entry": "`+id+`"}`))
		if refused {
			t.Fatalf("entry refused: %s", text)
		}
		return decodeReply(t, text)
	}
	h.ticks(3, time.Minute)
	if len(asked) != 0 || entry()["state"] != "waiting" {
		t.Fatalf("ran before the yes: %v", asked)
	}
	if err := h.answer(id, true); err != nil {
		t.Fatal(err)
	}
	h.ticks(2, time.Minute)
	if len(asked) != 1 || asked[0].Text != "find spec.pdf in Downloads" || asked[0].TimeoutSec != int64(ownerPromptWait/time.Second) {
		t.Fatalf("asked %+v", asked)
	}
	if got := entry(); got["state"] != "done" || got["answer"] != "found it: ~/Downloads/spec.pdf" {
		t.Errorf("entry %v", got)
	}
	// Another session cannot read it.
	other := &MCPServer{cfg: h.cfg, name: "w2", log: NewLogWriter(h.buf), read: read, now: h.clock.Now}
	if _, refused := other.call(ToolOwnerPrompt, json.RawMessage(`{"entry": "`+id+`"}`)); !refused {
		t.Error("another session read the answer")
	}
	// A no runs nothing.
	text, _ = srv.call(ToolOwnerPrompt, json.RawMessage(`{"text": "list ~/Desktop", "why": "x"}`))
	id2 := decodeReply(t, text)["proposed"].(string)
	if err := h.answer(id2, false); err != nil {
		t.Fatal(err)
	}
	h.ticks(2, time.Minute)
	text, _ = srv.call(ToolOwnerPrompt, json.RawMessage(`{"entry": "`+id2+`"}`))
	if len(asked) != 1 || decodeReply(t, text)["state"] != "declined" {
		t.Errorf("after a no: asked %v, %s", asked, text)
	}
	bare := DefaultConfig()
	bare.Hosts = map[string]HostConfig{"laptop": {Owner: true}}
	srv = &MCPServer{cfg: &bare, name: "w1", log: NewLogWriter(h.buf), read: read, now: h.clock.Now}
	if contains(srv.tools(), ToolOwnerPrompt) {
		t.Error("offered to a session with no ops console")
	}
}

// Only one host may be the owner's machine.
func TestOwnerHostOne(t *testing.T) {
	c := DefaultConfig()
	c.Hosts = map[string]HostConfig{"a": {Owner: true}, "b": {Owner: true}}
	var errs []error
	c.checkOwnerHost(&errs)
	if len(errs) != 1 || c.ownerHost() != "" {
		t.Errorf("two owners: %v", errs)
	}
}
