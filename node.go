package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

// Node and hub (#29; #4 §2, #6). agentd runs on every machine as a node
// that watches its own clones, and one machine runs the hub, which holds
// the event log and the policy. Not every machine can reach every other,
// but every node can reach the hub, so the node asks: on each tick it
// sends the hub its new events, numbered per host, and the hub's answer is
// the node interface, what the node is to watch and the commands the hub's
// record allows. A node acts on nothing else, and on a command only once
// it has checked it is safe: it creates what is missing and never deletes,
// resets, pulls, rebases, moves or changes remotes. A host that stops
// reporting shows as unknown, with what it last reported.

// HubConfig is the hub: the one IP address it listens on, on the private
// network; how long a host may be silent before it shows as unknown; and
// how long after a failed clone the hub asks for it again.
type HubConfig struct {
	Address     string   `json:"address"`
	SilentAfter Duration `json:"silent_after"`
	RetryAfter  Duration `json:"retry_after"`
	// Errands (#95): Inbox is where documents from nodes land, Spool
	// where documents for nodes wait, Socket where agentd send and agentd
	// prompt reach the hub on its machine.
	Inbox  string `json:"inbox,omitempty"`
	Spool  string `json:"spool,omitempty"`
	Socket string `json:"socket,omitempty"`
}

// HostConfig is a machine a node runs on. TokenFile holds the token that
// node authenticates with, its own: the hub knows the host from its token,
// so one node cannot report as another.
type HostConfig struct {
	TokenFile string `json:"token_file"`
	// Observe marks a host agentd only watches, such as the owner's
	// laptop: the hub sends it no clone, session or deploy command, and
	// placement never chooses it.
	Observe bool `json:"observe,omitempty"`
	// Owner marks the machine the owner works at, one host at most:
	// owner_machine_prompt runs its prompts there.
	Owner bool `json:"owner,omitempty"`
}

// NodeConfig is this machine's node: its host name, the hub's URL, its
// token file, the root its clones are laid out under (#4 §2:
// ReposRoot/<forge host>/<project>), how often it reports, and the paths
// inside a checkout that mean it holds open methodology state.
type NodeConfig struct {
	Name      string   `json:"name"`
	Hub       string   `json:"hub"`
	TokenFile string   `json:"token_file"`
	ReposRoot string   `json:"repos_root"`
	Every     Duration `json:"every"`
	OpenState []string `json:"open_state"`
	// CloneTimeout bounds one clone, which takes longer than a scan.
	CloneTimeout Duration `json:"clone_timeout"`
	// Sessions the hub places here (#15): each in SessionsRoot/NAME, run
	// by Launch ({brief}, {status} and {model} filled in) under one of
	// Accounts, the accounts logged in on this host.
	SessionsRoot string             `json:"sessions_root"`
	Launch       []string           `json:"launch"`
	Accounts     map[string]Account `json:"accounts"`
	// Deploy names the release targets, as repository/target, whose
	// steps the node may run; SSH the hosts it holds ssh access to (#67).
	Deploy []string `json:"deploy,omitempty"`
	SSH    []string `json:"ssh,omitempty"`
	// Observe makes the node report only: it refuses every command,
	// whatever the hub sends, so it never changes a checkout.
	Observe bool `json:"observe,omitempty"`
	// MoreRoots are other roots laid out as ReposRoot is, such as
	// ~/go/src, scanned for the same repositories.
	MoreRoots []string `json:"more_roots,omitempty"`
	// Errands lets the hub hand this node documents and prompts (#95),
	// observe or not. Documents land in Inbox; a prompt runs Prompt
	// (default DefaultPromptCommand), the model and text after it.
	Errands bool     `json:"errands,omitempty"`
	Inbox   string   `json:"inbox,omitempty"`
	Prompt  []string `json:"prompt,omitempty"`
	// Terminal says whether, and into what, the node opens terminal
	// windows on its desktop (Wcace1380); unset, it opens any.
	Terminal *NodeTerminalConfig `json:"terminal,omitempty"`
}

// Hub and node defaults.
const (
	DefaultSilentAfter  = 10 * time.Minute
	DefaultRetryAfter   = 30 * time.Minute
	DefaultNodeEvery    = time.Minute
	DefaultCloneTimeout = 30 * time.Minute
	nodeReportPath      = "/v1/report"
	nodeBodyMax         = 1 << 20
)

// KindNode is a node's event, as the hub appended it.
const KindNode = "node"

// NodePayload is one event a node sent: its host, its number in the
// host's sequence, the node's time, and either a report or a command's
// result.
type NodePayload struct {
	Host   string      `json:"host"`
	Seq    int64       `json:"seq"`
	At     time.Time   `json:"at"`
	Report *NodeReport `json:"report,omitempty"`
	Result *NodeResult `json:"result,omitempty"`
}

// NodeReport is the state of the clones a node watches, as it scanned them.
type NodeReport struct {
	Clones   []CloneState `json:"clones"`
	Sessions []TmuxState  `json:"sessions,omitempty"`
	// Claude are the Claude Code sessions running on the machine, each
	// by the clone or worktree it runs in; ClaudeError why they could not
	// be read.
	Claude      []ClaudeSession `json:"claude,omitempty"`
	ClaudeError string          `json:"claude_error,omitempty"`
	// Same says the node found everything as in its last report the hub
	// holds, and sends nothing else: the host is seen, and the log does
	// not grow by a whole report a tick.
	Same bool `json:"same,omitempty"`
}

// reportHash is what a report says, for Same.
func reportHash(r *NodeReport) string {
	b, _ := json.Marshal(r)
	return shortHash(HashPane(string(b)))
}

// ClaudeSession is a Claude Code process on a node: the repository whose
// clone or worktree it runs in, the path there relative to the root it
// was found under, its branch, and the worktree's changed paths when it
// is not the clone itself. One that runs outside every watched clone is
// Outside, and its directory is not reported.
type ClaudeSession struct {
	Repository string   `json:"repository,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Changed    []string `json:"changed,omitempty"`
	Outside    bool     `json:"outside,omitempty"`
}

// LocalBranch is a local branch the forge has no branch of, as origin was
// last fetched: its head and the paths it changes against the target.
type LocalBranch struct {
	Name  string   `json:"name"`
	Head  string   `json:"head,omitempty"`
	Paths []string `json:"paths,omitempty"`
	// OnForge marks a branch the forge has, with commits it lacks: its
	// paths are those commits'. NoBase says its paths could not be read
	// (no origin/target as last fetched): it may hold anything.
	OnForge bool `json:"on_forge,omitempty"`
	NoBase  bool `json:"no_base,omitempty"`
}

// CloneState is one watched clone. Path is relative to the node's repos
// root. A path that exists but is no git checkout is Exists without Git.
// Ahead and Behind count against the branch's upstream, when it has one.
// OpenState names the open-state paths the checkout holds.
type CloneState struct {
	Repository string   `json:"repository"`
	Path       string   `json:"path"`
	Exists     bool     `json:"exists"`
	Git        bool     `json:"git,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Head       string   `json:"head,omitempty"`
	Dirty      int      `json:"dirty,omitempty"`
	Stashes    int      `json:"stashes,omitempty"`
	Upstream   bool     `json:"upstream,omitempty"`
	Ahead      int      `json:"ahead,omitempty"`
	Behind     int      `json:"behind,omitempty"`
	OpenState  []string `json:"open_state,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Root is the extra root the clone was found under, "" for the repos
	// root. Changed are the paths it holds changes on, staged, unstaged
	// and untracked but not ignored; Unpushed the paths its branch's
	// commits change that its upstream does not have; Local its branches
	// the forge has none of. Truncated says paths were left out past
	// nodePathsMax. Paths only: a node never reads a file.
	Root      string        `json:"root,omitempty"`
	Changed   []string      `json:"changed,omitempty"`
	Unpushed  []string      `json:"unpushed,omitempty"`
	Local     []LocalBranch `json:"local,omitempty"`
	Truncated bool          `json:"truncated,omitempty"`
	// Pushed are its local branches the forge has with nothing unpushed,
	// as origin was last fetched.
	Pushed []string `json:"pushed,omitempty"`
}

// nodePathsMax bounds the paths one clone reports, so a report stays
// under nodeBodyMax.
const nodePathsMax = 500

// TmuxState is whether a session the hub placed here is running.
type TmuxState struct {
	Name  string `json:"name"`
	Alive bool   `json:"alive"`
	Error string `json:"error,omitempty"`
}

// NodeResult is what a node did with one command.
type NodeResult struct {
	Command    string `json:"command"`
	Action     string `json:"action"`
	Session    string `json:"session,omitempty"`
	Repository string `json:"repository"`
	Path       string `json:"path"`
	Outcome    string `json:"outcome"`
	Error      string `json:"error,omitempty"`
	// Deploy is a release step's result (#67).
	Deploy *DeployStepResult `json:"deploy,omitempty"`
}

// Node command actions and outcomes.
const (
	NodeClone        = "clone"
	NodeSessionStart = "session-start"
	NodeSessionStop  = "session-stop"
	NodeDone         = "done"
	NodeRefused      = "refused" // the node's own check declined it
	NodeFailed       = "failed"
)

// nodeRequest is a node's report to the hub: its events, oldest first.
// One with no events asks only for the hub's answer.
type nodeRequest struct {
	Host   string        `json:"host"`
	Events []NodePayload `json:"events"`
}

// nodeReply is the hub's answer: the last of the host's events it holds,
// the clones the host is to watch, and the commands its record allows.
type nodeReply struct {
	Acked    int64         `json:"acked"`
	Watch    []NodeWatch   `json:"watch"`
	Sessions []string      `json:"sessions,omitempty"`
	Commands []NodeCommand `json:"commands"`
	Error    string        `json:"error,omitempty"`
}

// NodeWatch is a clone a node watches: a repository and its layout path.
type NodeWatch struct {
	Repository string `json:"repository"`
	Path       string `json:"path"`
	// Target is the branch the repository's requests go to, which a
	// local branch's paths are read against.
	Target string `json:"target,omitempty"`
}

// NodeCommand is something the hub's record allows a node to do.
type NodeCommand struct {
	ID         string `json:"id"`
	Action     string `json:"action"`
	Repository string `json:"repository"`
	Path       string `json:"path"`
	URL        string `json:"url,omitempty"`
	// A session's start: its name, the start it is, what it works on and
	// the account it runs under; a stop names the session alone.
	Session string `json:"session,omitempty"`
	Start   string `json:"start,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Target  string `json:"target,omitempty"`
	Issue   int    `json:"issue,omitempty"`
	Account string `json:"account,omitempty"`
	Model   string `json:"model,omitempty"`
	// Deploy is a release's step (#67).
	Deploy *DeployStepCommand `json:"deploy,omitempty"`
}

func (p *NodePayload) check() error {
	if p.Host == "" || p.Seq < 1 || (p.Report == nil) == (p.Result == nil) {
		return errors.New("a node event names its host and a sequence number from 1, and carries a report or a result")
	}
	return nil
}

// layoutPath is where a repository's clone lives under a repos root: its
// forge host, then its project path (#4 §2).
func layoutPath(r Repository) string { return r.Host + "/" + r.Project }

// watchList is what host is to watch: every repository whose clone_on
// names it, by name.
func watchList(cfg *Config, host string) []NodeWatch {
	var out []NodeWatch
	for _, name := range sortedKeys(cfg.Repositories) {
		r := cfg.Repositories[name]
		for _, h := range r.CloneOn {
			if h == host {
				out = append(out, NodeWatch{Repository: name, Path: layoutPath(r), Target: repoTarget(r)})
				break
			}
		}
	}
	return out
}

// repoTarget is the branch r's requests go to: its sessions' target, else
// main.
func repoTarget(r Repository) string {
	if r.Sessions != nil && r.Sessions.Target != "" {
		return r.Sessions.Target
	}
	return "main"
}

// NodeRecord is the hub's record of one host, folded from its events.
type NodeRecord struct {
	Host   string
	Seq    int64
	LastAt time.Time // the hub's time of the host's last event
	// ReportAt is the hub's time of the host's latest report.
	ReportAt time.Time
	// ReportSeq is the number of the latest report, which Clones are.
	ReportSeq int64
	Clones    map[string]CloneState
	// Tried is when each repository's last clone that was not done
	// came back, by the hub's time.
	Tried map[string]time.Time
	// Sessions are the placed sessions the latest report names, by name.
	Sessions map[string]TmuxState
	// Done are the session commands done, by id; Failed is when each
	// that was not came back, by the hub's time; Last is each session's
	// latest result.
	Done   map[string]bool
	Failed map[string]time.Time
	Last   map[string]NodeResult
}

func newNodeRecord(host string) *NodeRecord {
	return &NodeRecord{Host: host, Clones: map[string]CloneState{}, Tried: map[string]time.Time{}, Sessions: map[string]TmuxState{},
		Done: map[string]bool{}, Failed: map[string]time.Time{}, Last: map[string]NodeResult{}}
}

func (r *NodeRecord) apply(e Event) {
	p := e.Node
	r.Seq, r.LastAt = p.Seq, e.Time
	switch {
	case p.Report != nil && p.Report.Same:
		r.ReportSeq, r.ReportAt = p.Seq, e.Time // what it last reported stands
	case p.Report != nil:
		r.ReportSeq, r.ReportAt = p.Seq, e.Time
		r.Clones = map[string]CloneState{}
		for _, c := range p.Report.Clones {
			if c.Root == "" { // a more root's clone is coordination's alone
				r.Clones[c.Repository] = c
			}
		}
		r.Sessions = map[string]TmuxState{}
		for _, t := range p.Report.Sessions {
			r.Sessions[t.Name] = t
		}
	case p.Result != nil && p.Result.Action == NodeDeployStep:
		if p.Result.Outcome == NodeDone {
			r.Done[p.Result.Command] = true
		} else {
			r.Failed[p.Result.Command] = e.Time
		}
	case p.Result != nil && p.Result.Session != "":
		r.Last[p.Result.Session] = *p.Result
		if p.Result.Outcome == NodeDone {
			r.Done[p.Result.Command] = true
		} else {
			r.Failed[p.Result.Command] = e.Time
		}
	case p.Result != nil && p.Result.Action == NodeClone:
		if p.Result.Outcome == NodeDone {
			delete(r.Tried, p.Result.Repository)
		} else {
			r.Tried[p.Result.Repository] = e.Time
		}
	}
}

// foldNodes is every host's record from the log's node events.
func foldNodes(events []Event) map[string]*NodeRecord {
	out := map[string]*NodeRecord{}
	for _, e := range events {
		if e.Kind != KindNode || e.Node == nil {
			continue
		}
		r := out[e.Node.Host]
		if r == nil {
			r = newNodeRecord(e.Node.Host)
			out[e.Node.Host] = r
		}
		r.apply(e)
	}
	return out
}

// commands are what the record allows rec's host to do now: a clone of a
// repository its latest report says is absent, unless the last try of it
// failed within retry. A clone that exists, whatever its state, gets
// nothing.
func commands(cfg *Config, rec *NodeRecord, now time.Time) []NodeCommand {
	var out []NodeCommand
	for _, w := range watchList(cfg, rec.Host) {
		c, ok := rec.Clones[w.Repository]
		if !ok || c.Exists || c.Path != w.Path {
			continue
		}
		if t, tried := rec.Tried[w.Repository]; tried && now.Sub(t) < cfg.Hub.RetryAfter.Duration {
			continue
		}
		out = append(out, NodeCommand{ID: NodeClone + ":" + w.Repository + ":" + strconv.FormatInt(rec.ReportSeq, 10),
			Action: NodeClone, Repository: w.Repository, Path: w.Path, URL: pushURL(cfg.Repositories[w.Repository])})
	}
	return out
}

// Hub serves nodes' reports and appends their events to the log.
type Hub struct {
	cfg    *Config
	log    *Log
	now    func() time.Time
	tokens map[string][]byte // host -> token

	mu    sync.Mutex
	nodes map[string]*NodeRecord
	// places are the log's started sessions on hosts, read to off.
	places *placements
	off    int64
	// errands are the documents and prompts waiting for nodes (#95).
	errands *errandQueue
}

// NewHub is a hub over log, which already holds events. Its address must
// be one IP address, so it listens on the private network alone, and every
// host's token file must be the owner's alone and hold a token.
func NewHub(cfg *Config, log *Log, events []Event, now func() time.Time) (*Hub, error) {
	host, _, err := net.SplitHostPort(cfg.Hub.Address)
	if err != nil {
		return nil, fmt.Errorf("hub.address: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		return nil, fmt.Errorf("hub.address %q must be one IP address, not a name or every address", cfg.Hub.Address)
	}
	if len(cfg.Hosts) == 0 {
		return nil, errors.New("hosts: the hub has no host to serve")
	}
	tokens := map[string][]byte{}
	var errs []error
	for _, name := range sortedKeys(cfg.Hosts) {
		tok, err := readToken(cfg.Hosts[name].TokenFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("hosts.%s.token_file: %w", name, err))
			continue
		}
		for other, t := range tokens {
			if subtle.ConstantTimeCompare(t, tok) == 1 {
				errs = append(errs, fmt.Errorf("hosts.%s and hosts.%s have the same token; each host needs its own", other, name))
			}
		}
		tokens[name] = tok
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	errands, err := newErrandQueue(hubSpool(cfg), now)
	if err != nil {
		return nil, err
	}
	h := &Hub{cfg: cfg, log: log, now: now, tokens: tokens, nodes: foldNodes(events), places: newPlacements(cfg), errands: errands}
	if err := h.refresh(); err != nil {
		return nil, err
	}
	return h, nil
}

// readToken is the token in path, which checkTokenFile accepts.
func readToken(path string) ([]byte, error) {
	if path == "" {
		return nil, errors.New("not set")
	}
	if err := checkTokenFile(path); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.TrimSpace(b), nil
}

// host is the host whose token r carries, or "".
func (h *Hub) host(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		return ""
	}
	found := ""
	for _, name := range sortedKeys(h.tokens) {
		if subtle.ConstantTimeCompare(h.tokens[name], []byte(tok)) == 1 {
			found = name
		}
	}
	return found
}

func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p != nodeReportPath && p != errandWaitPath && p != uploadPath && !strings.HasPrefix(p, errandPrefix) {
		http.NotFound(w, r)
		return
	}
	host := h.host(r)
	if host == "" {
		http.Error(w, "unauthenticated", http.StatusUnauthorized)
		return
	}
	if h.serveErrands(w, r, host) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, nodeBodyMax))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var req nodeRequest
	if err := decodeStrict("request", b, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Host != host {
		http.Error(w, "the token is not "+req.Host+"'s", http.StatusForbidden)
		return
	}
	code, reply := h.take(host, req.Events)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(reply)
}

// take appends host's events that continue its sequence, in order. One the
// hub has already is skipped, so a node that lost an answer may send again;
// one that skips a number stops the batch with 409, and those after it are
// not taken. The answer names the last event the hub holds.
func (h *Hub) take(host string, events []NodePayload) (int, nodeReply) {
	h.mu.Lock()
	defer h.mu.Unlock()
	rec := h.nodes[host]
	if rec == nil {
		rec = newNodeRecord(host)
		h.nodes[host] = rec
	}
	code, msg := http.StatusOK, ""
	if err := h.refresh(); err != nil {
		return http.StatusInternalServerError, nodeReply{Acked: rec.Seq, Error: "the hub could not read its log"}
	}
	for _, p := range events {
		if p.Report != nil {
			screenNodeReport(h.cfg, p.Report)
		}
		if p.Seq <= rec.Seq {
			continue
		}
		if p.Seq != rec.Seq+1 {
			code, msg = http.StatusConflict, fmt.Sprintf("event %d does not follow %d", p.Seq, rec.Seq)
			break
		}
		if p.Host != host {
			code, msg = http.StatusBadRequest, "an event names another host"
			break
		}
		e := Event{V: EventVersion, Time: h.now().UTC(), Kind: KindNode, Mode: ModeShared, Node: &p}
		if err := e.check(); err != nil {
			code, msg = http.StatusBadRequest, err.Error()
			break
		}
		if err := h.log.Append(e); err != nil {
			code, msg = http.StatusInternalServerError, "the hub could not append to its log"
			break
		}
		rec.apply(e)
	}
	h.places.settle(h.nodes)
	reply := nodeReply{Acked: rec.Seq, Watch: watchList(h.cfg, host), Sessions: h.places.on(host), Error: msg}
	if code == http.StatusOK && !h.cfg.Hosts[host].Observe {
		reply.Commands = append(commands(h.cfg, rec, h.now()), h.places.commands(h.cfg, rec, h.now())...)
		reply.Commands = append(reply.Commands, deployCommands(h.cfg, h.places.st, rec)...)
	}
	return code, reply
}

// NodeGit is the git a node runs: a clone of a URL into a new directory,
// and a scan that changes nothing.
type NodeGit interface {
	Clone(ctx context.Context, url, dir string) error
	Scan(dir, target string) (CloneState, error)
	AddWorktree(clone, dir, branch, target string, detach bool) error
}

// ExecNodeGit runs git, each scan's call bounded by Timeout and a clone by
// CloneTimeout.
type ExecNodeGit struct{ Timeout, CloneTimeout time.Duration }

// AddWorktree adds a started session's worktree from a clone, as agentd
// run does.
func (g ExecNodeGit) AddWorktree(clone, dir, branch, target string, detach bool) error {
	return ExecGit{Timeout: g.Timeout}.AddWorktree(clone, dir, branch, target, detach)
}

// Clone clones url into a new directory beside dir, bounded by
// CloneTimeout, and renames it to dir only once the clone is whole. A clone
// that fails or is killed at its timeout leaves no partial checkout at dir
// for a scan to take as the clone: its directory, which this call made, is
// removed, and nothing else. A node told to stop, ending ctx, kills the
// clone's process group and removes it all the same.
func (g ExecNodeGit) Clone(ctx context.Context, url, dir string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".agentd-clone-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	into := filepath.Join(tmp, "clone")
	ctx, cancel := context.WithTimeout(ctx, g.CloneTimeout)
	defer cancel()
	cmd := groupCommand(ctx, tmp, "git", append(append([]string{}, gitSafe...), "clone", "-q", "--", url, into)...)
	cmd.Env = append(append(os.Environ(), gitEnv...), "LC_ALL=C")
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git clone of %s stopped: %w", url, ctx.Err())
		}
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return fmt.Errorf("git clone of %s: %s", url, msg)
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("something came to %s during the clone", dir)
	}
	return os.Rename(into, dir)
}

// Scan reads dir's branch, head, changed paths, stashes, distance from
// its upstream and the paths its unpushed commits change, and its local
// branches origin has none of, with the paths each changes against
// origin/target, as origin was last fetched: it never fetches. It takes
// none of git's optional locks, so not even the index is refreshed, and
// reads names only, never a file. A directory that is not a checkout's
// top is no checkout.
func (g ExecNodeGit) Scan(dir, target string) (CloneState, error) {
	var c CloneState
	raw := func(args ...string) (string, error) {
		out, err := runTimed(g.Timeout, dir, append([]string{"GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}, gitEnv...), false, "git", append(append([]string{}, gitSafe...), args...)...)
		if err != nil {
			return "", fmt.Errorf("git %s in %s: %s", strings.Join(args, " "), dir, exitMessage(err))
		}
		return string(out), nil
	}
	run := func(args ...string) (string, error) {
		out, err := raw(args...)
		return strings.TrimSpace(out), err
	}
	top, err := run("rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return c, nil
		}
		return c, err // a checkout git refused or did not answer for
	}
	if same, _ := sameDir(top, dir); !same {
		return c, nil
	}
	c.Git = true
	if c.Branch, err = run("symbolic-ref", "-q", "--short", "HEAD"); err != nil {
		c.Branch = "" // detached
	}
	c.Head, _ = run("rev-parse", "-q", "--verify", "HEAD")
	status, err := raw("status", "--porcelain=v1", "-z", "--untracked-files=normal")
	if err != nil {
		return c, err
	}
	var entries int
	c.Changed, entries = statusPaths(status)
	c.Dirty = entries
	stashes, err := run("stash", "list")
	if err != nil {
		return c, err
	}
	c.Stashes = countLines(stashes)
	if lr, err := run("rev-list", "--left-right", "--count", "@{upstream}...HEAD"); err == nil {
		if f := strings.Fields(lr); len(f) == 2 {
			c.Upstream = true
			c.Behind, _ = strconv.Atoi(f[0])
			c.Ahead, _ = strconv.Atoi(f[1])
		}
	}
	if c.Ahead > 0 {
		if out, err := raw("diff", "--name-only", "-z", "@{upstream}...HEAD", "--"); err == nil {
			c.Unpushed = nulPaths(out)
		}
	}
	heads, err := run("for-each-ref", "--format=%(refname:short) %(objectname) %(upstream:short) %(upstream:track)", "refs/heads")
	if err != nil {
		return c, err
	}
	remotes, _ := run("for-each-ref", "--format=%(refname:short)", "refs/remotes/origin")
	onForge := map[string]bool{}
	for _, r := range strings.Fields(remotes) {
		onForge[strings.TrimPrefix(r, "origin/")] = true
	}
	base := ""
	if target != "" && plainBranch(target) && onForge[target] {
		base = "refs/remotes/origin/" + target
	}
	for _, line := range strings.Split(heads, "\n") {
		f := strings.SplitN(line, " ", 4)
		if len(f) < 2 || !plainBranch(f[0]) {
			continue
		}
		name, head, upstream, track := f[0], f[1], "", ""
		if len(f) > 2 {
			upstream = f[2]
		}
		if len(f) > 3 {
			track = f[3]
		}
		if onForge[name] {
			// On the forge: pushed, unless it has commits origin's
			// branch lacks, which are then its paths.
			ahead := strings.Contains(track, "ahead")
			if upstream != "origin/"+name {
				n, err := run("rev-list", "--count", "refs/remotes/origin/"+name+"..refs/heads/"+name)
				ahead = err != nil || n != "0"
			}
			if !ahead {
				c.Pushed = append(c.Pushed, name)
				continue
			}
			b := LocalBranch{Name: name, Head: head, OnForge: true}
			if out, err := raw("diff", "--name-only", "-z", "refs/remotes/origin/"+name+"...refs/heads/"+name, "--"); err == nil {
				b.Paths = nulPaths(out)
			} else {
				b.NoBase = true
			}
			c.Local = append(c.Local, b)
			continue
		}
		b := LocalBranch{Name: name, Head: head, NoBase: base == ""}
		if base != "" {
			if out, err := raw("diff", "--name-only", "-z", base+"..."+"refs/heads/"+name, "--"); err == nil {
				b.Paths = nulPaths(out)
			} else {
				b.NoBase = true
			}
		}
		c.Local = append(c.Local, b)
	}
	c.capPaths()
	return c, nil
}

// statusPaths are the paths git status --porcelain=v1 -z names, a
// rename's or copy's both, once each, and how many entries it has.
func statusPaths(out string) ([]string, int) {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	fields := strings.Split(out, "\x00")
	entries := 0
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		entries++
		add(f[3:])
		if x, y := f[0], f[1]; x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			if i+1 < len(fields) {
				i++
				add(fields[i])
			}
		}
	}
	return paths, entries
}

// nulPaths are the NUL-separated paths git printed.
func nulPaths(out string) []string {
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p = strings.TrimPrefix(p, "\n"); p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// capPaths keeps at most nodePathsMax paths in all, marking the clone
// Truncated when it left any out.
func (c *CloneState) capPaths() {
	left := nodePathsMax
	cut := func(ps []string) []string {
		if len(ps) > left {
			c.Truncated = true
			ps = ps[:left]
		}
		left -= len(ps)
		return ps
	}
	c.Changed = cut(c.Changed)
	c.Unpushed = cut(c.Unpushed)
	for i := range c.Local {
		c.Local[i].Paths = cut(c.Local[i].Paths)
	}
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// sameDir says whether a and b are one directory.
func sameDir(a, b string) (bool, error) {
	ia, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	ib, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ia, ib), nil
}

// Node is this machine's node: it scans what the hub has it watch,
// reports, and does the hub's commands it finds safe.
type Node struct {
	cfg    NodeConfig
	token  string
	git    NodeGit
	tmux   Tmux
	client *http.Client
	now    func() time.Time
	// width and height are a new session's window, as the restart
	// policy has it.
	width, height int
	// run runs a release's step (#67).
	run func(dir string, argv []string, timeout time.Duration) (int, string, error)
	// claude lists the working directories of the Claude Code processes
	// on the machine, nil to report none.
	claude func() ([]string, error)
	// open, notify and prompt do errands (#95): open a saved document,
	// show a notification, run a prompt. open and notify nil do nothing.
	open   func(path string) error
	notify func(title, body string) error
	prompt func(ctx context.Context, dir string, argv []string, timeout time.Duration) (int, string, error)
	// term opens terminal windows (Wcace1380); nil launches for real.
	term TerminalLauncher

	known   bool          // acked is the hub's: no post since has failed
	held    string        // the hash of the latest whole report the hub holds
	acked   int64         // the last of the host's events the hub holds
	seq     int64         // the last number given to an event
	pending []NodePayload // the events the hub does not hold, in order
	watch   []NodeWatch
	tmuxes  []string // the sessions the hub placed here
}

// NewNode is a node reporting to cfg.Hub with token.
func NewNode(cfg NodeConfig, token string, git NodeGit, tmux Tmux, client *http.Client, now func() time.Time) *Node {
	return &Node{cfg: cfg, token: token, git: git, tmux: tmux, client: client, now: now, run: execStep, prompt: execPrompt}
}

// Tick reports what the node watches and does the commands the hub
// answers with, reporting their results and the clones after them. Events
// the hub did not take are kept and sent with the next tick. After a post
// that failed, the node first asks the hub what it holds, since it may
// have taken the events before its answer was lost.
func (n *Node) Tick(ctx context.Context) error {
	if !n.known {
		reply, _, err := n.post(ctx, nil)
		if err != nil {
			return err
		}
		n.known, n.watch, n.tmuxes = true, reply.Watch, reply.Sessions
		n.ack(reply.Acked)
		n.renumber(reply.Acked)
	}
	n.queueReport()
	reply, err := n.send(ctx)
	if err != nil {
		return err
	}
	if len(reply.Commands) == 0 {
		return nil
	}
	for _, c := range reply.Commands {
		n.queue(NodePayload{Result: n.do(ctx, c)})
	}
	n.queueReport()
	_, err = n.send(ctx)
	return err
}

// queueReport queues a scan of the watched clones. A report the hub does
// not hold is replaced, so a node the hub cannot hear keeps one report and
// its results, never results only: only the newest state is worth sending.
// The hub holds none of the pending events (Tick), so they are numbered
// again from its last.
func (n *Node) queueReport() {
	kept := n.pending[:0]
	for _, p := range n.pending {
		if p.Report == nil {
			kept = append(kept, p)
		}
	}
	n.pending = kept
	n.renumber(n.acked)
	rep := &NodeReport{Clones: n.scan(), Sessions: n.scanSessions()}
	if n.claude != nil {
		rep.Claude, rep.ClaudeError = n.scanClaude(n.claude())
	}
	if n.known && n.held != "" && n.held == reportHash(rep) {
		rep = &NodeReport{Same: true}
	}
	n.queue(NodePayload{Report: rep})
}

func (n *Node) queue(p NodePayload) {
	n.seq++
	p.Host, p.Seq, p.At = n.cfg.Name, n.seq, n.now().UTC()
	n.pending = append(n.pending, p)
}

// renumber numbers the pending events from after.
func (n *Node) renumber(after int64) {
	for i := range n.pending {
		n.pending[i].Seq = after + int64(i) + 1
	}
	n.seq = after + int64(len(n.pending))
}

// send posts the pending events and drops those the hub holds. A gap is
// put right by numbering from the hub's last, which the hub's refusal
// names. A post with no answer leaves the node not knowing what the hub
// holds.
func (n *Node) send(ctx context.Context) (nodeReply, error) {
	reply, code, err := n.post(ctx, n.pending)
	if code == http.StatusConflict && reply.Acked < n.acked {
		// The hub holds less than it did: its log is not the one the
		// last whole report went to, so a same report means nothing.
		n.held = ""
		n.acked = reply.Acked
		n.queueReport()
	}
	if code == http.StatusConflict {
		n.ack(reply.Acked)
		n.renumber(reply.Acked)
		reply, code, err = n.post(ctx, n.pending)
	}
	if code == http.StatusOK || code == http.StatusConflict {
		n.ack(reply.Acked)
	}
	if err != nil {
		n.known = code == http.StatusConflict
		return reply, err
	}
	n.watch, n.tmuxes = reply.Watch, reply.Sessions
	return reply, nil
}

// ack records that the hub holds the host's events up to acked, and drops
// them.
func (n *Node) ack(acked int64) {
	if acked < n.acked {
		// The hub holds less than it did: a same report would stand on
		// a report it no longer has.
		n.held = ""
	}
	n.acked = acked
	kept := n.pending[:0]
	for _, p := range n.pending {
		if p.Seq > acked {
			kept = append(kept, p)
		} else if p.Report != nil && !p.Report.Same {
			n.held = reportHash(p.Report)
		}
	}
	n.pending = kept
}

func (n *Node) post(ctx context.Context, events []NodePayload) (nodeReply, int, error) {
	var reply nodeReply
	b, err := json.Marshal(nodeRequest{Host: n.cfg.Name, Events: events})
	if err != nil {
		return reply, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(n.cfg.Hub, "/")+nodeReportPath, bytes.NewReader(b))
	if err != nil {
		return reply, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+n.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return reply, 0, fmt.Errorf("hub: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, nodeBodyMax))
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusConflict {
		if err := json.Unmarshal(body, &reply); err != nil {
			// Its numbers unknown, the answer is no answer: nothing is
			// acknowledged or numbered again from it.
			return nodeReply{}, 0, fmt.Errorf("hub: answer is not JSON: %w", err)
		}
	}
	if resp.StatusCode != http.StatusOK {
		return reply, resp.StatusCode, fmt.Errorf("hub: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return reply, resp.StatusCode, nil
}

// scan is the state of each watched clone: under the repos root, always,
// and under each more root where one is.
func (n *Node) scan() []CloneState {
	out := make([]CloneState, 0, len(n.watch))
	for _, w := range n.watch {
		out = append(out, n.scanAt(w, n.cfg.ReposRoot, ""))
		for _, root := range n.cfg.MoreRoots {
			if dir, err := n.localAt(root, w.Path); err == nil {
				if _, err := os.Lstat(dir); err == nil {
					out = append(out, n.scanAt(w, root, root))
				}
			}
		}
	}
	return out
}

// scanAt is the state of w's clone under root, labelled label.
func (n *Node) scanAt(w NodeWatch, root, label string) CloneState {
	c := CloneState{Repository: w.Repository, Path: w.Path, Root: label}
	dir, err := n.localAt(root, w.Path)
	if err != nil {
		c.Error = err.Error()
		return c
	}
	if _, err := os.Lstat(dir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.Exists, c.Error = true, err.Error()
		}
		return c
	}
	s, err := n.git.Scan(dir, w.Target)
	s.Repository, s.Path, s.Exists, s.Root = w.Repository, w.Path, true, label
	if err != nil {
		s.Error = err.Error()
	}
	for _, o := range n.cfg.OpenState {
		if _, err := os.Lstat(filepath.Join(dir, o)); err == nil {
			s.OpenState = append(s.OpenState, o)
		}
	}
	return s
}

// scanClaude maps each Claude Code process's directory to the watched
// clone it is in, or to a worktree of one, with its branch; a directory
// in none is reported as outside, without the directory.
func (n *Node) scanClaude(cwds []string, err error) ([]ClaudeSession, string) {
	if err != nil {
		return nil, err.Error()
	}
	var out []ClaudeSession
	seen := map[string]bool{}
	for _, cwd := range cwds {
		if seen[cwd] {
			continue
		}
		seen[cwd] = true
		out = append(out, n.claudeAt(cwd))
	}
	return out, ""
}

func (n *Node) claudeAt(cwd string) ClaudeSession {
	roots := append([]string{n.cfg.ReposRoot}, n.cfg.MoreRoots...)
	top, common := gitDirs(cwd)
	for _, w := range n.watch {
		for _, root := range roots {
			clone, err := n.localAt(root, w.Path)
			if err != nil {
				continue
			}
			inClone := underDir(clone, cwd)
			if !inClone && (common == "" || !underDir(filepath.Join(clone, ".git"), common)) {
				continue
			}
			c := ClaudeSession{Repository: w.Repository}
			if rel, err := filepath.Rel(root, cwd); err == nil && filepath.IsLocal(rel) {
				c.Cwd = rel
			}
			if top != "" {
				if s, err := n.git.Scan(top, w.Target); err == nil {
					c.Branch = s.Branch
					if same, _ := sameDir(top, clone); !same {
						c.Changed = s.Changed
					}
				}
			}
			return c
		}
	}
	return ClaudeSession{Outside: true}
}

// gitDirs are the top of the checkout dir is in and its common git
// directory, both absolute, or "" outside any; read-only.
func gitDirs(dir string) (string, string) {
	out, err := runTimed(10*time.Second, dir, append([]string{"GIT_OPTIONAL_LOCKS=0", "LC_ALL=C"}, gitEnv...), false, "git",
		append(append([]string{}, gitSafe...), "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")...)
	if err != nil {
		return "", ""
	}
	f := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(f) != 2 {
		return "", ""
	}
	return f[0], f[1]
}

// underDir says whether path is dir or under it.
func underDir(dir, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(path))
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// procClaude lists the working directories of the processes named claude,
// from /proc: Linux only.
func procClaude() ([]string, error) {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("the Claude Code sessions are read from /proc, which this host has not: %w", err)
	}
	var out []string
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		pid := filepath.Join("/proc", e.Name())
		comm, _ := os.ReadFile(filepath.Join(pid, "comm"))
		exe, _ := os.Readlink(filepath.Join(pid, "exe"))
		if strings.TrimSpace(string(comm)) != "claude" && filepath.Base(exe) != "claude" {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join(pid, "cwd")); err == nil {
			out = append(out, cwd)
		}
	}
	return out, nil
}

// scanSessions is whether each session the hub placed here runs.
func (n *Node) scanSessions() []TmuxState {
	var out []TmuxState
	for _, name := range n.tmuxes {
		s := TmuxState{Name: name}
		if !sessionName.MatchString(name) {
			s.Error = "not a session name"
		} else if alive, err := n.tmux.HasSession(name); err != nil {
			s.Error = err.Error()
		} else {
			s.Alive = alive
		}
		out = append(out, s)
	}
	return out
}

// local is a layout path under the node's root, refusing one that would
// leave it.
func (n *Node) local(rel string) (string, error) { return n.localAt(n.cfg.ReposRoot, rel) }

// localAt is a layout path under root, refusing one that would leave it.
func (n *Node) localAt(root, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("path %q is not inside the repos root", rel)
	}
	return filepath.Join(root, rel), nil
}

// do carries out one command, if it is safe: a clone, of a repository the
// node watches at that path, into a path where nothing is. Anything else
// is refused and nothing is done.
func (n *Node) do(ctx context.Context, c NodeCommand) *NodeResult {
	r := &NodeResult{Command: c.ID, Action: c.Action, Session: c.Session, Repository: c.Repository, Path: c.Path}
	refuse := func(why string) *NodeResult {
		r.Outcome, r.Error = NodeRefused, why
		return r
	}
	if n.cfg.Observe {
		return refuse("the node only observes: it does nothing the hub sends")
	}
	switch c.Action {
	case NodeSessionStart:
		return n.startSession(c, r, refuse)
	case NodeSessionStop:
		return n.stopSession(c, r, refuse)
	case NodeDeployStep:
		return n.deployStep(ctx, c, r, refuse)
	case NodeClone:
	default:
		return refuse("the node does no " + c.Action)
	}
	if !n.watches(c.Repository, c.Path) {
		return refuse("the node does not watch " + c.Repository + " at " + c.Path)
	}
	dir, err := n.local(c.Path)
	if err != nil {
		return refuse(err.Error())
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return refuse("something is already at " + c.Path)
	}
	if c.URL == "" {
		return refuse("no URL")
	}
	if err := n.git.Clone(ctx, c.URL, dir); err != nil {
		r.Outcome, r.Error = NodeFailed, err.Error()
		return r
	}
	r.Outcome = NodeDone
	return r
}

// Node states in agentd nodes. A host is never shown as missing or idle:
// it reports, or what it last said is all that is known.
const (
	NodeReporting = "reporting"
	NodeUnknown   = "unknown"
)

// NodeRow is one host's state: reporting, or unknown when it has been
// silent for hub.silent_after or never reported, with what it last
// reported.
type NodeRow struct {
	Host   string
	State  string
	LastAt time.Time
	Clones []CloneState
}

// NodeStatus is every configured host's row, and any other host's the log
// holds, by name.
func NodeStatus(cfg *Config, events []Event, now time.Time) []NodeRow {
	recs := foldNodes(events)
	hosts := map[string]bool{}
	for h := range cfg.Hosts {
		hosts[h] = true
	}
	for h := range recs {
		hosts[h] = true
	}
	var out []NodeRow
	for _, h := range sortedKeys(hosts) {
		row := NodeRow{Host: h, State: NodeUnknown}
		if r := recs[h]; r != nil {
			row.LastAt = r.LastAt
			if now.Sub(r.LastAt) <= cfg.Hub.SilentAfter.Duration {
				row.State = NodeReporting
			}
			for _, name := range sortedKeys(r.Clones) {
				row.Clones = append(row.Clones, r.Clones[name])
			}
		}
		out = append(out, row)
	}
	return out
}

// cloneText is a clone's state in a word or a few.
func cloneText(c CloneState) string {
	switch {
	case c.Error != "":
		return "error: " + c.Error
	case !c.Exists:
		return "absent"
	case !c.Git:
		return "not a checkout"
	}
	var parts []string
	if c.Dirty > 0 {
		parts = append(parts, fmt.Sprintf("dirty %d", c.Dirty))
	}
	if c.Stashes > 0 {
		parts = append(parts, fmt.Sprintf("stashes %d", c.Stashes))
	}
	if c.Ahead > 0 || c.Behind > 0 {
		parts = append(parts, fmt.Sprintf("ahead %d behind %d", c.Ahead, c.Behind))
	}
	if len(c.OpenState) > 0 {
		parts = append(parts, "open "+strings.Join(c.OpenState, ","))
	}
	if len(c.Local) > 0 {
		parts = append(parts, fmt.Sprintf("local %d", len(c.Local)))
	}
	if len(parts) == 0 {
		return "clean"
	}
	return strings.Join(parts, ", ")
}

// PrintNodes writes the hosts table, one row per clone, a host that
// reported none on a row of its own. An unknown host's clones are as it
// last reported them.
func PrintNodes(w io.Writer, rows []NodeRow, now time.Time) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tSTATE\tLAST REPORT\tREPOSITORY\tBRANCH\tCLONE")
	for _, r := range rows {
		last := "never"
		if !r.LastAt.IsZero() {
			last = now.Sub(r.LastAt).Round(time.Second).String() + " ago"
		}
		if len(r.Clones) == 0 {
			fmt.Fprintf(tw, "%s\t%s\t%s\t-\t-\t-\n", r.Host, r.State, last)
		}
		for _, c := range r.Clones {
			branch := c.Branch
			if branch == "" {
				branch = "-"
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Host, r.State, last, c.Repository, branch, cloneText(c))
		}
	}
	tw.Flush()
}

// checkNodeConfig validates the hub, the hosts, the node and every
// repository's clone_on, filling in defaults. Token files are read when
// the hub or the node starts, not here: each machine has its own.
func (c *Config) checkNodeConfig(path func(field, p string) string, errs *[]error) {
	if c.Hub.SilentAfter.Duration <= 0 || c.Hub.RetryAfter.Duration <= 0 {
		*errs = append(*errs, errors.New("hub.silent_after and hub.retry_after must be positive"))
	}
	for name, h := range c.Hosts {
		if !sessionName.MatchString(name) {
			*errs = append(*errs, fmt.Errorf("hosts.%q: a host name is letters, digits, - and _", name))
		}
		h.TokenFile = path("hosts."+name+".token_file", h.TokenFile)
		c.Hosts[name] = h
	}
	c.checkOwnerHost(errs)
	for _, name := range sortedKeys(c.Repositories) {
		for _, h := range c.Repositories[name].CloneOn {
			if _, ok := c.Hosts[h]; !ok {
				*errs = append(*errs, fmt.Errorf("repositories.%s.clone_on: %q is not in hosts", name, h))
			}
		}
		if sp := c.Repositories[name].Sessions; sp != nil && sp.Host != "" && c.Hosts[sp.Host].Observe {
			*errs = append(*errs, fmt.Errorf("repositories.%s.sessions.host %q only observes: agentd places nothing on it", name, sp.Host))
		}
	}
	n := &c.Node
	if n.Every.Duration <= 0 || n.CloneTimeout.Duration <= 0 {
		*errs = append(*errs, errors.New("node.every and node.clone_timeout must be positive"))
	}
	c.checkPlacement(errs)
	n.TokenFile = path("node.token_file", n.TokenFile)
	if n.Inbox != "" {
		n.Inbox = path("node.inbox", n.Inbox)
	}
	for field, p := range map[string]*string{"hub.inbox": &c.Hub.Inbox, "hub.spool": &c.Hub.Spool, "hub.socket": &c.Hub.Socket} {
		if *p != "" {
			*p = path(field, *p)
		}
	}
	n.ReposRoot = path("node.repos_root", n.ReposRoot)
	for i, r := range n.MoreRoots {
		n.MoreRoots[i] = path(fmt.Sprintf("node.more_roots[%d]", i), r)
	}
	if n.SessionsRoot != "" {
		n.SessionsRoot = path("node.sessions_root", n.SessionsRoot)
	}
	for name, a := range n.Accounts {
		if a.ConfigDir != "" {
			a.ConfigDir = path("node.accounts."+name+".config_dir", a.ConfigDir)
		}
		if a.TokenFile != "" {
			a.TokenFile = path("node.accounts."+name+".token_file", a.TokenFile)
		}
		n.Accounts[name] = a
	}
	if err := n.Terminal.check(); err != nil {
		*errs = append(*errs, err)
	}
	for _, o := range n.OpenState {
		if !filepath.IsLocal(o) {
			*errs = append(*errs, fmt.Errorf("node.open_state: %q is not a path inside a checkout", o))
		}
	}
	if n.Hub != "" {
		u, err := url.Parse(n.Hub)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.Path != "" && u.Path != "/" {
			*errs = append(*errs, fmt.Errorf("node.hub %q must be the hub's http or https URL, with no path", n.Hub))
		}
	}
}

// hubCmd serves the nodes until interrupted.
func hubCmd(args []string) error {
	fs := flag.NewFlagSet("hub", flag.ContinueOnError)
	cfg, _, err := loadConfigFlag(fs, args)
	if err != nil {
		return err
	}
	log, events, err := openLoaded(cfg.EventLog)
	if err != nil {
		return err
	}
	defer log.Close()
	hub, err := NewHub(cfg, log, events, time.Now)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: cfg.Hub.Address, Handler: hub, ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 10 * time.Minute, WriteTimeout: 10 * time.Minute}
	ln, err := net.Listen("tcp", cfg.Hub.Address)
	if err != nil {
		return err
	}
	sock, err := listenLocal(hubSocket(cfg))
	if err != nil {
		ln.Close()
		return err
	}
	local := &http.Server{Handler: hub.localHandler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
		local.Close()
	}()
	go local.Serve(sock)
	fmt.Fprintf(os.Stderr, "agentd hub: serving %d hosts on %s\n", len(cfg.Hosts), cfg.Hub.Address)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// nodeCmd reports to the hub every node.every until interrupted, or once.
func nodeCmd(args []string) error {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	once := fs.Bool("once", false, "one report, then exit")
	cfg, _, err := loadConfigFlag(fs, args)
	if err != nil {
		return err
	}
	n, err := nodeFromConfig(cfg)
	if err != nil {
		return err
	}
	nc := cfg.Node
	n.width, n.height = cfg.Policies.Restart.Width, cfg.Policies.Restart.Height
	n.claude = procClaude
	n.open, n.notify = openDetached, desktopNotify
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if !*once {
		go n.errandLoop(ctx)
	}
	for {
		if err := n.Tick(ctx); err != nil {
			if *once {
				return err
			}
			fmt.Fprintln(os.Stderr, "agentd node:", err)
		} else if *once {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(nc.Every.Duration):
		}
	}
}

// nodeFromConfig is this machine's node, as cfg.node has it.
func nodeFromConfig(cfg *Config) (*Node, error) {
	nc := cfg.Node
	if nc.Name == "" || nc.Hub == "" {
		return nil, errors.New("node.name and node.hub must be set")
	}
	tok, err := readToken(nc.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("node.token_file: %w", err)
	}
	return NewNode(nc, string(tok), ExecNodeGit{Timeout: cfg.Timeouts.Forge.Duration, CloneTimeout: nc.CloneTimeout.Duration},
		ExecTmux{Timeout: cfg.Timeouts.Tmux.Duration}, &http.Client{Timeout: time.Minute}, time.Now), nil
}

// nodesCmd prints every host's state from the hub's log.
func nodesCmd(args []string, w io.Writer) error {
	fs := flag.NewFlagSet("nodes", flag.ContinueOnError)
	cfg, _, err := loadConfigFlag(fs, args)
	if err != nil {
		return err
	}
	events, torn, err := ReadLog(cfg.EventLog)
	if err != nil {
		return err
	}
	if torn > 0 {
		fmt.Fprintf(os.Stderr, "agentd: ignored a torn final line of %d bytes in %s\n", torn, cfg.EventLog)
	}
	now := time.Now()
	PrintNodes(w, NodeStatus(cfg, events, now), now)
	PrintSessions(w, RemoteSessionStatus(cfg, events, now))
	return nil
}
