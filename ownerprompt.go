package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// owner_machine_prompt runs a prompt on the owner's own machine: the host
// marked owner in hosts (the laptop, for now), through the hub, as agentd
// prompt does. There, Claude Code runs with its permission checks skipped
// (node.prompt), so it can read anything on that machine: its Downloads,
// its files, what it is logged into.
//
// Who may run one is the owner's choice: an agent that acts on the owner's
// messages alone (a console thread's agent, the ops agent, an ops chat)
// runs it directly and gets the answer. A working session, which reads
// issues and requests others write, only proposes it on the ops console:
// the owner is shown the exact prompt and it runs on the owner's yes;
// the session reads the answer by calling again with the entry.

// ToolOwnerPrompt is the tool.
const ToolOwnerPrompt = "owner_machine_prompt"

// OpsPrompt runs a prompt on the owner's machine for a working session,
// once the owner said yes.
const OpsPrompt = "prompt"

const (
	// ownerPromptMax bounds a prompt's text.
	ownerPromptMax = 8000
	// ownerPromptWait is how long a prompt runs when the caller gives no
	// timeout; DefaultPromptTimeout is the most it may.
	ownerPromptWait = 10 * time.Minute
	// ownerPromptAnswer bounds the answer an approved prompt's outcome
	// keeps; the node sends at most the last 64 KB.
	ownerPromptAnswer = 16000
)

// ownerHost is the host marked owner, or "".
func (c *Config) ownerHost() string {
	var owners []string
	for name, h := range c.Hosts {
		if h.Owner {
			owners = append(owners, name)
		}
	}
	if len(owners) != 1 {
		return ""
	}
	return owners[0]
}

// checkOwnerHost refuses more than one host marked owner.
func (c *Config) checkOwnerHost(errs *[]error) {
	var owners []string
	for name, h := range c.Hosts {
		if h.Owner {
			owners = append(owners, name)
		}
	}
	sort.Strings(owners)
	if len(owners) > 1 {
		*errs = append(*errs, fmt.Errorf("hosts: only one host is the owner's machine, and %s are marked owner", strings.Join(owners, ", ")))
	}
}

// ownerPromptDirect says whether srv's agent runs a prompt directly: it
// acts on the owner's messages alone.
func (srv *MCPServer) ownerPromptDirect() bool {
	return srv.sess.Role == RoleOps || srv.sess.Role == RoleQuery
}

// ownerPromptOffered says whether srv offers owner_machine_prompt: when a
// host is the owner's machine, never to a session of a public repository,
// and to a working session only with an ops console to ask the owner on.
func (srv *MCPServer) ownerPromptOffered() bool {
	if srv.cfg.ownerHost() == "" || srv.cfg.Repositories[srv.sess.Repository].Public {
		return false
	}
	if srv.ownerPromptDirect() {
		return true
	}
	return srv.cfg.opsConsole() != "" && contains(toolsFor(srv.sess.Role), ToolRaiseDecision) && srv.sess.Role != RoleJudge
}

// ownerPromptAllowed is owner_machine_prompt among a headless agent's
// allowed tools, as its server's name, when a host is the owner's machine
// and repo ("" for the ops agent) is not public.
func ownerPromptAllowed(cfg *Config, repo string) []string {
	if cfg.ownerHost() == "" || cfg.Repositories[repo].Public {
		return nil
	}
	return []string{ToolOwnerPrompt}
}

// withOwnerPrompt is a console thread agent's --allowedTools, with
// owner_machine_prompt when it is offered.
func withOwnerPrompt(cfg *Config, repo, allowed string) string {
	for _, t := range ownerPromptAllowed(cfg, repo) {
		allowed += ",mcp__agentd__" + t
	}
	return allowed
}

func ownerPromptToolList(cfg *Config, direct bool) []MCPTool {
	host := cfg.ownerHost()
	desc := "Run a prompt with Claude Code on the owner's own machine (" + host + "), with its permission checks skipped, and get its answer: " +
		"for what only that machine has, such as finding a file in its Downloads, reading a document there, or using a program or login it has. " +
		"Write the prompt as a complete task for an agent that knows nothing of this conversation. " +
		"The answer is the owner's private data and for you alone: never put it, or anything from it, in an issue, request, commit, comment or any other text you publish."
	props := `"text":{"type":"string","description":"the prompt"},` +
		`"dir":{"type":"string","description":"directory on that machine it runs in; ~ is its home, the default"},` +
		`"timeout":{"type":"string","description":"how long it may run, such as 5m (default 10m, at most 30m)"},` +
		`"why":{"type":"string","description":"why, in a sentence"}`
	required := `,"required":["text"]`
	if direct {
		desc += " It runs as soon as you call, and the call returns when it ends."
	} else {
		desc += " It only proposes: the owner is shown the exact prompt on the ops console and it runs on the owner's yes alone, which may take hours. " +
			"Give text and why to propose it. The reply names the entry (o:ID); call again with entry alone to read where it stands and, once it ran, its answer. " +
			"Do not wait in a loop: carry on with other work and check later."
		props += `,"entry":{"type":"string","description":"an entry this tool proposed (o:ID), to read where it stands and its answer"}`
		required = ""
	}
	schema := `{"type":"object","properties":{` + props + `}` + required + `,"additionalProperties":false}`
	return []MCPTool{{Name: ToolOwnerPrompt, Description: desc, InputSchema: json.RawMessage(schema)}}
}

// ownerPromptArgs are the tool's arguments.
type ownerPromptArgs struct {
	Text    string `json:"text"`
	Dir     string `json:"dir"`
	Timeout string `json:"timeout"`
	Why     string `json:"why"`
	Entry   string `json:"entry"`
}

// checkOwnerPrompt checks a prompt's text and timeout.
func checkOwnerPrompt(text, timeout string) (time.Duration, error) {
	if strings.TrimSpace(text) == "" {
		return 0, errors.New("text is empty: give the prompt to run")
	}
	if len(text) > ownerPromptMax {
		return 0, fmt.Errorf("the prompt is %d bytes, over the %d allowed", len(text), ownerPromptMax)
	}
	if timeout == "" {
		return ownerPromptWait, nil
	}
	d, err := time.ParseDuration(timeout)
	if err != nil || d < time.Second || d > DefaultPromptTimeout {
		return 0, fmt.Errorf("timeout %q is not a duration from 1s to %s", cutUTF8(timeout, 40), DefaultPromptTimeout)
	}
	return d, nil
}

// requestPrompt asks the hub on socket to run prompt e on host, and
// waits for its end.
func requestPrompt(socket, host string, e Errand) (ErrandDone, error) {
	body, _ := json.Marshal(map[string]any{"host": host, "text": e.Text, "dir": e.Dir, "model": e.Model, "timeout_sec": e.TimeoutSec})
	client := localClient(socket)
	resp, err := client.Post("http://hub"+localPromptPath, "application/json", bytes.NewReader(body))
	b, err := localAnswer(resp, err, socket)
	if err != nil {
		return ErrandDone{}, err
	}
	var d ErrandDone
	if err := json.Unmarshal(b, &d); err != nil {
		return d, fmt.Errorf("hub: answer is not JSON: %w", err)
	}
	return d, nil
}

// promptRequester is how a prompt is asked of the hub: requestPrompt,
// unless a test sets it.
var promptRequester = requestPrompt

// ownerPromptCall answers owner_machine_prompt.
func (srv *MCPServer) ownerPromptCall(args json.RawMessage) (string, bool) {
	refuse := func(err error) (string, bool) {
		return compact(map[string]any{"refused": srv.withheld(cutUTF8(err.Error(), 2000))}), true
	}
	if !srv.ownerPromptOffered() {
		switch {
		case srv.cfg.ownerHost() == "":
			return refuse(errors.New("no host is marked the owner's machine (hosts.NAME.owner), so there is nowhere to run it"))
		case srv.cfg.Repositories[srv.sess.Repository].Public:
			return refuse(errors.New("owner_machine_prompt is not offered to a session of a public repository: " + srv.sess.Repository))
		}
		return refuse(errors.New("this agentd has no ops console to ask the owner on; ask the owner with raise_decision instead"))
	}
	var a ownerPromptArgs
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	if p := srv.decodeArgs(args, &a); p != nil {
		return compact(map[string]any{"refused": p[0].reply()}), true
	}
	host := srv.cfg.ownerHost()
	if srv.ownerPromptDirect() {
		if a.Entry != "" {
			return refuse(errors.New("entry is for a working session's proposal; you run the prompt directly"))
		}
		wait, err := checkOwnerPrompt(a.Text, a.Timeout)
		if err != nil {
			return refuse(err)
		}
		d, err := promptRequester(hubSocket(srv.cfg), host, Errand{Text: a.Text, Dir: a.Dir, TimeoutSec: int64(wait / time.Second)})
		if err != nil {
			return refuse(err)
		}
		if !d.OK {
			return refuse(fmt.Errorf("the prompt on %s failed: %s", host, d.Error))
		}
		return compact(map[string]any{"host": host, "exit": d.Exit, "answer": srv.withheld(d.Output)}), d.Exit != 0
	}
	if a.Entry != "" {
		return srv.ownerPromptEntry(a.Entry)
	}
	if strings.TrimSpace(a.Why) == "" {
		return refuse(errors.New("why is empty: say why the owner should run this prompt"))
	}
	wait, err := checkOwnerPrompt(a.Text, a.Timeout)
	if err != nil {
		return refuse(err)
	}
	c := proposePrompt(OpsChange{Op: OpsPrompt, Why: oneLine(a.Why, opsWhyMax), By: srv.name}, host, a.Text, a.Dir, wait)
	c.Summary = fmt.Sprintf("%s asks: %s", srv.name, c.Summary)
	return srv.recordOps(c)
}

// proposePrompt is a prompt on host as the owner will be shown it.
func proposePrompt(c OpsChange, host, text, dir string, wait time.Duration) OpsChange {
	c.Supervisor = ""
	c.Host, c.Prompt, c.Dir, c.TimeoutSec = host, text, dir, int64(wait/time.Second)
	where := "its home directory"
	if dir != "" {
		where = dir
	}
	c.Summary = fmt.Sprintf("Run this prompt with Claude Code on %s, its permission checks skipped, in %s, for up to %s, and give the session its answer: %s",
		host, where, wait, strconv.Quote(text))
	return c
}

// ownerPromptEntry is where a session's proposed prompt stands, and its
// answer once it ran.
func (srv *MCPServer) ownerPromptEntry(entry string) (string, bool) {
	refuse := func(err error) (string, bool) {
		return compact(map[string]any{"refused": srv.withheld(cutUTF8(err.Error(), 2000))}), true
	}
	events, err := srv.load()
	if err != nil {
		return refuse(err)
	}
	id := strings.TrimPrefix(entry, entryOps)
	r := NewLogState(srv.cfg, ModeLive).Fold(events).Ops[id]
	if r == nil || r.Op != OpsPrompt || r.By != srv.name {
		return refuse(fmt.Errorf("%s is not a prompt this session proposed", cutUTF8(entry, 60)))
	}
	out := map[string]any{"entry": entryOps + id}
	switch {
	case r.Answer == "no":
		out["state"], out["note"] = "declined", "the owner answered no; it did not run"
	case !r.Ended.IsZero() && r.Failed:
		out["state"], out["error"] = "failed", r.Outcome
	case !r.Ended.IsZero():
		out["state"], out["answer"] = "done", r.Outcome
	case !r.Started.IsZero():
		out["state"], out["note"] = "running", "the owner said yes and it is running; check again later"
	default:
		out["state"], out["note"] = "waiting", "it waits on the owner's yes; check again later"
	}
	return compact(out), false
}

// executePrompt runs the prompt the owner said yes to and keeps its
// answer as the outcome.
func (o *opsEnv) executePrompt(r OpsRecord) (string, bool, error) {
	if _, ok := o.cfg.Hosts[r.Host]; !ok {
		return "", false, fmt.Errorf("%q is not a host any more", r.Host)
	}
	ask := o.prompt
	if ask == nil {
		ask = promptRequester
	}
	d, err := ask(hubSocket(o.cfg), r.Host, Errand{Text: r.Prompt, Dir: r.Dir, TimeoutSec: r.TimeoutSec})
	if err != nil {
		return "", false, err
	}
	if !d.OK {
		return "", false, fmt.Errorf("the prompt on %s failed: %s", r.Host, d.Error)
	}
	if d.Exit != 0 {
		return "", false, fmt.Errorf("the prompt on %s exited %d: %s", r.Host, d.Exit, tailUTF8(d.Output, ownerPromptAnswer))
	}
	return tailUTF8(d.Output, ownerPromptAnswer), false, nil
}

// tailUTF8 is the last max bytes of s, cut at a rune.
func tailUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[len(s)-max:]
	for len(s) > 0 && s[0]&0xC0 == 0x80 {
		s = s[1:]
	}
	return "…" + s
}
