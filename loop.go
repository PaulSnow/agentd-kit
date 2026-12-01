package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The request loop (#53, #1): agentd carries each request of a repository
// with a sessions entry through review, judgment, fix rounds and merge
// itself, the same way every time, and calls Claude only for bounded
// judgment sessions. A delivered request, or an open one no session
// delivered, is reviewed at its head by a reviewer session; a round with
// findings is disposed by a judge session; adopted findings relaunch the
// work session as a fix round, whose next delivery moves the head and is
// reviewed again; a converged loop merges by policy. Each step agentd
// takes is a loop event; where a request stands is worked out each pass
// from those, its case's rounds, its CI and its judgment sessions, so a
// replay and agentd status agree with what the loop acts on. A judgment
// session that is stopped, crash-loops or finishes without its call
// fails its step only: that request waits for the owner's agentd loop
// retry, and the rest of the repository goes on.

// Loop steps.
const (
	LoopReview = "review" // a reviewer was started on the head
	LoopJudge  = "judge"  // a judge was started on a round
	LoopFix    = "fix"    // the work session was relaunched with a round's findings
	// LoopBuild: a builder, a work session on the source branch of a
	// request no session delivered or continues, was started to fix a
	// round's findings; it continues the request from then on (#113).
	LoopBuild   = "build"
	LoopApprove = "approve" // a request no session delivered converged at the head
	LoopFailed  = "failed"  // a judgment session failed its step
	LoopRetry   = "retry"   // the owner's word to take a failed step again
	LoopSkip    = "skip"    // the owner's word to take a failed review as clean
	LoopStop    = "stop"    // the owner's word to leave the request alone
	// LoopWait: a reviewer or judge, Waits, is due and finds no place
	// under sessions.max; recorded once a step and round, so how long it
	// waited is known (#71).
	LoopWait = "wait"
	// LoopPlace: where the request stands changed, Place its key and
	// Reason why it stands there; recorded once a place, so how long it
	// stood without progress is known, and one owner card says so once
	// it stood LoopStallAfter.
	LoopPlace = "place"
)

// LoopStallAfter is how long a request may stand at one place, with no
// step taken, no new head and no new round, before the owner is told
// once what it waits on.
const LoopStallAfter = 6 * time.Hour

// ownerLoopStep says whether a loop step is the owner's word.
func ownerLoopStep(step string) bool {
	return step == LoopRetry || step == LoopSkip || step == LoopStop
}

// Where a request stands in the loop.
const (
	PlaceReviewing = "reviewing"
	PlaceJudging   = "judging"
	PlaceFixing    = "fixing"
	PlaceCI        = "waiting for CI"
	PlaceMerging   = "merging"
	PlaceOwner     = "waiting for the owner"
	PlaceOutside   = "outside the loop"
	// PlaceWaitPlace: the reviewer or judge due cannot start, as every
	// place under sessions.max is held by a session the loop may not end
	// for room (#71).
	PlaceWaitPlace = "waiting for a place"
)

// Why a request is outside the loop (#55): it is watched for CI, and
// nothing else is done with it.
const (
	LoopOutDraft    = "draft"    // it is a draft
	LoopOutTarget   = "target"   // its target is not one of merge.targets
	LoopOutAuthor   = "author"   // its author is not one of merge.authors, and review.others is not review-only
	LoopOutStale    = "stale"    // by another author, and not updated within review.others_max_age
	LoopOutExcluded = "excluded" // its number is in merge.exclude or scope.reserved
	// By another author, and the watcher has not recorded when it was
	// last updated, as in a record written before #55: no step is
	// started for it, and its judgment sessions are not ended, until the
	// watcher records it.
	LoopOutUnknown = "update unknown"
)

func validLoopStep(step string) bool {
	switch step {
	case LoopReview, LoopJudge, LoopFix, LoopBuild, LoopApprove, LoopFailed, LoopRetry, LoopSkip, LoopStop, LoopWait, LoopPlace:
		return true
	}
	return false
}

// LoopPayload is one step agentd took for a request. Failed names the step
// a failure is of.
type LoopPayload struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Case       string `json:"case,omitempty"`
	Head       string `json:"head,omitempty"`
	Step       string `json:"step"`
	Failed     string `json:"failed,omitempty"`
	Waits      string `json:"waits,omitempty"` // the step a wait is of
	Place      string `json:"place,omitempty"` // the key of a place
	Session    string `json:"session,omitempty"`
	Round      int    `json:"round,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// LoopRecord is a request's steps as the state holds them: the round each
// step was last taken for, and the failure the request waits on.
type LoopRecord struct {
	ReviewRound int
	ReviewHead  string
	JudgeRound  int
	FixRound    int
	FixHead     string
	Failed      *LoopPayload
	Failures    int // every failed step, so each is told to the owner
	// Stopped: the owner stopped the loop on the request, which takes no
	// step until a retry.
	Stopped bool
	// Skipped is the round whose failed review the owner took as clean,
	// at SkipHead: it goes on as converged there.
	Skipped  int
	SkipHead string
	// WaitSince is when step WaitStep of round WaitRound began to wait
	// for a place; zero once a step is taken.
	WaitSince time.Time
	WaitStep  string
	WaitRound int
	// PlaceKey is the key of the place the request stands at, recorded
	// at PlaceSince; a change of place records the next.
	PlaceKey   string
	PlaceSince time.Time
}

// requestsTrackPrefix begins the name of the track a repository's
// requests no session delivered are watched, approved and escalated on.
const requestsTrackPrefix = "requests:"

func requestsTrack(repo string) string { return requestsTrackPrefix + repo }

// FixRoundPointer is what a work session relaunched for a fix round reads
// before its facts.
const FixRoundPointer = "agentd: review findings on your request are to fix: those the judge adopted, and those deferred to the owner that the owner answered fix (owner \"fix\"). The rounds in your facts list them with their dispositions, the answers of the owner and the plan; fix those on the same branch, then mark STATUS.md DONE so agentd delivers and reviews again."

// applyLoop folds a loop event, copying the record it changes.
func (st *LogState) applyLoop(e Event) {
	p := e.Loop
	key := ciKey(p.Repository, p.Ref)
	if st.Loops == nil {
		st.Loops = map[string]LoopRecord{}
	}
	r := st.Loops[key]
	if p.Step != LoopWait && p.Step != LoopPlace {
		r.WaitSince, r.WaitStep, r.WaitRound = time.Time{}, "", 0
	}
	switch p.Step {
	case LoopPlace:
		r.PlaceKey, r.PlaceSince = p.Place, e.Time
	case LoopWait:
		r.WaitSince, r.WaitStep, r.WaitRound = e.Time, p.Waits, p.Round
	case LoopReview:
		r.ReviewRound, r.ReviewHead = p.Round, p.Head
	case LoopJudge:
		r.JudgeRound = p.Round
	case LoopFix, LoopBuild:
		r.FixRound, r.FixHead = p.Round, p.Head
	case LoopApprove:
		if st.Approvals == nil {
			st.Approvals = map[string]ApprovalRecord{}
		}
		st.Approvals[key] = ApprovalRecord{ApprovalPayload: ApprovalPayload{Repository: p.Repository, Ref: p.Ref, SHA: p.Head}, By: "agentd", At: e.Time}
	case LoopFailed:
		f := *p
		r.Failed = &f
		r.Failures++
	case LoopRetry:
		// The failed step is due again: its round counts as not taken. A
		// skipped review is due again; a stopped request is taken up.
		if f := r.Failed; f != nil {
			switch f.Failed {
			case LoopReview:
				r.ReviewRound = f.Round - 1
			case LoopJudge:
				r.JudgeRound = f.Round - 1
			}
			r.Failed = nil
		}
		if r.Skipped > 0 {
			// The approval the skip gave a request no session delivered
			// goes with it, so it merges only on the review taken again.
			if a, ok := st.Approvals[key]; ok && a.SHA == r.SkipHead && a.By == "agentd" {
				delete(st.Approvals, key)
			}
			r.ReviewRound, r.Skipped, r.SkipHead = r.Skipped-1, 0, ""
		}
		r.Stopped = false
	case LoopSkip:
		if f := r.Failed; f != nil && f.Failed == LoopReview {
			r.Skipped, r.SkipHead, r.Failed = f.Round, r.ReviewHead, nil
		}
	case LoopStop:
		r.Stopped = true
	}
	st.Loops[key] = r
}

// looped says whether agentd runs the repository's request loop: it has
// a sessions entry.
func looped(repo Repository) bool {
	return repo.Sessions != nil
}

// loopRequest is one open request of a looped repository: the work
// session that delivered it, or none, and the case its rounds are in.
// Out is why it is outside the loop, or "".
type loopRequest struct {
	ciWatched
	Outside bool
	Case    string
	Branch  string // the branch its judgment sessions are named for
	Out     string
	// Continuer is the work session that continues an outside request,
	// or "": its fix rounds are that session's.
	Continuer string
}

// worker is the work session that fixes q's rounds: the one that
// delivered it, the one that continues it, or "".
func (q loopRequest) worker() string {
	if q.Outside {
		return q.Continuer
	}
	return q.Session
}

// continuedBy is the work session of q's repository that continues q, a
// request no session delivered, or "": one not stopped whose branch is
// the request's source branch, or one of whose open items names it.
func continuedBy(cfg *Config, st *LogState, q loopRequest) string {
	branch := ""
	if i := st.Index[q.Repository][q.Ref]; i != nil {
		branch = i.Branch
	}
	c := withRuntime(cfg, st.Runtime)
	for _, n := range sortedKeys(c.Sessions) {
		sess := c.Sessions[n]
		work := sess.Runtime && sess.Kind == KindWork || !sess.Runtime && sess.Role == "" && len(sess.Deliver) > 0
		if sess.Repository != q.Repository || !work {
			continue
		}
		if t := st.Tracks[n]; t != nil && (t.State == Stopped || t.State == Failed) {
			continue
		}
		if branch != "" && sess.Branch == branch {
			return n
		}
		for _, it := range st.itemsOf(n) {
			if it.DoneWhen.Ref == q.Ref || namesRef(it.Title, q.Ref) || namesRef(it.Brief, q.Ref) {
				return n
			}
		}
	}
	return ""
}

// namesRef says whether text names ref, "!N", whole.
func namesRef(text, ref string) bool {
	for i := 0; ; {
		k := strings.Index(text[i:], ref)
		if k < 0 {
			return false
		}
		i += k + len(ref)
		if i == len(text) || text[i] < '0' || text[i] > '9' {
			return true
		}
	}
}

// loopRequests is every open request in a looped repository's loop,
// delivered first, in the order the watcher lists them.
func loopRequests(cfg *Config, st *LogState, now time.Time) []loopRequest {
	var out []loopRequest
	for _, q := range openLoopRequests(cfg, st, now) {
		if q.Out == "" {
			out = append(out, q)
		}
	}
	return out
}

// outsideLoop is why request r of repo stays outside its loop at now, or
// "" (#55). A request enters only when it is no draft, into one of
// merge.targets, by one of merge.authors or, under review.others
// review-only, updated within review.others_max_age, and its number is
// neither excluded nor reserved. Its number is matched against pol, the
// policy narrowed by every target's file; the rest against the policy
// for its own target (own), as its merge reads it. One whose head the
// watcher has not recorded is in, and waits for it.
func outsideLoop(pol RepoPolicy, own func(target string) RepoPolicy, r CIRecord, ok bool, ref string, now time.Time) string {
	n, _ := strconv.Atoi(ref[1:])
	switch {
	case containsInt(pol.Merge.Exclude.Numbers, n) || containsInt(pol.Scope.Reserved.Numbers, n):
		return LoopOutExcluded
	case !ok || r.Head == "":
		return ""
	}
	pol = own(r.Target)
	switch {
	case r.Draft:
		return LoopOutDraft
	case !contains(pol.Merge.Targets, r.Target):
		return LoopOutTarget
	case contains(pol.Merge.Authors, r.Author):
		return ""
	case pol.Review.Others != ReviewOnly:
		return LoopOutAuthor
	}
	if r.Updated == "" {
		return LoopOutUnknown
	}
	// A time that does not read is taken as stale.
	updated, err := time.Parse(time.RFC3339, r.Updated)
	if err != nil || now.Sub(updated) > pol.Review.OthersMaxAge.Duration {
		return LoopOutStale
	}
	return ""
}

// openLoopRequests is every open request of a looped repository, in the
// loop or not, delivered first, in the order the watcher lists them.
func openLoopRequests(cfg *Config, st *LogState, now time.Time) []loopRequest {
	delivered := watchedRequestsOf(cfg, st)
	pols, owns := map[string]RepoPolicy{}, map[string]RepoPolicy{}
	var out []loopRequest
	for i, w := range append(delivered, outsideRequestsOf(cfg, st, delivered)...) {
		repo := cfg.Repositories[w.Repository]
		if !looped(repo) {
			continue
		}
		pol, ok := pols[w.Repository]
		if !ok {
			pol, _ = effectivePolicy(cfg, st, w.Repository)
			pols[w.Repository] = pol
		}
		own := func(target string) RepoPolicy {
			k := policyKey(w.Repository, target)
			p, ok := owns[k]
			if !ok {
				p = effectiveFor(cfg, st, w.Repository, target)
				owns[k] = p
			}
			return p
		}
		r, ok := st.CI[ciKey(w.Repository, w.Ref)]
		q := loopRequest{ciWatched: w, Outside: i >= len(delivered), Branch: "request-" + w.Ref[1:], Out: outsideLoop(pol, own, r, ok, w.Ref, now)}
		if q.Outside {
			q.Case = repoKey(repo.Forge, repo.Project) + w.Ref
			q.Continuer = continuedBy(cfg, st, q)
		} else {
			sess := cfg.Sessions[w.Session]
			q.Case = cfg.caseOf(sess)
			if sess.Branch != "" {
				q.Branch = sess.Branch
			}
		}
		out = append(out, q)
	}
	return out
}

// loopDeferral is the request of in's repository, and the deferred
// finding of its latest round, whose decision in, the owner's response
// on a judge's d: entry, answers with a finding key, read from the log's
// folds; ok is false for any other instruction (#76).
func loopDeferral(cfg *Config, st *LogState, in *Instruction, now time.Time) (q loopRequest, d deferral, ok bool) {
	if in.Re == nil || !strings.HasPrefix(in.Re.ID, entryDecision) || len(in.Repositories) == 0 {
		return q, d, false
	}
	for _, q := range openLoopRequests(cfg, st, now) {
		c := st.Cases[q.Case]
		if q.Repository != in.Repositories[0] || c == nil || len(c.Rounds) == 0 {
			continue
		}
		for _, d := range c.deferred(st, &c.Rounds[len(c.Rounds)-1]) {
			if d.Entry == in.Re.ID && d.Answer != "" {
				return q, d, true
			}
		}
	}
	return q, d, false
}

// loopPlace is where a request stands, and the step due, if any: Do is a
// loop step, or "end" for a judgment session whose part is over.
type loopPlace struct {
	Phase, Reason string
	Do            string
	Session       string // the judgment session Do names
	Failed        string // the step a failure is of
	Round         int
	Head          string
	// Holders are the sessions that hold the places a step waiting for
	// one needs; Brief is the wait in fewer words, for a sentence the
	// whole reason does not fit.
	Holders []string
	Brief   string
	// Entry is the console entry of the decision the owner is waited on
	// for, "d:…", when the wait is one.
	Entry string
}

// judgment is the name of the request's reviewer or judge session.
func (q loopRequest) judgment(kind string) string { return runtimeName(q.Repository, q.Branch, kind) }

// placeOf works out where q stands at now from the state alone.
func placeOf(cfg *Config, st *LogState, q loopRequest, now time.Time) loopPlace {
	owner := func(format string, a ...any) loopPlace {
		return loopPlace{Phase: PlaceOwner, Reason: fmt.Sprintf(format, a...)}
	}
	key := ciKey(q.Repository, q.Ref)
	r, ok := st.CI[key]
	L := st.Loops[key]
	reviewer, judge := q.judgment(KindReviewer), q.judgment(KindJudge)
	_, reviewing := st.Runtime[reviewer]
	_, judging := st.Runtime[judge]
	switch {
	case q.Case == "":
		return owner("its session works no issue, so it has no case to keep review rounds in")
	case !ok || r.Head == "":
		return loopPlace{Phase: PlaceCI, Reason: "the CI watcher has not recorded its head yet"}
	case L.Stopped && reviewing:
		return loopPlace{Phase: PlaceOwner, Reason: "you stopped the loop on it", Do: "end", Session: reviewer}
	case L.Stopped && judging:
		return loopPlace{Phase: PlaceOwner, Reason: "you stopped the loop on it", Do: "end", Session: judge}
	case L.Stopped:
		return owner("you stopped the loop on it; agentd loop retry %s %s takes it up again", q.Repository, q.Ref)
	case L.Failed != nil:
		return owner("%s; agentd loop retry %s %s takes the step again", L.Failed.Reason, q.Repository, q.Ref)
	}
	c := st.Cases[q.Case]
	if c == nil {
		c = &Case{}
	}
	var last *RoundRecord
	if n := len(c.Rounds); n > 0 {
		last = &c.Rounds[n-1]
	}
	if c.Closed {
		switch {
		case reviewing:
			return loopPlace{Phase: PlaceOwner, Reason: "its case is closed", Do: "end", Session: reviewer}
		case judging:
			return loopPlace{Phase: PlaceOwner, Reason: "its case is closed", Do: "end", Session: judge}
		}
		return owner("its case %s is closed", q.Case)
	}
	if stop := c.RoundStop; stop != nil {
		switch {
		case reviewing:
			return loopPlace{Phase: PlaceReviewing, Reason: "round recorded", Do: "end", Session: reviewer}
		case judging:
			return loopPlace{Phase: PlaceJudging, Reason: "round disposed", Do: "end", Session: judge}
		case stop.Reason != RoundsConverged:
			return owner("review rounds stopped at round %d, %s; agentd cases rounds %s N resets them", stop.Round, stop.Reason, q.Case)
		}
		return convergedPlace(cfg, st, q, L, r)
	}
	if last != nil && len(last.Findings) > 0 && last.Dispositions == nil {
		switch {
		case reviewing:
			return loopPlace{Phase: PlaceJudging, Reason: "round recorded", Do: "end", Session: reviewer}
		case L.JudgeRound < last.N && judging:
			return loopPlace{Phase: PlaceJudging, Reason: "an earlier judge is still running", Do: "end", Session: judge}
		case L.JudgeRound < last.N:
			return waitingFor(cfg, st, q.Repository, now, loopPlace{Phase: PlaceJudging, Reason: fmt.Sprintf("round %d's findings await a judge", last.N), Do: LoopJudge, Session: judge, Round: last.N, Head: r.Head})
		case !judging && st.Mode == ModeShadow:
			return loopPlace{Phase: PlaceJudging, Reason: fmt.Sprintf("round %d; shadow mode starts no judge", last.N)}
		case !judging:
			return loopPlace{Phase: PlaceJudging, Do: LoopFailed, Failed: LoopJudge, Session: judge, Round: last.N,
				Reason: fmt.Sprintf("the judge of round %d ended without its dispositions", last.N)}
		}
		// A judge that asked the owner waits for the answer, DONE or not.
		if t := st.Tracks[judge]; t != nil && (t.State == BlockedOnOwner || t.Questions.Open || t.blocking()) {
			return owner("the judge of round %d asks the owner", last.N)
		}
		if why := judgmentFailed(st.Tracks[judge]); why != "" {
			return loopPlace{Phase: PlaceJudging, Do: LoopFailed, Failed: LoopJudge, Session: judge, Round: last.N, Reason: fmt.Sprintf("the judge of round %d %s", last.N, why)}
		}
		return loopPlace{Phase: PlaceJudging, Reason: fmt.Sprintf("round %d", last.N)}
	}
	if judging {
		return loopPlace{Phase: PlaceJudging, Reason: "round disposed", Do: "end", Session: judge}
	}
	// A finding deferred to the owner holds the round until the owner
	// answers its decision, read from the case and the judge's track as
	// the log has them, so a restart neither reviews it again nor counts
	// it converged.
	fix := last != nil && adopts(last)
	for _, d := range c.deferred(st, last) {
		switch {
		case d.Decision == nil:
			return owner("finding %s of round %d is deferred to you, but its judge raised no decision for it; agentd cases rounds %s N reviews the request again", d.Finding.ID, last.N, q.Case)
		case d.Answer == "":
			p := owner("finding %s of round %d is deferred to you (entry %s)", d.Finding.ID, last.N, d.Entry)
			p.Entry = d.Entry
			return p
		}
		fix = fix || d.Answer == FindingFix
	}
	if !fix && c.ownerConverged(st) {
		if reviewing {
			return loopPlace{Phase: PlaceReviewing, Reason: "round settled", Do: "end", Session: reviewer}
		}
		return convergedPlace(cfg, st, q, L, r)
	}
	if fix {
		switch {
		case q.worker() == "" && (r.Head == L.ReviewHead || !r.HeadSince.After(fixDueAt(c, st, last))):
			// No session fixes it, and nothing was pushed since the
			// findings were adopted or answered fix: a head pushed
			// before them does not address them, and is not reviewed
			// again (#113).
			return builderPlace(cfg, st, q, L, r, last, now)
		case q.worker() == "":
			// The author pushed since: the new head is reviewed.
		case L.FixRound < last.N && (L.ReviewRound > last.N || fixHold(st, q) != "" && L.ReviewHead != "" && r.Head != L.ReviewHead):
			// The work session cannot be relaunched, but it pushed to
			// the request since the round was reviewed, as a session
			// that continues a request, handed the owner's fix answer
			// while it works or asks, does: the new head is reviewed,
			// as after a fix round, rather than waiting on a relaunch
			// it no longer needs; once that review is taken, the round
			// is behind it.
		case L.FixRound < last.N:
			if hold := fixHold(st, q); hold != "" {
				return loopPlace{Phase: PlaceFixing, Reason: fmt.Sprintf("round %d has findings to fix; the relaunch waits on: %s", last.N, hold),
					Session: q.worker(), Round: last.N, Head: r.Head}
			}
			return loopPlace{Phase: PlaceFixing, Reason: fmt.Sprintf("round %d has findings to fix; the work session is relaunched once it is done", last.N),
				Do: LoopFix, Session: q.worker(), Round: last.N, Head: r.Head}
		case r.Head == L.FixHead:
			if f, ok := lastFixRound(st.Tracks[q.worker()], q); ok && f.Redelivered && f.Pushed == L.FixHead {
				return owner("the fix round of round %d delivered no new commit", last.N)
			}
			return loopPlace{Phase: PlaceFixing, Reason: fmt.Sprintf("fix round %d: waiting for the work session's next delivery", last.N)}
		}
	}
	next := len(c.Rounds) + 1
	if L.Skipped == next {
		return skippedPlace(cfg, st, q, L, r, reviewing, reviewer)
	}
	switch {
	case L.ReviewRound < next && reviewing:
		return loopPlace{Phase: PlaceReviewing, Reason: "an earlier reviewer is still running", Do: "end", Session: reviewer}
	case L.ReviewRound < next:
		return waitingFor(cfg, st, q.Repository, now, loopPlace{Phase: PlaceReviewing, Reason: fmt.Sprintf("round %d is due at %s", next, shortHash(r.Head)), Do: LoopReview, Session: reviewer, Round: next, Head: r.Head})
	case !reviewing && st.Mode == ModeShadow:
		return loopPlace{Phase: PlaceReviewing, Reason: fmt.Sprintf("round %d at %s; shadow mode starts no reviewer", next, shortHash(L.ReviewHead))}
	case !reviewing:
		return loopPlace{Phase: PlaceReviewing, Do: LoopFailed, Failed: LoopReview, Session: reviewer, Round: next, Reason: fmt.Sprintf("the reviewer of round %d ended without its findings", next)}
	}
	if t := st.Tracks[reviewer]; t != nil && (t.State == BlockedOnOwner || t.Questions.Open || t.blocking()) {
		return owner("the reviewer of round %d asks the owner", next)
	}
	if why := judgmentFailed(st.Tracks[reviewer]); why != "" {
		return loopPlace{Phase: PlaceReviewing, Do: LoopFailed, Failed: LoopReview, Session: reviewer, Round: next, Reason: fmt.Sprintf("the reviewer of round %d %s", next, why)}
	}
	return loopPlace{Phase: PlaceReviewing, Reason: fmt.Sprintf("round %d at %s", next, shortHash(L.ReviewHead))}
}

// convergedPlace is where q stands once its review converged at the head
// round L.ReviewHead reviewed.
func convergedPlace(cfg *Config, st *LogState, q loopRequest, L LoopRecord, r CIRecord) loopPlace {
	owner := func(format string, a ...any) loopPlace {
		return loopPlace{Phase: PlaceOwner, Reason: fmt.Sprintf(format, a...)}
	}
	switch {
	case L.ReviewHead != r.Head && (!q.Outside || st.approvedAt(q.Repository, q.Ref) != r.Head):
		// A head no round reviewed, pushed by a CI fix or the
		// request's author, merges only after the owner resets the
		// rounds, which reviews it.
		return owner("its head moved to %s after review converged at %s; agentd cases rounds %s N reviews it", shortHash(r.Head), shortHash(L.ReviewHead), q.Case)
	case q.Outside && st.approvedAt(q.Repository, q.Ref) != r.Head:
		return loopPlace{Phase: PlaceMerging, Reason: "review converged", Do: LoopApprove, Head: r.Head}
	case r.State == CIPending || r.State == CIUnknown:
		return loopPlace{Phase: PlaceCI, Reason: fmt.Sprintf("CI on %s is %s", shortHash(r.Head), r.State)}
	case r.State != CISuccess:
		return loopPlace{Phase: PlaceCI, Reason: fmt.Sprintf("CI on %s %s; review converged", shortHash(r.Head), r.State)}
	case !cfg.Repositories[q.Repository].Policy.Merge.Enabled:
		return owner("review converged and CI is green; %s's policy does not merge, so the owner does", q.Repository)
	}
	return loopPlace{Phase: PlaceMerging, Reason: "review converged and CI is green; merging by policy"}
}

// waitingFor is p, a reviewer or judge due in repo, or, when every place
// under the repository's sessions.max is held by a session a start may
// not end for room, the same step waiting for a place, with the holders.
// Shadow mode starts nothing, so it waits for nothing.
func waitingFor(cfg *Config, st *LogState, repo string, now time.Time, p loopPlace) loopPlace {
	if st.Mode == ModeShadow {
		return p
	}
	w := placeWaitOf(cfg, st, repo)
	if len(w.Held) < w.Max {
		return p
	}
	for _, n := range w.Held {
		if finishedWhy(cfg, st, n, now, nil) != "" {
			return p // a start ends it for room
		}
	}
	p.Phase, p.Reason, p.Holders, p.Brief = PlaceWaitPlace, w.text(), w.Held, w.brief()
	return p
}

// placeWait is who holds repo's places under its sessions.max: Asks
// those that wait on the owner, Idle those idle past their nudges.
type placeWait struct {
	Repository string
	Max        int
	Held       []string
	Asks, Idle map[string]bool
}

// placeWaitOf is who holds repo's places now.
func placeWaitOf(cfg *Config, st *LogState, repo string) placeWait {
	rules, _ := effectivePolicy(cfg, st, repo)
	w := placeWait{Repository: repo, Max: rules.Sessions.Max, Held: sessionsOf(st.Runtime, repo), Asks: map[string]bool{}, Idle: map[string]bool{}}
	for _, n := range w.Held {
		t := st.Tracks[n]
		switch {
		case waitsOnOwner(t):
			w.Asks[n] = true
		case idlePastNudges(cfg, t):
			w.Idle[n] = true
		}
	}
	return w
}

// waitsOnOwner says whether a session waits on the owner's answer.
func waitsOnOwner(t *Track) bool {
	return t != nil && (t.State == BlockedOnOwner || t.Questions.Open)
}

// idlePastNudges says whether a session was nudged as often as the
// policy nudges it, and did not move.
func idlePastNudges(cfg *Config, t *Track) bool {
	return t != nil && cfg.Policies.Nudge.Max > 0 && t.Nudges >= cfg.Policies.Nudge.Max
}

// text is the wait in words, with what the owner can do: "REPO runs N
// started sessions, its max M; the places are held by S1, S2 (S1 waits on
// you, S2 is idle past its nudges); end one (agentd sessions end NAME) or
// raise sessions.max".
func (w placeWait) text() string {
	text := fmt.Sprintf("%s runs %d started sessions, its max %d; the places are held by %s", w.Repository, len(w.Held), w.Max, strings.Join(w.Held, ", "))
	var how []string
	for _, n := range w.Held {
		switch {
		case w.Asks[n]:
			how = append(how, n+" waits on you")
		case w.Idle[n]:
			how = append(how, n+" is idle past its nudges")
		}
	}
	if len(how) > 0 {
		text += " (" + strings.Join(how, ", ") + ")"
	}
	return text + "; end one (agentd sessions end NAME) or raise sessions.max"
}

// brief is the wait counted, not named: "REPO runs N started sessions,
// its max M (1 waits on you, 2 are idle past their nudges); end one or
// raise sessions.max; the request's card names them".
func (w placeWait) brief() string {
	text := fmt.Sprintf("%s runs %d started sessions, its max %d", w.Repository, len(w.Held), w.Max)
	var how []string
	switch n := len(w.Asks); {
	case n == 1:
		how = append(how, "1 waits on you")
	case n > 1:
		how = append(how, fmt.Sprintf("%d wait on you", n))
	}
	switch n := len(w.Idle); {
	case n == 1:
		how = append(how, "1 is idle past its nudges")
	case n > 1:
		how = append(how, fmt.Sprintf("%d are idle past their nudges", n))
	}
	if len(how) > 0 {
		text += " (" + strings.Join(how, ", ") + ")"
	}
	return text + "; end one or raise sessions.max; the request's card names them"
}

// neverYields says why holder n of w is never ended for a step waiting
// past sessions.yield_after (#71), "" when it may be once it is idle past
// its nudges: only a work session that does not wait on the owner, holds
// no owner item and has no message waiting on it may.
func neverYields(st *LogState, w placeWait, n string, now time.Time) string {
	switch p := st.Runtime[n]; {
	case p.Kind == KindReviewer:
		return "is a reviewer"
	case p.Kind == KindJudge:
		return "is a judge"
	case p.Kind != KindWork:
		return "is no work session"
	case w.Asks[n]:
		return "waits on you"
	case len(st.itemsOf(n)) > 0:
		return "holds an owner item"
	case len(st.freshInstructions(n, false, now)) > 0:
		return "has a message waiting on it"
	}
	return ""
}

// yieldNote says, for the card of a step waiting for a place, what
// sessions.yield_after does with the holders.
func yieldNote(cfg *Config, st *LogState, w placeWait, now time.Time) string {
	rules, _ := effectivePolicy(cfg, st, w.Repository)
	if rules.Sessions.YieldAfter.Duration <= 0 {
		return "sessions.yield_after is off, so agentd ends none of them itself."
	}
	var may, never []string
	for _, n := range w.Held {
		if why := neverYields(st, w, n, now); why != "" {
			never = append(never, n+", which "+why)
		} else {
			may = append(may, n)
		}
	}
	text := fmt.Sprintf("Once the step has waited sessions.yield_after (%s), agentd ends the oldest of %s that is idle past its nudges", rules.Sessions.YieldAfter.Duration, orNone(may))
	if len(never) > 0 {
		text += "; it never ends " + strings.Join(never, "; ")
	}
	return text + "."
}

// orNone is names joined, or "none of them".
func orNone(names []string) string {
	if len(names) == 0 {
		return "none of them"
	}
	return strings.Join(names, ", ")
}

// skippedPlace is where q stands once the owner took round L.Skipped's
// failed review as clean: as a converged review would, at the head the
// review was of.
func skippedPlace(cfg *Config, st *LogState, q loopRequest, L LoopRecord, r CIRecord, reviewing bool, reviewer string) loopPlace {
	why := fmt.Sprintf("you skipped round %d's review", L.Skipped)
	switch {
	case reviewing:
		return loopPlace{Phase: PlaceReviewing, Reason: why, Do: "end", Session: reviewer}
	case L.SkipHead != r.Head:
		return loopPlace{Phase: PlaceOwner, Reason: fmt.Sprintf("its head moved to %s after %s at %s; agentd loop retry %s %s reviews it", shortHash(r.Head), why, shortHash(L.SkipHead), q.Repository, q.Ref)}
	case q.Outside && st.approvedAt(q.Repository, q.Ref) != r.Head:
		return loopPlace{Phase: PlaceMerging, Reason: why, Do: LoopApprove, Head: r.Head}
	case r.State == CIPending || r.State == CIUnknown:
		return loopPlace{Phase: PlaceCI, Reason: fmt.Sprintf("CI on %s is %s; %s", shortHash(r.Head), r.State, why)}
	case r.State != CISuccess:
		return loopPlace{Phase: PlaceCI, Reason: fmt.Sprintf("CI on %s %s; %s", shortHash(r.Head), r.State, why)}
	case !cfg.Repositories[q.Repository].Policy.Merge.Enabled:
		return loopPlace{Phase: PlaceOwner, Reason: fmt.Sprintf("%s and CI is green; %s's policy does not merge, so the owner does", why, q.Repository)}
	}
	return loopPlace{Phase: PlaceMerging, Reason: why + " and CI is green; merging by policy"}
}

// lastFixRound is the latest fix round the work session was relaunched
// for on q.
func lastFixRound(t *Track, q loopRequest) (CIFixRecord, bool) {
	if t == nil {
		return CIFixRecord{}, false
	}
	fixes := t.ciFixes(q.Repository, q.Ref)
	for i := len(fixes) - 1; i >= 0; i-- {
		if fixes[i].Review {
			return fixes[i], true
		}
	}
	return CIFixRecord{}, false
}

// judgmentFailed is why a running reviewer or judge will not make its
// call, or "".
func judgmentFailed(t *Track) string {
	switch {
	case t == nil:
		return ""
	case t.State == Stopped:
		return "was stopped: " + t.Stopped
	case t.State == CrashLooping || t.Parked:
		return "crash-loops"
	case t.State == Failed:
		return "failed"
	case t.State == Done:
		return "finished without its call"
	}
	return ""
}

// adopts says whether a disposed round adopted a finding.
func adopts(r *RoundRecord) bool {
	for _, d := range r.Dispositions {
		if d.Disposition == DispositionAdopt {
			return true
		}
	}
	return false
}

// fixDueAt is when round last was found to need fixing: the latest of
// its judgment, when it adopted a finding, and the owner's fix answers
// on its deferred findings. A head first recorded at or before it is
// not the fix (#113).
func fixDueAt(c *Case, st *LogState, last *RoundRecord) time.Time {
	var at time.Time
	if adopts(last) {
		at = last.JudgedAt
	}
	for _, d := range c.deferred(st, last) {
		if d.Answer == FindingFix && d.At.After(at) {
			at = d.At
		}
	}
	return at
}

// builderOf is the source branch a builder of q, a request no session
// delivered or continues, is started on, or why none is (#113): the
// repository's review.builder is on, its author is one of merge.authors,
// as agentd builds on no other author's branch, and its source branch is
// known and plain.
func builderOf(cfg *Config, st *LogState, q loopRequest, r CIRecord) (branch, why string) {
	pol := effectiveFor(cfg, st, q.Repository, r.Target)
	if i := st.Index[q.Repository][q.Ref]; i != nil {
		branch = i.Branch
	}
	switch {
	case pol.Review.Builder == BuilderOff:
		return "", fmt.Sprintf("%s's policy (review.builder off) starts no builder for a request no session continues", q.Repository)
	case !contains(pol.Merge.Authors, r.Author):
		return "", fmt.Sprintf("its author %s is not one of merge.authors, and agentd builds on no other author's branch", r.Author)
	case branch == "" || !plainBranch(branch) || branch == r.Target:
		return "", "its source branch is not known"
	}
	return branch, ""
}

// builderPlace is where q, a request no session delivered or continues
// whose round last needs fixing at a head not pushed since, stands: a
// builder is due on its source branch, or, where none may start, it
// waits on its author to push (#113).
func builderPlace(cfg *Config, st *LogState, q loopRequest, L LoopRecord, r CIRecord, last *RoundRecord, now time.Time) loopPlace {
	wait := func(why string) loopPlace {
		return loopPlace{Phase: PlaceOwner, Reason: fmt.Sprintf("round %d adopted findings; waiting for the author to push; the new head is reviewed: %s", last.N, why)}
	}
	branch, why := builderOf(cfg, st, q, r)
	switch {
	case why != "":
		return wait(why)
	case L.FixRound >= last.N:
		return wait(fmt.Sprintf("the builder started on %s for round %d no longer runs", branch, last.N))
	case st.Mode == ModeShadow:
		return loopPlace{Phase: PlaceFixing, Reason: fmt.Sprintf("round %d has findings to fix; shadow mode starts no builder", last.N)}
	}
	return waitingFor(cfg, st, q.Repository, now, loopPlace{Phase: PlaceFixing, Reason: fmt.Sprintf("round %d has findings to fix; a builder is due on %s", last.N, branch),
		Do: LoopBuild, Session: runtimeName(q.Repository, branch, KindWork), Round: last.N, Head: r.Head})
}

// LoopView is a request's place in the loop, as agentd status shows it.
type LoopView struct {
	Repository string `json:"repository"`
	Ref        string `json:"ref"`
	Phase      string `json:"phase"`
	Reason     string `json:"reason,omitempty"`
}

// loopViews is every looped request's place at now, and why each one
// outside the loop is.
func loopViews(cfg *Config, st *LogState, now time.Time) []LoopView {
	var out []LoopView
	for _, q := range openLoopRequests(cfg, st, now) {
		if q.Out != "" {
			out = append(out, LoopView{Repository: q.Repository, Ref: q.Ref, Phase: PlaceOutside, Reason: q.Out})
			continue
		}
		p := placeOf(cfg, st, q, now)
		out = append(out, LoopView{Repository: q.Repository, Ref: q.Ref, Phase: p.Phase, Reason: p.Reason})
	}
	return out
}

// runLoops takes the step due for each looped request, then starts the
// next queued case where there is room. A fix round is the work session's
// own step (fixRound), taken when it is done.
func (s *Supervisor) runLoops(now time.Time) {
	for _, q := range loopRequests(s.cfg, s.st, now) {
		if s.halt != nil {
			return
		}
		if s.followUpIssues(q); s.halt != nil {
			return
		}
		if s.askAuthor(q); s.halt != nil {
			return
		}
		p := placeOf(s.cfg, s.st, q, now)
		s.noteLoopSentence(q, p)
		if s.notePlace(q, p, now); s.halt != nil {
			return
		}
		lp := LoopPayload{Repository: q.Repository, Ref: q.Ref, Case: q.Case, Head: p.Head, Step: p.Do, Session: p.Session, Round: p.Round}
		switch p.Do {
		case "end":
			s.endJudgment(q.Repository, p.Session)
		case LoopReview, LoopJudge, LoopBuild:
			kind := KindReviewer
			switch p.Do {
			case LoopJudge:
				kind = KindJudge
			case LoopBuild:
				kind = KindWork
			}
			if s.shadow {
				s.emit("", Event{Kind: KindLoop, Loop: &lp})
				continue
			}
			// The start is tried every pass, so the step starts on the
			// pass after a place frees; a wait is recorded once a step,
			// and a skip once a set of holders (#71).
			key := fmt.Sprintf("loop:%s:%s:%d", ciKey(q.Repository, q.Ref), p.Do, p.Round)
			if p.Phase == PlaceWaitPlace {
				key += ":" + textHash(strings.Join(p.Holders, ","))
				if L := s.st.Loops[ciKey(q.Repository, q.Ref)]; L.WaitSince.IsZero() || L.WaitStep != p.Do || L.WaitRound != p.Round {
					if s.emit("", Event{Kind: KindLoop, Loop: &LoopPayload{Repository: q.Repository, Ref: q.Ref, Case: q.Case, Head: p.Head, Step: LoopWait, Waits: p.Do, Session: p.Session, Round: p.Round, Reason: p.Reason}}); s.halt != nil {
						return
					}
				}
				if s.yieldPlace(q, p, kind, now); s.halt != nil {
					return
				}
			}
			start := s.startJudgment
			if p.Do == LoopBuild {
				start = s.startBuilder
			}
			if why := start(q, kind, p.Session); why != "" {
				what := kind
				if p.Do == LoopBuild {
					what = "builder"
				}
				s.skipOnce(requestsTrack(q.Repository), key, fmt.Sprintf("not starting the %s of %s in %s: %s", what, q.Ref, q.Repository, why), s.track(requestsTrack(q.Repository)), nil)
				continue
			}
			s.emit("", Event{Kind: KindLoop, Loop: &lp})
		case LoopApprove:
			s.emit("", Event{Kind: KindLoop, Loop: &lp})
		case LoopFailed:
			lp.Failed, lp.Reason = p.Failed, p.Reason
			if s.emit("", Event{Kind: KindLoop, Loop: &lp}); s.halt != nil {
				return
			}
			s.endJudgment(q.Repository, p.Session)
			t := s.track(requestsTrack(q.Repository))
			s.escalate(requestsTrack(q.Repository), fmt.Sprintf("loop-failed:%s:%d", ciKey(q.Repository, q.Ref), s.st.Loops[ciKey(q.Repository, q.Ref)].Failures),
				fmt.Sprintf("%s in %s: %s. The rest of %s's requests go on; agentd loop retry %s %s takes the step again.",
					q.Ref, q.Repository, p.Reason, q.Repository, q.Repository, q.Ref), t, now)
		}
	}
	s.endFinished(now)
	s.startNext(now)
}

// placeKey is the key of where q stands at p: its phase, its head, its
// rounds and the steps taken for it, so any progress changes it, and a
// step that waits for a place keeps the phase of the step.
func placeKey(st *LogState, q loopRequest, p loopPlace) string {
	key := ciKey(q.Repository, q.Ref)
	L := st.Loops[key]
	phase := p.Phase
	if phase == PlaceWaitPlace {
		switch p.Do {
		case LoopJudge:
			phase = PlaceJudging
		case LoopBuild:
			phase = PlaceFixing
		default:
			phase = PlaceReviewing
		}
	}
	rounds, disposed := 0, false
	if c := st.Cases[q.Case]; c != nil && len(c.Rounds) > 0 {
		rounds, disposed = len(c.Rounds), c.Rounds[len(c.Rounds)-1].Dispositions != nil
	}
	return fmt.Sprintf("%s|%s|%d|%v|%d|%d|%d|%d", phase, st.CI[key].Head, rounds, disposed, L.ReviewRound, L.JudgeRound, L.FixRound, L.Failures)
}

// notePlace records where q stands when that changed, and tells the owner
// once, on its repository's requests track, when q has stood there for
// LoopStallAfter: what it waits on, since when, and what the owner can
// do. A wait the owner already has a card for (a deferred finding's
// decision), chose (a stopped loop) or was told of (a failed step) is
// not told again.
func (s *Supervisor) notePlace(q loopRequest, p loopPlace, now time.Time) {
	key := ciKey(q.Repository, q.Ref)
	L := s.st.Loops[key]
	pk := placeKey(s.st, q, p)
	if L.PlaceKey != pk {
		s.emit("", Event{Kind: KindLoop, Loop: &LoopPayload{Repository: q.Repository, Ref: q.Ref, Case: q.Case, Head: s.st.CI[key].Head, Step: LoopPlace, Place: pk, Session: p.Session, Round: p.Round, Reason: p.Reason}})
		return
	}
	if L.PlaceSince.IsZero() || now.Sub(L.PlaceSince) < LoopStallAfter || p.Entry != "" || L.Stopped || L.Failed != nil {
		return
	}
	text := fmt.Sprintf("%s in %s has been %s since %s with no progress; it waits on: %s.", q.Ref, q.Repository, p.Phase,
		L.PlaceSince.In(time.Local).Format("2006-01-02 15:04"), strings.TrimSuffix(p.Reason, "."))
	switch w := q.worker(); {
	case p.Phase == PlaceFixing && w != "":
		text += fmt.Sprintf(" Look at its work session %s.", w)
	case p.Session != "":
		text += fmt.Sprintf(" Look at %s.", p.Session)
	}
	text += fmt.Sprintf(" agentd loop stop %s %s leaves it alone.", q.Repository, q.Ref)
	s.escalate(requestsTrack(q.Repository), "loop-stall:"+key+":"+textHash(pk), text, s.track(requestsTrack(q.Repository)), now)
}

// followUpIssues opens, once each, the follow-up issue of every finding
// of q's latest round the owner answered issue on, naming the request,
// the finding and its paths, where the repository's delivery.allow holds
// issue; elsewhere, or when the text may not go to the forge, it tells
// the owner on the repository's console the issue to file, once.
func (s *Supervisor) followUpIssues(q loopRequest) {
	c := s.st.Cases[q.Case]
	if c == nil || len(c.Rounds) == 0 {
		return
	}
	r := &c.Rounds[len(c.Rounds)-1]
	for _, d := range c.deferred(s.st, r) {
		key := fmt.Sprintf("finding:%s:%s", q.Case, d.Finding.ID)
		if d.Answer != FindingIssue {
			continue
		}
		if n := s.st.IssuesOpened[key].Number; n > 0 {
			if s.noteFollowUp(q, d, n); s.halt != nil {
				return
			}
			continue
		}
		title := cutUTF8(oneLine(fmt.Sprintf("Follow-up of %s: %s", q.Ref, d.Finding.Title), workTitle), workTitle)
		paths := "none named"
		if len(d.Finding.Paths) > 0 {
			paths = strings.Join(d.Finding.Paths, ", ")
		}
		body := fmt.Sprintf("_Opened by agentd: the owner answered issue on finding %s of round %d of %s, which its judge deferred, so %s merges without it._\n\n%s\n\nPaths: %s",
			d.Finding.ID, r.N, q.Ref, q.Ref, d.Finding.Consequence, paths)
		if d.Finding.Suggestion != "" {
			body += "\n\nSuggested: " + d.Finding.Suggestion
		}
		why := ""
		switch err := s.forge.allowed(q.Repository, ActIssue); {
		case err != nil:
			why = err.Error() + " (delivery.allow lacks issue)"
		case s.st.IssuesOpened[key].Unsure:
			why = "an earlier open of it has no recorded outcome, and agentd never opens it twice"
		case s.confidentialMatch(title, body) > 0:
			why = "its text matches a confidential pattern"
		case s.namedInTitle(q.Repository, title) != "":
			why = fmt.Sprintf("its title names %q, a session or another repository", s.namedInTitle(q.Repository, title))
		}
		if why == "" {
			a := &ActPayload{Repository: q.Repository, Key: key, Message: title}
			s.act("", ActIssue, a, func() error {
				n, err := s.forge.OpenIssue(q.Repository, title, body)
				if err == nil {
					a.Ref = "#" + strconv.Itoa(n)
				}
				return err
			})
			if s.halt != nil {
				return
			}
			if n := s.st.IssuesOpened[key].Number; n > 0 {
				if s.noteFollowUp(q, d, n); s.halt != nil {
					return
				}
			}
			continue
		}
		text := fmt.Sprintf("%s in %s: you answered issue on finding %s of round %d, but agentd opened no issue: %s. File it yourself: %q, with: %s",
			q.Ref, q.Repository, d.Finding.ID, r.N, why, title, strings.ReplaceAll(body, "\n\n", " "))
		if s.tellRequests(q, key, text, ActIssue); s.halt != nil {
			return
		}
	}
}

// tellRequests tells the owner text on q's repository's console, once by
// key, and skips the action under key on the requests track.
func (s *Supervisor) tellRequests(q loopRequest, key, text, action string) {
	t := s.track(requestsTrack(q.Repository))
	if t.Skipped[key] {
		return
	}
	if s.skipOnce(requestsTrack(q.Repository), key, cutUTF8(text, 2000), t, &SkipPayload{Action: action, Repository: q.Repository}); s.halt != nil {
		return
	}
	m := &MessagePayload{ID: "F" + shortHash(HashPane(key))[:8], Console: s.cfg.RepositoryConsole(q.Repository), Kind: "info", From: "agentd", Text: text}
	if i := s.confidentialMatch(text); i > 0 {
		m.Text, m.Withheld = "", i
	}
	s.emit("", Event{Kind: KindMessage, Mode: ModeShared, Message: m})
}

// noteFollowUp names on q, once, the follow-up issue n agentd opened for
// its deferred finding d, where delivery.allow has comment (#76).
func (s *Supervisor) noteFollowUp(q loopRequest, d deferral, n int) {
	key := fmt.Sprintf("followup-note:%s:%s", q.Case, d.Finding.ID)
	t := s.track(requestsTrack(q.Repository))
	if _, done := s.st.Commented[key]; done || t.Skipped[key] || s.forge.allowed(q.Repository, ActComment) != nil {
		return
	}
	body := noMentions(fmt.Sprintf("_Posted by agentd:_ the owner answered issue on finding %s, %q, which its judge deferred: agentd opened #%d to follow it up, and %s goes on without it.",
		d.Finding.ID, d.Finding.Title, n, q.Ref))
	if s.confidentialMatch(body) > 0 {
		return
	}
	a := &ActPayload{Repository: q.Repository, Ref: q.Ref, Key: key, Message: body}
	if err := s.act("", ActComment, a, func() error { return s.forge.CommentAllowed(q.Repository, q.Ref, body) }); err != nil && s.halt == nil {
		s.skipOnce(requestsTrack(q.Repository), key, fmt.Sprintf("not naming follow-up #%d on %s: %v", n, q.Ref, err), t, &SkipPayload{Action: ActComment, Repository: q.Repository})
	}
}

// askAuthor asks the author of q, a request no session delivered or
// continues, on q, once a round, to fix each finding of its latest round
// the owner answered fix on, with the decision's question and the owner's
// words, and push, while nothing was pushed since the round needed fixing
// and no builder fixes it, where delivery.allow has comment; elsewhere, or
// when the text may not go to the forge, it tells the owner on the
// repository's console, once (#76).
func (s *Supervisor) askAuthor(q loopRequest) {
	c := s.st.Cases[q.Case]
	if q.worker() != "" || c == nil || len(c.Rounds) == 0 {
		return
	}
	r := &c.Rounds[len(c.Rounds)-1]
	ci, L := s.st.CI[ciKey(q.Repository, q.Ref)], s.st.Loops[ciKey(q.Repository, q.Ref)]
	// Asked while nothing was pushed since the round needed fixing: a
	// head pushed before is no fix (#113).
	if ci.Head == "" || ci.Head != L.ReviewHead && ci.HeadSince.After(fixDueAt(c, s.st, r)) {
		return
	}
	// A builder fixes it, so its author is not asked (#113).
	if _, why := builderOf(s.cfg, s.st, q, ci); why == "" && L.FixRound < r.N {
		return
	}
	var asks []string
	for _, d := range c.deferred(s.st, r) {
		if d.Answer != FindingFix {
			continue
		}
		line := fmt.Sprintf("- %s, %s: %s", d.Finding.ID, d.Finding.Title, d.Finding.Consequence)
		if d.Decision != nil {
			line += " Asked: " + d.Decision.Question
		}
		if d.Words != "" {
			line += " The owner: " + d.Words
		}
		asks = append(asks, oneLine(line, 2000))
	}
	key := fmt.Sprintf("author-fix:%s:%d", q.Case, r.N)
	t := s.track(requestsTrack(q.Repository))
	if _, done := s.st.Commented[key]; len(asks) == 0 || done || t.Skipped[key] {
		return
	}
	author := ci.Author
	if author == "" {
		author = "author"
	}
	body := noMentions(fmt.Sprintf("@%s: _posted by agentd:_ the owner asks you to fix these findings of review round %d of %s and push the fix; agentd reviews the new head.\n\n%s",
		author, r.N, q.Ref, strings.Join(asks, "\n")))
	why := ""
	switch err := s.forge.allowed(q.Repository, ActComment); {
	case err != nil:
		why = err.Error() + " (delivery.allow lacks comment)"
	case s.confidentialMatch(body) > 0:
		why = "its text matches a confidential pattern"
	}
	if why == "" {
		a := &ActPayload{Repository: q.Repository, Ref: q.Ref, Key: key, Message: body}
		err := s.act("", ActComment, a, func() error { return s.forge.CommentAllowed(q.Repository, q.Ref, body) })
		if err == nil || s.halt != nil {
			return
		}
		why = err.Error()
	}
	s.tellRequests(q, key, fmt.Sprintf("%s in %s: you answered fix on round %d, but agentd did not ask its author %s to push the fix: %s. Ask them yourself: %s",
		q.Ref, q.Repository, r.N, author, why, strings.ReplaceAll(body, "\n", " ")), ActComment)
}

// yieldPlace ends the oldest holder of the place step p of q waits for
// that may yield it, once the step has waited sessions.yield_after, and
// tells the repository's console which and why (#71). Off by default.
func (s *Supervisor) yieldPlace(q loopRequest, p loopPlace, kind string, now time.Time) {
	rules, _ := effectivePolicy(s.cfg, s.st, q.Repository)
	L := s.st.Loops[ciKey(q.Repository, q.Ref)]
	after := rules.Sessions.YieldAfter.Duration
	if after <= 0 || L.WaitSince.IsZero() || now.Sub(L.WaitSince) < after {
		return
	}
	w := placeWaitOf(s.cfg, s.st, q.Repository)
	var cands []string
	for _, n := range w.Held {
		if w.Idle[n] && neverYields(s.st, w, n, now) == "" {
			cands = append(cands, n)
		}
	}
	if len(cands) == 0 {
		return
	}
	sort.SliceStable(cands, func(i, j int) bool { return s.st.StartedAt[cands[i]].Before(s.st.StartedAt[cands[j]]) })
	c := cands[0]
	why := fmt.Sprintf("agentd paused %s, a work session that is idle past its nudges and holds no owner item, to give its place to the %s of round %d of %s, which waited %s for a place under %s's sessions.max (%d), past sessions.yield_after (%s); its workdir and worktree stay, and a start of its branch takes it up again.",
		c, kind, p.Round, q.Ref, now.Sub(L.WaitSince).Round(time.Minute), q.Repository, w.Max, after)
	if s.emit(c, Event{Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: newIntentID(), Action: SessionEnd, Repository: q.Repository, By: "agentd", Why: why}}); s.halt != nil {
		return
	}
	m := &MessagePayload{ID: "Y" + shortHash(HashPane(c + "\n" + p.Session))[:8], Console: s.cfg.RepositoryConsole(q.Repository), Kind: "info", From: "agentd", Text: why}
	if i := s.confidentialMatch(why); i > 0 {
		m.Text, m.Withheld = "", i
	}
	if s.emit("", Event{Kind: KindMessage, Mode: ModeShared, Message: m}); s.halt != nil {
		return
	}
	s.refreshRuntime()
}

// endFinished ends each work session agentd started in a looped
// repository once every request it delivered is merged or closed, and
// each reviewer or judge whose request left the loop, so its room under
// sessions.max goes to the next case and the judgment sessions.
func (s *Supervisor) endFinished(now time.Time) {
	current := map[string]bool{}
	for _, q := range openLoopRequests(s.cfg, s.st, now) {
		if q.Out == "" || q.Out == LoopOutUnknown {
			current[q.judgment(KindReviewer)], current[q.judgment(KindJudge)] = true, true
		}
	}
	for _, name := range sortedKeys(s.st.Runtime) {
		p := s.st.Runtime[name]
		t := s.st.Tracks[name]
		if (p.Kind == KindReviewer || p.Kind == KindJudge) && p.By == "agentd" && !current[name] && !s.shadow {
			s.endJudgment(p.Repository, name)
			continue
		}
		if p.Kind != KindWork || !looped(s.cfg.Repositories[p.Repository]) || t == nil || len(t.Deliveries) == 0 || s.shadow {
			continue
		}
		open := false
		for _, d := range t.Deliveries {
			r, ok := s.st.CI[ciKey(p.Repository, d.Ref)]
			open = open || !ok || r.State != CIMerged && r.State != CIClosed
		}
		if !open {
			s.emit(name, Event{Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: newIntentID(), Action: SessionEnd, Repository: p.Repository, By: "agentd"}})
		}
	}
}

// startJudgment records the start of a reviewer or judge for q under the
// name the loop knows it by, and says why not when it could not.
func (s *Supervisor) startJudgment(q loopRequest, kind, name string) string {
	issue := 0
	if !q.Outside {
		issue = s.cfg.Sessions[q.Session].Issue
	}
	p := RuntimePayload{Kind: kind, Branch: q.Branch, Issue: issue, Head: s.st.CI[ciKey(q.Repository, q.Ref)].Head}
	if q.Outside {
		p.Request = q.Ref
	}
	return s.startRuntime(q.Repository, name, p)
}

// startBuilder records the start of the builder of q, a work session on
// its source branch serving the request, under the name the loop knows
// it by, and says why not when it could not (#113). Its facts carry the
// request's rounds, as a continuer's fix round's do, and its delivery
// pushes to the request.
func (s *Supervisor) startBuilder(q loopRequest, _ string, name string) string {
	branch, why := builderOf(s.cfg, s.st, q, s.st.CI[ciKey(q.Repository, q.Ref)])
	if why != "" {
		return why
	}
	return s.startRuntime(q.Repository, name, RuntimePayload{Kind: KindWork, Branch: branch, Request: q.Ref})
}

// startRuntime records agentd's start of a session of repo, placed as the
// repository's policy says, and says why not when it holds no room or
// another start of the name holds.
func (s *Supervisor) startRuntime(repo, name string, p RuntimePayload) string {
	rules, _ := effectivePolicy(s.cfg, s.st, repo)
	if _, ok := s.st.Runtime[name]; ok {
		return "it is running already"
	}
	if c, ok := s.cfg.Sessions[name]; ok && !c.Runtime {
		return "a configured session has the name"
	}
	// Nothing starts on what the owner's laptop holds (W8510403e).
	if p.Kind != KindChat {
		if why := s.laptopWait(repo, name, p, nil); why != "" {
			return why
		}
	}
	p.ID, p.Action, p.Repository, p.Max, p.By = newIntentID(), SessionStart, repo, rules.Sessions.Max, "agentd"
	if sp := s.cfg.Repositories[repo].Sessions; sp != nil {
		p.Host = sp.Host
	}
	if p.Host != "" && len(rules.Sessions.Accounts) == 0 {
		return repo + " places its sessions on " + p.Host + " and names no account for them"
	}
	// At its max, a finished session is ended for room (#68), once
	// nothing else can refuse the start.
	if n := len(sessionsOf(s.st.Runtime, repo)); n >= rules.Sessions.Max && p.Kind != KindChat && !s.makeRoom(repo, name, rules.Sessions.Max) {
		if s.halt != nil {
			return s.halt.Error()
		}
		return placeWaitOf(s.cfg, s.st, repo).text()
	}
	switch {
	case len(rules.Sessions.Fallback) > 0 && p.Host == "":
		p.Place = true
	case len(rules.Sessions.Accounts) > 0:
		p.Account = rules.Sessions.Accounts[0]
	}
	if s.emit(name, Event{Kind: KindSession, Mode: ModeShared, Runtime: &p}); s.halt != nil {
		return s.halt.Error()
	}
	if got, ok := s.st.Runtime[name]; !ok || got.ID != p.ID {
		return "another start came first"
	}
	return ""
}

// endJudgment records the end of a reviewer or judge agentd started.
func (s *Supervisor) endJudgment(repo, name string) {
	if s.shadow {
		return
	}
	if _, ok := s.st.Runtime[name]; ok {
		s.emit(name, Event{Kind: KindSession, Mode: ModeShared, Runtime: &RuntimePayload{ID: newIntentID(), Action: SessionEnd, Repository: repo, By: "agentd"}})
	}
}

// fixHold is what the relaunch of q's work session for a fix round waits
// on, as the state has it, or "" when fixRound relaunches it at its next
// pass.
func fixHold(st *LogState, q loopRequest) string {
	name := q.worker()
	t := st.Tracks[name]
	if t == nil {
		return fmt.Sprintf("its work session %s is not running", name)
	}
	return fixHoldOf(name, t, t.State, q)
}

// fixHoldOf is what the relaunch of work session name, at state, for q's
// fix round waits on, or "": the one test fixRound and fixHold share.
// A laptop hold or a launch that fails is told by fixRound's skip.
func fixHoldOf(name string, t *Track, state State, q loopRequest) string {
	switch {
	case t == nil:
		return fmt.Sprintf("its work session %s is not running", name)
	case t.Limited:
		return fmt.Sprintf("%s is rate-limited", name)
	case state != Done && state != Idle:
		return fmt.Sprintf("%s is %s, not done or idle", name, stateWords(state))
	case !q.Outside && t.Delivered[q.Delivered] == "":
		return fmt.Sprintf("%s has not delivered the request", name)
	}
	return ""
}

// stateWords is state as a fix round's hold names it.
func stateWords(state State) string {
	if state == "" {
		return "not yet observed"
	}
	return string(state)
}

// fixRound relaunches a work session that is done, or idle, for the round
// whose adopted findings its request waits on, and says whether it did.
// The session keeps its branch; its STATUS.md loses its DONE and its
// facts carry the rounds, so its next delivery moves the request's head.
func (s *Supervisor) fixRound(name string, sess Session, t *Track, ev Evidence, state State) bool {
	for _, q := range loopRequests(s.cfg, s.st, s.clock.Now()) {
		if q.worker() != name || fixHoldOf(name, t, state, q) != "" {
			continue
		}
		p := placeOf(s.cfg, s.st, q, s.clock.Now())
		if p.Do != LoopFix {
			continue
		}
		rp := s.st.Runtime[name]
		rp.Request = q.Ref
		var files []string
		if s.st.Coord != nil {
			files = s.st.Coord.Files[filesKey(q.Repository, q.Ref)].Files
		}
		if why := s.laptopWait(q.Repository, name, rp, unionPaths(files, s.worktreeFor(name, rp))); why != "" {
			s.skipOnce(name, "laptop:"+name+":"+q.Ref, "not starting a fix round: "+why, t, &SkipPayload{Repository: q.Repository})
			return false
		}
		// A session that continues a request it did not deliver has the
		// request's rounds in its facts, not its own case's. It goes on
		// the account placement picks now (#117).
		sess, settle := s.follow(name, sess, s.clock.Now())
		with := sess
		if q.Outside {
			with.Request = q.Ref
		}
		id := newSessionID()
		cmd, facts := s.launchCommandWith(name, with, t, id, "fix-round", nil)
		line, err := s.launchLine(sess, cmd)
		if err != nil {
			s.skipOnce(name, "account:"+name, "not starting a fix round: "+err.Error(), t, &SkipPayload{Account: sess.Account})
			return false
		}
		status := filepath.Join(sess.Workdir, "STATUS.md")
		err = s.act(name, ActFixRound, &ActPayload{Key: fmt.Sprintf("fix-round:%s:%s:%d", name, q.Ref, p.Round), Cwd: sess.Cwd, Respawn: ev.PaneDead, Account: sess.Account,
			Command: line, Model: launchModel(sessionModel(s.cfg, s.st, name, with)), Transcript: id, Repository: q.Repository, Ref: q.Ref, Head: p.Head, Delivered: q.Delivered}, func() error {
			if b, err := os.ReadFile(status); err == nil && ParseStatus(string(b)).Done {
				if err := writeAtomic(status, []byte(undone(string(b)))); err != nil {
					return err
				}
			}
			switch {
			case ev.Alive:
				return s.tmux.Replace(name, sess.Cwd, line)
			case ev.PaneDead:
				return s.tmux.Respawn(name, sess.Cwd, line)
			}
			return s.tmux.NewSession(name, sess.Cwd, line, s.cfg.Policies.Restart.Width, s.cfg.Policies.Restart.Height)
		})
		if err != nil || s.halt != nil {
			return false
		}
		s.emit("", Event{Kind: KindLoop, Loop: &LoopPayload{Repository: q.Repository, Ref: q.Ref, Case: q.Case, Head: p.Head, Step: LoopFix, Session: name, Round: p.Round}})
		if s.shadow {
			return false
		}
		settle()
		s.notePack(name, sess, facts)
		return true
	}
	return false
}

// startNext starts a work session, one a pass, on the top-ranked case the
// owner queued in a looped repository with room under its max, less one
// place kept for judgment sessions: pinned, or
// in a repository the week's priorities list; not started, not reserved
// and with no session.
func (s *Supervisor) startNext(now time.Time) {
	room := map[string]string{} // repository key to its name
	full := map[string]string{} // those one place short, which a finished session may give (#68)
	for _, name := range sortedKeys(s.cfg.Repositories) {
		repo := s.cfg.Repositories[name]
		rules, _ := effectivePolicy(s.cfg, s.st, name)
		// One place is kept for the judgment sessions the work asks for.
		switch n := len(sessionsOf(s.st.Runtime, name)); {
		case !looped(repo):
		case n+1 < rules.Sessions.Max:
			room[repoKey(repo.Forge, repo.Project)] = name
		case n+1 == rules.Sessions.Max:
			full[repoKey(repo.Forge, repo.Project)] = name
		}
	}
	if len(room) == 0 && len(full) == 0 || s.shadow {
		return
	}
	pr, err := LoadPriorities(s.cfg.Tracking.Priorities, s.work.ignored)
	if err != nil {
		name := room[sortedKeys(room)[0]]
		s.skipOnce(requestsTrack(name), "loop-priorities:"+err.Error(), "not starting queued cases: "+err.Error(), s.track(requestsTrack(name)), nil)
		return
	}
	if pr == nil {
		return
	}
	cs := CasesFrom(s.cfg, s.st)
	RankCases(cs, pr)
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].Rank < cs[j].Rank })
	for _, c := range cs {
		name, ok := room[c.Repository]
		short, isFull := full[c.Repository]
		it := s.st.Items[c.ID]
		if !ok && !isFull || !c.Pinned && c.Priority == 0 || c.State != CaseNotStarted || len(c.Sessions) > 0 || it == nil || it.Kind != ItemIssue {
			continue
		}
		if !ok {
			name = short
		}
		rules, _ := effectivePolicy(s.cfg, s.st, name)
		if rules.Scope.Reserved.matches(c.Issue, nil) {
			continue
		}
		branch := fmt.Sprintf("issue-%d", c.Issue)
		session := runtimeName(name, branch, KindWork)
		// One place short: a finished session gives its place, or the
		// case waits.
		if !ok && !s.makeRoom(name, session, rules.Sessions.Max) {
			if s.halt != nil {
				return
			}
			continue
		}
		if why := s.startRuntime(name, session, RuntimePayload{Kind: KindWork, Branch: branch, Issue: c.Issue}); why != "" {
			s.skipOnce(requestsTrack(name), "loop-start:"+c.ID, fmt.Sprintf("not starting %s: %s", c.ID, why), s.track(requestsTrack(name)), nil)
			continue
		}
		return
	}
}

// RetryLoop is the owner's record that a request's failed step is taken
// again: agentd loop retry REPO REF.
func RetryLoop(cfg *Config, log *Log, events []Event, now time.Time, repo, ref string) error {
	return LoopStep(cfg, log, events, now, repo, ref, LoopRetry)
}

// LoopStep records the owner's word on request ref of repo's loop, from
// the log's events, as `agentd loop retry|skip|stop` does.
func LoopStep(cfg *Config, log *Log, events []Event, now time.Time, repo, ref, step string) error {
	return ownerLoop(cfg, NewLogState(cfg, ModeLive).Fold(events), log, now, repo, ref, step)
}

// ownerLoop records the owner's word on a request's loop, read from st:
// retry takes a failed step again, a skipped review again, or a stopped
// request up again; skip takes a failed review as clean, so the request
// goes on as converged; stop leaves the request alone until a retry. The
// command line and the page's card both write through it.
func ownerLoop(cfg *Config, st *LogState, log *Log, now time.Time, repo, ref, step string) error {
	if _, ok := cfg.Repositories[repo]; !ok {
		return fmt.Errorf("no repository %q is configured", repo)
	}
	if !requestRef.MatchString(ref) {
		return fmt.Errorf("request %q is not a reference such as !12 or #12", ref)
	}
	L := st.Loops[ciKey(repo, ref)]
	switch step {
	case LoopRetry:
		if L.Failed == nil && !L.Stopped && L.Skipped == 0 {
			return fmt.Errorf("request %s in %s has no failed step to retry, nor is it stopped or skipped", ref, repo)
		}
	case LoopSkip:
		if L.Stopped || L.Failed == nil || L.Failed.Failed != LoopReview {
			return fmt.Errorf("request %s in %s has no failed review to skip", ref, repo)
		}
	case LoopStop:
		if L.Stopped {
			return fmt.Errorf("the loop on request %s in %s is stopped already", ref, repo)
		}
	default:
		return fmt.Errorf("a loop step is %s, %s or %s, not %q", LoopRetry, LoopSkip, LoopStop, step)
	}
	return log.Append(Event{V: EventVersion, Time: now, Kind: KindLoop, Mode: ModeOwner, Loop: &LoopPayload{Repository: repo, Ref: ref, Step: step}})
}

// entryLoop is the entry id prefix of a request the loop waits on the
// owner for: l:REF.
const entryLoop = "l:"

// loopOptions are the owner's words a request at PlaceOwner takes now,
// each with what it does.
func loopOptions(L LoopRecord) []LevelOption {
	var out []LevelOption
	switch {
	case L.Stopped:
		out = append(out, LevelOption{Key: LoopRetry, Label: "take it up again", Consequence: "the loop takes the request up where it stopped"})
	case L.Failed != nil:
		out = append(out, LevelOption{Key: LoopRetry, Label: "retry the step", Consequence: "the loop takes the failed step again"})
	case L.Skipped > 0:
		out = append(out, LevelOption{Key: LoopRetry, Label: "review it", Consequence: "the skipped review is due again"})
	}
	if !L.Stopped && L.Failed != nil && L.Failed.Failed == LoopReview {
		out = append(out, LevelOption{Key: LoopSkip, Label: "skip to judging", Consequence: fmt.Sprintf("round %d counts as reviewed with no findings; the request goes on as converged: CI, then the merge by policy", L.Failed.Round)})
	}
	if !L.Stopped {
		out = append(out, LevelOption{Key: LoopStop, Label: "stop", Consequence: "the loop leaves the request alone until you retry it"})
	}
	return out
}

// ReviewFact is the request a reviewer or judge agentd started serves:
// the head to review, which it checks out itself, and its target.
type ReviewFact struct {
	Request string `json:"request"`
	URL     string `json:"url,omitempty"`
	Head    string `json:"head"`
	Target  string `json:"target,omitempty"`
}

// reviewFact is the request the judgment session name serves, or nil. A
// request held for an unknown update keeps its judgment sessions, so
// they keep their fact.
func (s *Supervisor) reviewFact(name string) *ReviewFact {
	for _, q := range openLoopRequests(s.cfg, s.st, s.clock.Now()) {
		if q.Out != "" && q.Out != LoopOutUnknown || q.judgment(KindReviewer) != name && q.judgment(KindJudge) != name {
			continue
		}
		// The head the step was recorded for, which its round is
		// credited to, even when the request moved since.
		r := s.st.CI[ciKey(q.Repository, q.Ref)]
		head := r.Head
		if p, ok := s.st.Runtime[name]; ok && p.Head != "" {
			head = p.Head
		}
		return &ReviewFact{Request: q.Ref, URL: r.URL, Head: head, Target: r.Target}
	}
	return nil
}
