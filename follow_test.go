package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// followHarness is usageHarness with one work session placed on a, since
// b, whose week resets first, was full at its start, and launched there:
// the harness, the session's name and its first transcript.
func followHarness(t *testing.T) (*harness, *fakeUsageAPI, string, string) {
	t.Helper()
	h, f := usageHarness(t)
	f.set(tokenB, 20, 99)
	h.ticks(1, time.Minute) // the readings
	name := h.startSession("fix/spin", KindWork, 7)
	h.ticks(3, time.Minute) // placed, provisioned, launched
	if acct := h.sup.st.Runtime[name].Account; acct != "a" {
		t.Fatalf("placed on %q, want a", acct)
	}
	_, act := h.launchOf(name)
	if act == nil || act.Account != "a" || act.Transcript == "" {
		t.Fatalf("launch %+v", act)
	}
	return h, f, name, act.Transcript
}

// moves are the place events that moved name.
func (h *harness) moves(name string) []RuntimePayload {
	var out []RuntimePayload
	for _, e := range h.events() {
		if e.Session == name && e.Kind == KindSession && e.Runtime.Action == SessionPlace && e.Runtime.From != "" {
			out = append(out, *e.Runtime)
		}
	}
	return out
}

// idleTurn has name end a turn at its prompt, in the transcript id of the
// account it is on.
func (h *harness) idleTurn(name, id, status string) {
	h.t.Helper()
	h.status(name, status)
	h.alive(name, idleScreen)
	sess := withRuntime(h.cfg, h.sup.st.Runtime).Sessions[name]
	at := h.clock.Now()
	appendFile(h.t, filepath.Join(TranscriptDir(transcriptRootOf(h.cfg, sess), sess.Cwd), id+".jsonl"),
		promptLine("u"+id, "Fix the spin test.", at)+summaryLine("s"+id, "m"+id, "Done for now.", at, 20000))
}

// A placed work session restarted after its account is full is placed
// again on the account placement picks, before it is launched, and its
// repository's console is told once (#117).
func TestRestartFollowsPlacement(t *testing.T) {
	h, f, name, _ := followHarness(t)
	f.set(tokenB, 20, 30)
	f.set(tokenA, 20, 99)
	h.ticks(16, time.Minute) // read again: a is full, b has room
	if n := len(h.moves(name)); n != 0 {
		t.Fatalf("moved while it ran with nothing to restart: %d", n)
	}
	h.tmux.alive[name] = false // gone: restarted
	h.ticks(5, time.Minute)
	moves := h.moves(name)
	if len(moves) != 1 || moves[0].From != "a" || moves[0].Account != "b" || !strings.Contains(moves[0].Why, "a has no room") {
		t.Fatalf("moves %+v", moves)
	}
	_, act := h.launchOf(name)
	if act.Action != ActRestart || act.Account != "b" {
		t.Fatalf("relaunched %+v", act)
	}
	if acct := projected(h.cfg, h.events()).Sessions[name].Account; acct != "b" {
		t.Fatalf("session account %q", acct)
	}
	if m := h.messages(name + " moved from a to b"); len(m) != 1 || !strings.Contains(m[0], "a has no room (5h 20%") {
		t.Fatalf("console %q", m)
	}
	for _, e := range h.events() {
		if e.Kind == KindMessage && strings.Contains(e.Message.Text, "moved from") && (e.Message.Console != h.cfg.RepositoryConsole("widgets") || e.Message.Kind != "info") {
			t.Fatalf("message %+v", e.Message)
		}
	}
	// The replay agrees, and a shadow run moves nothing.
	h.restart(true)
	h.tmux.alive[name] = false
	h.ticks(5, time.Minute)
	if n := len(h.moves(name)); n != 1 {
		t.Fatalf("%d moves after a shadow run", n)
	}
	if acct := NewLogState(h.cfg, ModeShadow).Fold(h.events()).Runtime[name].Account; acct != "b" {
		t.Fatalf("the shadow reads %q", acct)
	}
}

// A placed work session idle on the wrong account moves without waiting
// for a restart: when the account whose week resets first has room again,
// it is relaunched there with a fresh context, saying why; never while it
// works, and not again within the hour (#117).
func TestIdleSessionFollowsTheReset(t *testing.T) {
	h, f, name, id := followHarness(t)
	f.set(tokenB, 20, 30)
	// At work, its screen moving: not moved.
	for i := 0; i < 16; i++ {
		h.alive(name, "⏺ Working "+strings.Repeat(".", i))
		h.ticks(1, time.Minute)
	}
	if n := len(h.moves(name)); n != 0 {
		t.Fatalf("moved while at work: %d", n)
	}
	h.idleTurn(name, id, workLeft)
	h.ticks(2, time.Minute)
	moves := h.moves(name)
	if len(moves) != 1 || moves[0].From != "a" || moves[0].Account != "b" {
		t.Fatalf("moves %+v", moves)
	}
	rots := h.rotations(name)
	if len(rots) != 1 || rots[0].Account != "b" || !strings.Contains(rots[0].Command, "CLAUDE_CONFIG_DIR=") || strings.Contains(rots[0].Command, "a.token") {
		t.Fatalf("rotations %+v", rots)
	}
	if fs := h.replacedFacts(name); fs.Why != "account" || fs.Instruction != "Fix the spin test." {
		t.Fatalf("facts %+v", fs)
	}
	want := name + " moved from a to b: b's week resets first (2026-10-27 17:00Z)."
	if m := h.messages(" moved from "); len(m) != 1 || m[0] != want {
		t.Fatalf("console %q, want %q", m, want)
	}
	// a resets first now and has room: not moved back within the hour,
	// then moved back.
	f.set(tokenB, 20, 99)
	h.ticks(16, time.Minute)
	h.idleTurn(name, rots[0].Transcript, workLeft)
	h.ticks(20, time.Minute)
	if n := len(h.moves(name)); n != 1 {
		t.Fatalf("moved %d times within the hour", n)
	}
	h.ticks(30, time.Minute)
	if moves := h.moves(name); len(moves) != 2 || moves[1].From != "b" || moves[1].Account != "a" || !strings.Contains(moves[1].Why, "b has no room") {
		t.Fatalf("moves %+v", moves)
	}
}

// A rate-limited idle session is not moved.
func TestLimitedSessionStays(t *testing.T) {
	h, f, name, id := followHarness(t)
	f.set(tokenB, 20, 30)
	h.ticks(16, time.Minute)
	h.idleTurn(name, id, workLeft)
	h.alive(name, "You've hit your limit reached · resets 3pm\n"+idleScreen)
	h.ticks(3, time.Minute)
	if n := len(h.moves(name)); n != 0 || !h.sup.st.Tracks[name].Limited {
		t.Fatalf("moved %d times while rate-limited", n)
	}
	// Cleared, and at its prompt with its turn ended, it moves.
	h.alive(name, idleScreen)
	h.sup.st.Tracks[name].Limited = false
	sess := h.sup.cfg.Sessions[name]
	ev, err := h.sup.observe(name, sess)
	if err != nil {
		t.Fatal(err)
	}
	if !h.sup.moveIdle(name, sess, h.sup.st.Tracks[name], ev, Idle, h.clock.Now()) {
		t.Fatal("not moved once the limit cleared")
	}
}

// A move is folded only from the account the start is on, for a start
// placed by usage, and records when; a move's place event names two
// accounts.
func TestMoveFold(t *testing.T) {
	cfg := DefaultConfig()
	st := NewLogState(&cfg, ModeLive)
	t0 := pageAt
	place := func(id, from, to string, at time.Time) Event {
		return Event{V: EventVersion, Time: at, Session: "s", Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: id, Action: SessionPlace, Repository: "widgets", Account: to, From: from}}
	}
	st.Runtime = map[string]RuntimePayload{"s": {ID: "i1", Action: SessionStart, Repository: "widgets", Place: true}, "n": {ID: "i2", Action: SessionStart, Repository: "widgets", Account: "a"}}
	st.Fold([]Event{place("i1", "b", "c", t0), place("i1", "", "a", t0)})
	if r := st.Runtime["s"]; r.Account != "a" || !st.track("s").Moved.IsZero() {
		t.Fatalf("placed %+v", r)
	}
	st.Fold([]Event{place("i1", "", "b", t0), place("i0", "a", "b", t0), place("i1", "c", "b", t0)})
	if r := st.Runtime["s"]; r.Account != "a" {
		t.Fatalf("moved by another's event: %+v", r)
	}
	st.Fold([]Event{place("i1", "a", "b", t0.Add(time.Minute))})
	if r := st.Runtime["s"]; r.Account != "b" || !st.track("s").Moved.Equal(t0.Add(time.Minute)) {
		t.Fatalf("not moved: %+v", r)
	}
	n := place("i2", "a", "b", t0)
	n.Session = "n"
	st.Fold([]Event{n})
	if r := st.Runtime["n"]; r.Account != "a" {
		t.Fatalf("a start not placed by usage moved: %+v", r)
	}
	for _, bad := range []Event{place("i1", "a", "a", t0),
		{V: EventVersion, Time: t0, Session: "s", Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: "i1", Action: SessionStart, Repository: "widgets", Branch: "x", From: "a"}}} {
		if err := bad.check(); err == nil {
			t.Errorf("%+v accepted", bad.Runtime)
		}
	}
	if err := place("i1", "a", "b", t0).check(); err != nil {
		t.Fatal(err)
	}
}

// The jobs follow jobs.fallback as sessions follow sessions.fallback; a
// job with its own account keeps it, and without jobs.fallback the jobs
// stay on jobs.account (#117).
func TestJobsFollowFallback(t *testing.T) {
	h, f := usageHarness(t)
	h.cfg.Jobs.Account = "c"
	h.restart(false)
	h.ticks(1, time.Minute)
	job, ok := h.sup.jobFor("widgets", "status")
	if !ok || job.AccountName != "c" {
		t.Fatalf("without jobs.fallback: %q", job.AccountName)
	}
	h.cfg.Jobs.Fallback = []string{"a", "b"}
	h.restart(false)
	h.ticks(1, time.Minute)
	if job, _ := h.sup.jobFor("", "triage"); job.AccountName != "b" || job.Account.ConfigDir == "" {
		t.Fatalf("b resets first: %+v", job)
	}
	f.set(tokenB, 20, 99)
	h.ticks(16, time.Minute)
	if job, _ := h.sup.jobFor("", "triage"); job.AccountName != "a" || job.Account.TokenFile == "" {
		t.Fatalf("b is full: %+v", job)
	}
	f.set(tokenA, 20, 99)
	h.ticks(16, time.Minute)
	if job, _ := h.sup.jobFor("", "triage"); job.AccountName != "a" {
		t.Fatalf("none with room: %q, want the first", job.AccountName)
	}
	h.cfg.Jobs.Calendar.Account = "b"
	if j, err := calendarJob(h.cfg); err == nil && j.AccountName != "b" {
		t.Fatalf("calendar on %q", j.AccountName)
	}
	if j := (StepSpec{Account: "c"}).job(h.cfg); j.AccountName != "c" {
		t.Fatalf("step on %q", j.AccountName)
	}
}

// jobs.fallback names configured accounts of the owner's own.
func TestJobsFallbackChecked(t *testing.T) {
	for fallback, want := range map[string]string{"": "must be named", "z": `"z" is not in accounts`, "c": "marked shared"} {
		h, _ := usageHarness(t)
		c := h.cfg.Accounts["c"]
		c.Shared = true
		h.cfg.Accounts["c"] = c
		h.cfg.Jobs.Fallback = []string{"a", fallback}
		if err := h.cfg.finish(h.dir); err == nil || !strings.Contains(err.Error(), "jobs.fallback") || !strings.Contains(err.Error(), want) {
			t.Errorf("jobs.fallback %q: %v", fallback, err)
		}
	}
}
