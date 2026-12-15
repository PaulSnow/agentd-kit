package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// servicesConfig is a config with owner services on, a personal account
// and the jobs on a shared one, as a caller's own login would be.
func servicesConfig(t *testing.T) *Config {
	t.Helper()
	cfg := calendarConfig(t)
	cfg.Jobs.Calendar = CalendarConfig{}
	cfg.Jobs.Services = ServicesConfig{Enabled: true, Connectors: map[string]ServiceConnector{
		"wiki": {Prefix: "mcp__claude_ai_wiki__", Read: []string{"search", "read_page"}, Write: []string{"add_comment"}},
	}}
	return cfg
}

const goodServices = `{"text":"Two unread: the bank's statement (thread 18c2) and a note from Ann.","answered":true}`

func servicesEvents(t *testing.T, buf *bytes.Buffer) []*ServicesPayload {
	t.Helper()
	events, torn, err := ReadEvents(bytes.NewReader(buf.Bytes()))
	if err != nil || torn != 0 {
		t.Fatal(torn, err)
	}
	var out []*ServicesPayload
	for _, e := range events {
		if e.Kind == KindQuery {
			t.Fatalf("a services run logged a query event: %+v", e.Query)
		}
		if e.Services != nil {
			out = append(out, e.Services)
		}
	}
	return out
}

// A read runs under the personal login whatever the jobs' account, with
// Sonnet, only ToolSearch and CronList of the built-in tools, without
// strict MCP, every connector read tool allowed and every write tool
// denied; the prompt goes on standard input as data, and the log holds
// neither it nor the answer.
func TestServicesReadIsReadOnlyUnderThePersonalLogin(t *testing.T) {
	dir := fakeClaude(t)
	claudeAnswers(t, dir, 0, claudeResult(goodServices))
	t.Setenv("CLAUDE_CONFIG_DIR", "/home/owner/.claude-acme")
	cfg := servicesConfig(t)
	log, buf := calendarLog(t)
	r, err := Services(context.Background(), cfg, log, calendarNow, "thread:i1", "any unread mail from Ann Quill", nil)
	if err != nil || !r.Answered || !strings.Contains(r.Text, "bank") {
		t.Fatalf("reply = %+v, %v", r, err)
	}
	args := strings.Split(strings.TrimSuffix(readFake(t, dir, "args.1"), "\n"), "\n")
	if m, _ := argAfter(args, "--model"); m != "sonnet" {
		t.Errorf("model %q", m)
	}
	if tools, _ := argAfter(args, "--tools"); tools != "ToolSearch,CronList" {
		t.Errorf("--tools %q", tools)
	}
	if contains(args, "--strict-mcp-config") || contains(args, "--dangerously-skip-permissions") {
		t.Errorf("args %v", args)
	}
	allow, _ := argAfter(args, "--allowedTools")
	if allow != strings.Join(append(servicesTools(servicesOf(cfg), false), freeTools...), ",") {
		t.Errorf("--allowedTools %q, want the read tools and the drafts alone", allow)
	}
	for _, s := range servicesOf(cfg) {
		if !strings.Contains(allow, s.prefix) {
			t.Errorf("no read tool of %s allowed", s.name)
		}
	}
	if !contains(strings.Split(allow, ","), "mcp__claude_ai_wiki__read_page") {
		t.Errorf("the configured connector's read tools are not allowed: %q", allow)
	}
	deny, _ := argAfter(args, "--disallowedTools")
	for _, w := range servicesTools(servicesOf(cfg), true) {
		if !contains(strings.Split(deny, ","), w) {
			t.Errorf("--disallowedTools lacks %s", w)
		}
		if contains(strings.Split(allow, ","), w) {
			t.Errorf("%s is allowed in a read", w)
		}
	}
	env := readFake(t, dir, "env.1")
	if !strings.Contains(env, "CLAUDE_CONFIG_DIR=/home/owner/.claude\n") || !strings.Contains(env, "/agentd-services-") {
		t.Errorf("not under the personal login in a directory of its own:\n%s", env)
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(readFake(t, dir, "in.1")), &in); err != nil || in["prompt"] != "any unread mail from Ann Quill" || in["writes"] != nil {
		t.Errorf("input %v, %v", in, err)
	}
	if strings.Contains(strings.Join(args, "\n"), "Ann Quill") {
		t.Error("the prompt was passed in the arguments")
	}
	if !strings.Contains(strings.Join(args, "\n"), "Never send, reply, forward or share anything") {
		t.Error("a read did not get the read system prompt")
	}
	if ev := servicesEvents(t, buf); len(ev) != 1 || ev[0].Caller != "thread:i1" || ev[0].Account != "personal" || ev[0].Write || ev[0].Outcome != CalendarOK {
		t.Fatalf("events %+v", ev)
	}
	if strings.Contains(buf.String(), "bank") || strings.Contains(buf.String(), "Ann Quill") {
		t.Errorf("the log holds the prompt or answer:\n%s", buf.String())
	}
}

// A write run allows the read tools and only the write tools it names;
// every other write tool stays denied.
func TestServicesWriteAllowsOnlyItsWrites(t *testing.T) {
	dir := fakeClaude(t)
	claudeAnswers(t, dir, 0, claudeResult(`{"text":"Sent the reply, message 19a.","answered":true}`))
	cfg := servicesConfig(t)
	log, buf := calendarLog(t)
	if _, err := Services(context.Background(), cfg, log, calendarNow, "cli", "trash thread 18c2", []string{"Gmail.trash_thread", "gmail.trash_thread"}); err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(readFake(t, dir, "args.1"), "\n"), "\n")
	allow, _ := argAfter(args, "--allowedTools")
	deny, _ := argAfter(args, "--disallowedTools")
	if !contains(strings.Split(allow, ","), "mcp__claude_ai_Gmail__trash_thread") || contains(strings.Split(deny, ","), "mcp__claude_ai_Gmail__trash_thread") {
		t.Errorf("the named write is not allowed: allow %q", allow)
	}
	for _, w := range servicesTools(servicesOf(cfg), true) {
		if w != "mcp__claude_ai_Gmail__trash_thread" && (!contains(strings.Split(deny, ","), w) || contains(strings.Split(allow, ","), w)) {
			t.Errorf("%s is not denied", w)
		}
	}
	var in map[string]any
	if err := json.Unmarshal([]byte(readFake(t, dir, "in.1")), &in); err != nil || len(in["writes"].([]any)) != 1 || in["writes"].([]any)[0] != "gmail.trash_thread" {
		t.Errorf("input %v, %v", in, err)
	}
	if ev := servicesEvents(t, buf); len(ev) != 1 || !ev[0].Write {
		t.Errorf("events %+v", ev)
	}
}

// Nothing runs while services are off, their account is missing or
// shared, the prompt is empty or a write tool is unknown; a matching
// answer is given whole.
func TestServicesRefusesAndWithholds(t *testing.T) {
	dir := fakeClaude(t)
	claudeAnswers(t, dir, 0, claudeResult(goodServices))
	for name, set := range map[string]func(cfg *Config) ([]string, string){
		"off":     func(cfg *Config) ([]string, string) { cfg.Jobs.Services.Enabled = false; return nil, "x" },
		"missing": func(cfg *Config) ([]string, string) { cfg.Jobs.Services.Account = "nobody"; return nil, "x" },
		"shared":  func(cfg *Config) ([]string, string) { cfg.Jobs.Services.Account = "acme"; return nil, "x" },
		"empty":   func(cfg *Config) ([]string, string) { return nil, " " },
		"unknown": func(cfg *Config) ([]string, string) { return []string{"gmail.delete_everything"}, "x" },
		"read":    func(cfg *Config) ([]string, string) { return []string{"gmail.get_thread"}, "x" },
	} {
		cfg := servicesConfig(t)
		keys, prompt := set(cfg)
		log, buf := calendarLog(t)
		if _, err := Services(context.Background(), cfg, log, calendarNow, "cli", prompt, keys); err == nil {
			t.Errorf("%s: ran", name)
		}
		if ev := servicesEvents(t, buf); len(ev) != 1 || ev[0].Outcome != CalendarRefused {
			t.Errorf("%s: events %+v", name, ev)
		}
	}
	if n := claudeCalls(t, dir); n != 0 {
		t.Errorf("claude called %d times", n)
	}
	// The answer is the owner's own and is not screened, whatever the
	// confidential patterns.
	cfg := servicesConfig(t)
	cfg.ConfidentialPatterns = []string{`(?i)bank`, `18c2`}
	log, buf := calendarLog(t)
	r, err := Services(context.Background(), cfg, log, calendarNow, "cli", "mail?", nil)
	if err != nil || r.Text != "Two unread: the bank's statement (thread 18c2) and a note from Ann." || !r.Answered {
		t.Errorf("reply %+v, %v", r, err)
	}
	if ev := servicesEvents(t, buf); len(ev) != 1 || ev[0].Outcome != CalendarOK {
		t.Errorf("events %+v", ev)
	}
	errs := servicesConfig(t)
	errs.Jobs.Services.Account = "acme"
	if got := errs.checkServices(); len(got) != 1 {
		t.Errorf("a shared account passed: %v", got)
	}
}

// The tool is offered to the agents that act on the owner's messages
// alone, never to a working session or for a public repository.
func TestServicesOffered(t *testing.T) {
	cfg := servicesConfig(t)
	for _, c := range []struct {
		sess Session
		want bool
	}{
		{Session{Role: RoleOps}, true},
		{Session{Repository: "widgets", Role: RoleQuery}, true},
		{Session{Repository: "site", Role: RoleQuery}, false},
		{Session{Repository: "widgets"}, false},
	} {
		srv := &MCPServer{cfg: cfg, sess: c.sess}
		if contains(srv.tools(), ToolServices) != c.want {
			t.Errorf("%+v: offered %v", c.sess, !c.want)
		}
	}
	if !strings.Contains(withServices(cfg, "widgets", "x"), ToolServices) || withServices(cfg, "site", "x") != "x" {
		t.Error("console thread allowed tools")
	}
	if !strings.Contains(opsAllowed(cfg, "/clone"), "mcp__agentd__"+ToolServices) {
		t.Error("ops agent not allowed it")
	}
	cfg.Jobs.Services.Enabled = false
	if contains((&MCPServer{cfg: cfg, sess: Session{Role: RoleOps}}).tools(), ToolServices) || len(servicesAllowed(cfg)) != 0 {
		t.Error("offered while off")
	}
	work := &MCPServer{cfg: servicesConfig(t), sess: Session{Repository: "widgets"}}
	if _, refused := work.call(ToolServices, json.RawMessage(`{"prompt": "x"}`)); !refused {
		t.Error("a working session ran it")
	}
}

// The ops agent reads directly; a change is only proposed, runs on the
// owner's yes with its writes, and its proposer reads the answer.
func TestServicesChangeNeedsTheOwnersYes(t *testing.T) {
	h := newOpsH(t)
	h.cfg.Accounts = map[string]Account{"personal": {ConfigDir: "/home/owner/.claude"}}
	h.cfg.Jobs.Services = ServicesConfig{Enabled: true}
	type run struct {
		prompt string
		keys   []string
	}
	var runs []run
	old := servicesRunner
	servicesRunner = func(_ context.Context, cfg *Config, _ time.Time, prompt string, keys []string) (*ServicesReply, time.Duration, string, error) {
		runs = append(runs, run{prompt, keys})
		return &ServicesReply{Text: "sent, message 19a", Answered: true}, time.Second, CalendarOK, nil
	}
	t.Cleanup(func() { servicesRunner = old })

	for _, w := range []string{"gmail.send_message", "gmail.reply", "gmail.forward", "drive.share_file"} {
		if out, refused := h.call(ToolServices, `{"prompt": "x", "writes": ["`+w+`"], "why": "y"}`); !refused || !strings.Contains(out["refused"].(string), "never") {
			t.Errorf("%s was not refused as a send: %v", w, out)
		}
	}
	if out, refused := h.call(ToolServices, `{"prompt": "trash 18c2", "writes": ["gmail.trash_thread"]}`); !refused {
		t.Errorf("a change without why ran: %v", out)
	}
	if out, refused := h.call(ToolServices, `{"prompt": "x", "writes": ["gmail.nope"], "why": "y"}`); !refused {
		t.Errorf("an unknown write was proposed: %v", out)
	}
	id := h.propose(ToolServices, `{"prompt": "trash thread 18c2, the bank's old statement", "writes": ["gmail.trash_thread"], "why": "the owner asked to answer Ann"}`)
	r := h.record(id)
	if r.Op != OpsServices || r.By != "thread:i1" || strings.Join(r.Writes, ",") != "gmail.trash_thread" || !strings.Contains(r.Summary, "gmail.trash_thread") ||
		!strings.Contains(r.Summary, "old statement") || !r.open() {
		t.Errorf("proposed %+v", r)
	}
	if again := h.propose(ToolServices, `{"prompt": "trash thread 18c2, the bank's old statement", "writes": ["gmail.trash_thread"], "why": "again"}`); again != id {
		t.Errorf("the same change was proposed twice: %s, %s", id, again)
	}
	h.ticks(3, time.Minute)
	if out, _ := h.call(ToolServices, `{"entry": "`+id+`"}`); len(runs) != 0 || out["state"] != "waiting" {
		t.Fatalf("ran before the yes: %v %v", runs, out)
	}
	if err := h.answer(id, true); err != nil {
		t.Fatal(err)
	}
	h.ticks(2, time.Minute)
	if len(runs) != 1 || runs[0].prompt != "trash thread 18c2, the bank's old statement" || strings.Join(runs[0].keys, ",") != "gmail.trash_thread" {
		t.Fatalf("runs %+v", runs)
	}
	if out, _ := h.call(ToolServices, `{"entry": "`+id+`"}`); out["state"] != "done" || out["answer"] != "sent, message 19a" {
		t.Errorf("entry %v", out)
	}
	read := func() ([]Event, error) { return h.events(), nil }
	other, err := NewOpsServer(h.cfg, "thread:i2", NewLogWriter(h.buf), read, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, refused := other.call(ToolServices, json.RawMessage(`{"entry": "`+id+`"}`)); !refused {
		t.Error("another agent read the answer")
	}
}

// An approved change that did nothing fails, with the job's words.
func TestExecuteServicesUnanswered(t *testing.T) {
	old := servicesRunner
	servicesRunner = func(context.Context, *Config, time.Time, string, []string) (*ServicesReply, time.Duration, string, error) {
		return &ServicesReply{Text: "no thread 18c2"}, 0, CalendarOK, nil
	}
	t.Cleanup(func() { servicesRunner = old })
	cfg := servicesConfig(t)
	o := &opsEnv{cfg: cfg, now: time.Now}
	if _, _, err := o.executeServices(context.Background(), OpsRecord{OpsChange: OpsChange{Op: OpsServices, Prompt: "x", Writes: []string{"gmail.trash_thread"}}}); err == nil || !strings.Contains(err.Error(), "no thread 18c2") {
		t.Errorf("err %v", err)
	}
	if _, _, err := o.executeServices(context.Background(), OpsRecord{OpsChange: OpsChange{Op: OpsServices, Prompt: "x"}}); err == nil {
		t.Error("a change with no write ran")
	}
}

// The read and write lists never share a tool, every write key reads
// back, and a configured connector is checked.
func TestServicesToolLists(t *testing.T) {
	cfg := servicesConfig(t)
	for _, s := range servicesOf(cfg) {
		for _, w := range s.write {
			if contains(s.read, w) {
				t.Errorf("%s.%s is both read and write", s.name, w)
			}
		}
	}
	svcs := servicesOf(cfg)
	keys, full, err := checkWrites(svcs, writeKeys(svcs))
	if err != nil || len(keys) != len(full) || len(full) != len(servicesTools(svcs, true)) || !contains(keys, "wiki.add_comment") {
		t.Errorf("%d keys, %d full, %v", len(keys), len(full), err)
	}
	if errs := cfg.checkServices(); len(errs) != 0 {
		t.Errorf("a good connector was refused: %v", errs)
	}
	for name, c := range map[string]ServiceConnector{
		"gmail": {Prefix: "mcp__x__", Read: []string{"a"}},
		"Wiki":  {Prefix: "mcp__x__", Read: []string{"a"}},
		"docs":  {Prefix: "claude_ai_docs", Read: []string{"a"}},
		"mail2": {Prefix: "mcp__claude_ai_Gmail__", Read: []string{"a"}},
		"empty": {Prefix: "mcp__x__"},
		"both":  {Prefix: "mcp__x__", Read: []string{"a"}, Write: []string{"a"}},
		"bad":   {Prefix: "mcp__x__", Read: []string{"a,b"}},
	} {
		bad := servicesConfig(t)
		bad.Jobs.Services.Connectors = map[string]ServiceConnector{name: c}
		if errs := bad.checkServices(); len(errs) != 1 {
			t.Errorf("%s: %v", name, errs)
		}
	}
}

// agentd never sends: the send tools are denied in every run, even one
// the owner approved, and named as writes they are refused. A draft
// needs no yes: every run may create or update one.
func TestServicesNeverSendsAndDraftsFreely(t *testing.T) {
	dir := fakeClaude(t)
	claudeAnswers(t, dir, 0, claudeResult(`{"text":"Draft r1 created in thread 18c2; not sent.","answered":true}`))
	cfg := servicesConfig(t)
	for _, w := range []string{"gmail.send_message", "gmail.reply", "gmail.forward", "drive.share_file"} {
		if _, _, err := checkWrites(servicesOf(cfg), []string{w}); err == nil || !strings.Contains(err.Error(), "never") {
			t.Errorf("%s: %v", w, err)
		}
		if contains(writeKeys(servicesOf(cfg)), w) {
			t.Errorf("%s is offered as a write", w)
		}
	}
	keys, full, err := checkWrites(servicesOf(cfg), []string{"gmail.create_draft", "gmail.update_draft"})
	if err != nil || len(keys)+len(full) != 0 {
		t.Errorf("drafts named as writes: %v %v %v", keys, full, err)
	}
	log, buf := calendarLog(t)
	for _, keys := range [][]string{nil, {"gmail.trash_thread"}} {
		if _, err := Services(context.Background(), cfg, log, calendarNow, "cli", "draft a reply to 18c2", keys); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 2; n++ {
		args := strings.Split(strings.TrimSuffix(readFake(t, dir, fmt.Sprintf("args.%d", n)), "\n"), "\n")
		allow, _ := argAfter(args, "--allowedTools")
		deny, _ := argAfter(args, "--disallowedTools")
		for _, d := range freeTools {
			if !contains(strings.Split(allow, ","), d) {
				t.Errorf("run %d: %s not allowed", n, d)
			}
		}
		for _, w := range neverTools {
			if contains(strings.Split(allow, ","), w) || !contains(strings.Split(deny, ","), w) {
				t.Errorf("run %d: %s is not denied", n, w)
			}
		}
	}
	if ev := servicesEvents(t, buf); len(ev) != 2 || ev[0].Write || !ev[1].Write {
		t.Errorf("events %+v", ev)
	}
}

// Without --config, agentd services reads the default config when it has
// the services on, else the one config beside it that does.
func TestServicesConfigPath(t *testing.T) {
	dir := t.TempDir()
	def := filepath.Join(dir, "agentd.json")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	on := `{"event_log": "x.jsonl", "accounts": {"personal": {"config_dir": "/home/owner/.claude"}}, "jobs": {"services": {"enabled": true}}}`
	write("agentd.json", `{"event_log": "a.jsonl"}`)
	write("live.json", on)
	write("other.json", `{"event_log": "b.jsonl"}`)
	if got := servicesConfigPath(def); got != filepath.Join(dir, "live.json") {
		t.Errorf("got %s", got)
	}
	write("second.json", on)
	if got := servicesConfigPath(def); got != def {
		t.Errorf("two configs with services on: got %s", got)
	}
	write("agentd.json", on)
	if got := servicesConfigPath(def); got != def {
		t.Errorf("default has them on: got %s", got)
	}
	for args, want := range map[string]bool{"--config x p": true, "-config=x p": true, "--json p": false, "p --config x": false, "-write gmail.trash_thread p": false} {
		if hasFlag(strings.Fields(args), "config") != want {
			t.Errorf("%q: %v", args, !want)
		}
	}
}
