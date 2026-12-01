package main

import (
	"fmt"
	"strings"
	"time"
)

// Accounts follow the weekly reset (#117). What an account leaves unused
// at its weekly reset is lost, so a repository with sessions.fallback
// runs on the account placement picks now (pickAccount): of those with
// room, the one whose week resets first. A placed work session is not
// held to its first placement: it is placed again whenever agentd
// launches it anew (a restart, rotation, CI fix or fix round) and its
// account is no longer the one placement picks, and one idle on the
// wrong account is relaunched on the right one, at most once in moveGap.
// It resumes from BRIEF.md and STATUS.md as after any restart. A session
// at work is never cut off. Each move is a place event naming the account
// it came from, and one info entry on the repository's console. A
// configured session, a repository without sessions.fallback, a reviewer,
// judge or chat session, and a shadow run move nothing.

// moveGap is how long a session that moved stays before it is moved
// again while idle, so it never flaps.
const moveGap = time.Hour

// moveTo is the account a placed work session moves to, "" when it stays:
// placement, read fresh by this run, picks another account than its own.
// A pick without a reading moves nothing; nor does none with room.
func (s *Supervisor) moveTo(name string, sess Session, now time.Time) string {
	p, ok := s.st.Runtime[name]
	if s.shadow || !ok || !sess.Runtime || !p.Place || p.Kind != KindWork || p.Account == "" || p.Host != "" {
		return ""
	}
	to, _, _, blind := placeAccount(s.cfg, s.st, p.Repository, now, s.readByRun())
	if to == "" || blind != "" || to == p.Account {
		return ""
	}
	return to
}

// follow is sess placed again for a launch (#117): on the account
// placement picks now when it is no longer its own. settle logs the move
// and tells it, once the launch took; a launch that fails moves nothing,
// and the next one places it again.
func (s *Supervisor) follow(name string, sess Session, now time.Time) (Session, func()) {
	to := s.moveTo(name, sess, now)
	if to == "" {
		return sess, func() {}
	}
	from := sess.Account
	sess.Account = to
	return sess, func() { s.moved(name, from, to, now) }
}

// moved logs a placed session's move from one account to another: a place
// event naming both, and one info entry on its repository's console
// saying why.
func (s *Supervisor) moved(name, from, to string, now time.Time) {
	p := s.st.Runtime[name]
	why := moveWhy(s.cfg, s.st, p.Repository, from, to, now)
	if s.emit(name, Event{Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: p.ID, Action: SessionPlace, Repository: p.Repository, Account: to, From: from, By: "agentd", Why: why}}); s.halt != nil {
		return
	}
	text := fmt.Sprintf("%s moved from %s to %s: %s.", name, from, to, why)
	m := &MessagePayload{ID: "A" + shortHash(HashPane(fmt.Sprintf("move:%s:%s:%s:%s:%d", name, p.ID, from, to, now.Unix())))[:8], Console: s.cfg.RepositoryConsole(p.Repository), Kind: "info", From: "agentd", Text: text, Account: to}
	if i := s.confidentialMatch(text); i > 0 {
		m.Text, m.Withheld = "", i
	}
	s.emit("", Event{Kind: KindMessage, Mode: ModeShared, Message: m})
	s.refreshRuntime()
}

// moveWhy says why a session of repo moves from one account to another:
// from has no room, or is out of the fallback order, or else to's week
// resets first.
func moveWhy(cfg *Config, st *LogState, repo, from, to string, now time.Time) string {
	rules, _ := effectivePolicy(cfg, st, repo)
	if !contains(rules.Sessions.Fallback, from) {
		return fmt.Sprintf("%s is not in %s's sessions.fallback", from, repo)
	}
	if r := st.Accounts[from]; r.faulted() {
		return from + " cannot log in"
	}
	if a, why, _, blind := pickAccount(cfg, st, []string{from}, now, nil); a == "" || blind != "" {
		if why = strings.TrimPrefix(why, from+": "); why == "" {
			why = "no fresh reading"
		}
		return fmt.Sprintf("%s has no room (%s)", from, why)
	}
	if r := st.Accounts[to].WeeklyReset; r != nil {
		return fmt.Sprintf("%s's week resets first (%s)", to, r.UTC().Format("2006-01-02 15:04Z"))
	}
	return to + " comes first in the fallback order"
}

// moveIdle relaunches a placed work session idle on the wrong account on
// the account placement picks (#117), and says whether it did. Idle is a
// turn ended at its prompt, Idle, or Done with its branch delivered;
// never while it is rate-limited, stopped or parked, the owner waits on
// it, answers or instructions wait for it, or a delivery of it runs; and
// at most once in moveGap. It is relaunched as a rotation is, with a fresh
// context from its brief and progress, and the move is logged once the
// launch took.
func (s *Supervisor) moveIdle(name string, sess Session, t *Track, ev Evidence, state State, now time.Time) bool {
	to := s.moveTo(name, sess, now)
	if to == "" || !ev.Alive || t.Limited || t.Stopped != "" || t.Parked || !t.turnEnded(ev) ||
		state != Idle && !(state == Done && delivered(name, sess, t)) {
		return false
	}
	if !t.Moved.IsZero() && now.Sub(t.Moved) < moveGap {
		return false
	}
	if !s.st.openSince(name, now).IsZero() || len(s.st.freshInstructions(name, false, now)) > 0 {
		return false
	}
	if ids, _ := t.freshAnswers(); len(ids) > 0 {
		return false
	}
	for _, d := range sess.Deliver {
		if s.work.busy("deliver:" + name + ":" + d.Worktree) {
			return false
		}
	}
	key := "move:" + name + ":" + to
	if s.failed(t, key) || !s.retryDue(t, key, now) {
		return false
	}
	brief, ok := s.readBrief(name, sess, t, now, "moved")
	if !ok {
		return false
	}
	from := sess.Account
	sess, settle := s.follow(name, sess, now)
	id := newSessionID()
	cmd, facts := s.launchCommandWith(name, sess, t, id, "account", nil)
	line, err := s.launchLine(sess, cmd)
	if err != nil {
		s.skipOnce(name, "account:"+name+":"+to, "not moving to "+to+": "+err.Error(), t, &SkipPayload{Account: to})
		return false
	}
	a := &ActPayload{Key: key, Cwd: sess.Cwd, Account: to, Command: line, Model: launchModel(sessionModel(s.cfg, s.st, name, sess)), Transcript: id,
		Checkpoint: fmt.Sprintf("account:%s:%d", to, now.Unix()), Reason: "account: from " + from + " to " + to, Brief: brief.parts(), BriefCut: brief.briefCut()}
	err = s.typeInto(name, ActRotate, a, t, ev.PaneHash, func() error {
		if err := brief.write(sess.Workdir); err != nil {
			return err
		}
		return s.tmux.Replace(name, sess.Cwd, line)
	})
	if err != nil || s.halt != nil {
		return false
	}
	if settle(); s.halt != nil {
		return false
	}
	s.notePack(name, sess, facts)
	return true
}
