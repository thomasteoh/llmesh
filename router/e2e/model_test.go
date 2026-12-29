package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"llmesh/pkg/types"
	"llmesh/router/internal/api"
	"llmesh/router/internal/correlation"
	"llmesh/router/internal/dedup"
	"llmesh/router/internal/hub"
	"llmesh/router/internal/queue"
	"llmesh/router/internal/scheduler"
)

// This file checks the router's dispatch rules by simulation. The real HTTP
// handler, queue, scheduler, hub and answer routing run on a virtual clock,
// while a seeded random sequence of events (requests, answers, failures,
// disconnects, cancellations, time passing) is thrown at them. After every
// event the system settles and check compares it with the rules it must never
// break. A failure names the seed that reproduces it:
//
//	go test ./router/e2e -run TestModel -model.seed=N -model.seeds=1 -v

var (
	modelSeed  = flag.Uint64("model.seed", 1, "first seed of the dispatch simulation")
	modelSeeds = flag.Int("model.seeds", 60, "how many seeds to simulate")
	modelSteps = flag.Int("model.steps", 120, "events per seed")
)

// pipeListener serves in-memory connections, which the virtual clock can see
// blocking where it cannot see a real socket do so.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}
func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}
func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1} }
func (l *pipeListener) dial(context.Context, string, string) (net.Conn, error) {
	a, b := net.Pipe()
	select {
	case l.conns <- b:
		return a, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// simPolicy is everything the router reads from its database, held in memory.
type simPolicy struct {
	mu      sync.Mutex
	aliases map[string][]types.AliasTarget
	opts    types.RequestOptimization
	limit   map[string]int
}

func (p *simPolicy) ValidAPIKey(string) bool  { return true }
func (p *simPolicy) OwnerFor(k string) string { return k }
func (p *simPolicy) LabelFor(k string) string { return k }
func (p *simPolicy) KeyHash(k string) string  { return k }
func (p *simPolicy) PriorityFor(k string) types.Priority {
	if k == "carol" {
		return types.PriorityHigh
	}
	return types.PriorityNormal
}
func (p *simPolicy) MaxConcurrentFor(k string) int          { return p.limit[k] }
func (p *simPolicy) RequestOpts() types.RequestOptimization { return p.opts }
func (p *simPolicy) AliasTargets() map[string][]types.AliasTarget {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.aliases
}
func (p *simPolicy) AliasMap() map[string][]string {
	out := map[string][]string{}
	for a, ts := range p.AliasTargets() {
		for _, t := range ts {
			out[a] = append(out[a], t.Model)
		}
	}
	return out
}

// Pair: dave may not use alice's clients; bob's clients serve others only
// while bob is not using them, one request each.
func (p *simPolicy) Pair(req string, c types.ClientSummary) types.Pairing {
	out := types.Pairing{Allowed: true, OwnerSide: req == c.Owner, Reserved: c.OwnerSlots}
	if c.Owner == "alice" && req == "dave" {
		out.Allowed = false
	}
	if c.Owner == "bob" {
		out.IdleOnly, out.PerRequesterMax = true, 1
	}
	return out
}

func simModelAllowed(key, model string) bool { return key != "dave" || model != "m3" }

func (p *simPolicy) AuthorizeModels(key, _, _, _ string, candidates []string, _ map[string]map[string]any) ([]string, string) {
	var out []string
	for _, m := range candidates {
		if simModelAllowed(key, m) {
			out = append(out, m)
		}
	}
	return out, "not allowed"
}
func (p *simPolicy) ScopeAliases(string) []string { return nil }

// simWorker is a connected client, told by the test what to answer.
type simWorker struct {
	name, owner string
	conn        *websocket.Conn
	max         int
	slots       map[string]int
	reserved    map[string]int
	models      []string
	gone        bool
	draining    bool
	localBusy   int
	drainedAt   time.Time
	busySince   time.Time
	limited     map[string]time.Time
	closed      chan struct{}

	mu       sync.Mutex
	jobs     map[string]*simJob
	received int
}

type simJob struct {
	id, prompt string
	model      string
	owner      string
	said       string
}

func (w *simWorker) read() {
	defer close(w.closed)
	for {
		_, data, err := w.conn.ReadMessage()
		if err != nil {
			return
		}
		var env struct{ Type string }
		json.Unmarshal(data, &env)
		w.mu.Lock()
		switch env.Type {
		case "job":
			var j types.JobMsg
			json.Unmarshal(data, &j)
			raw, _ := json.Marshal(j.Request.Messages)
			w.jobs[j.Request.ID] = &simJob{id: j.Request.ID, prompt: promptRE.FindString(string(raw)), model: j.Request.Model}
			w.received++
		case "cancel":
			var c types.CancelMsg
			json.Unmarshal(data, &c)
			delete(w.jobs, c.RequestID)
		}
		w.mu.Unlock()
	}
}

// ping keeps the connection alive, as real clients do.
func (w *simWorker) ping() {
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			w.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
		case <-w.closed:
			return
		}
	}
}

func (w *simWorker) held() map[string]*simJob {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]*simJob{}
	for k, v := range w.jobs {
		out[k] = v
	}
	return out
}

var promptRE = regexp.MustCompile(`req-\d+;`)

// simCall is one caller waiting on the router.
type simCall struct {
	prompt, owner, model string
	stream               bool
	at                   time.Time
	cancel               context.CancelFunc

	mu       sync.Mutex
	finished bool
	canceled bool
	status   int
	text     string
	ended    bool // the answer said it was complete
	failure  string
}

func (c *simCall) done() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.finished }

type sim struct {
	t       *testing.T
	rng     *rand.Rand
	policy  *simPolicy
	ln      *pipeListener
	hub     *hub.Hub
	q       *queue.Queue
	sched   *scheduler.Scheduler
	store   *correlation.Store
	http    *http.Client
	workers []*simWorker
	calls   []*simCall
	// complete holds the whole text of each answer a worker finished.
	complete map[string]map[string]bool
	// harmed marks prompts whose work was made to fail, so that an error is a
	// fair answer to them.
	harmed map[string]bool
	n      int
	log    []string
}

func (s *sim) note(format string, a ...any) { s.log = append(s.log, fmt.Sprintf(format, a...)) }

func (s *sim) fail(format string, a ...any) {
	s.t.Helper()
	tail := s.log[max(0, len(s.log)-25):]
	s.t.Fatalf("%s\nlast events:\n  %s", fmt.Sprintf(format, a...), strings.Join(tail, "\n  "))
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newSim(t *testing.T, seed uint64) (*sim, func()) {
	rng := rand.New(rand.NewPCG(seed, 7))
	s := &sim{t: t, rng: rng, ln: newPipeListener(), complete: map[string]map[string]bool{}, harmed: map[string]bool{}}
	s.policy = &simPolicy{limit: map[string]int{"dave": 3}}
	s.policy.opts = types.DefaultRequestOptimization()
	s.policy.opts.Coalesce = rng.IntN(2) == 0
	if rng.IntN(2) == 0 {
		s.policy.opts.PrefixAffinity = false
	}
	s.shuffleAliases()

	s.q = queue.New()
	s.store = correlation.New(quiet())
	s.hub = hub.New(quiet())
	h := s.hub
	h.OnChunk = api.DeliverChunk(s.store, h, quiet())
	h.OnError = func(m types.ErrorMsg) { s.store.Send(api.WorkerErrorChunk(m)) }
	s.sched = scheduler.New(s.q, h, s.policy, quiet())
	s.sched.SetOptProvider(s.policy)
	s.sched.SetPairingPolicy(s.policy)
	s.sched.SetWanted(s.store.Has)
	s.sched.Start()
	h.OnAvailable = s.sched.Wake
	h.CanRunElsewhere = s.sched.CanRun
	h.OnServed = s.sched.Observe
	h.OnRelease = api.Requeue(s.store, s.q, s.sched)
	stopReaper := h.StartLeaseReaper()
	handler := &api.Handler{
		Keys: s.policy, Access: s.policy, Fleet: h, Pairing: s.policy, Limits: s.policy, Opts: s.policy,
		Aliases: s.policy, Queue: s.q, Correlation: s.store, Scheduler: s.sched, Canceller: h,
		Dedup: dedup.New(quiet()), Stats: nopStats{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", handler.OpenAI())
	mux.HandleFunc("/ws/client", func(w http.ResponseWriter, r *http.Request) {
		var reserved map[string]int
		json.Unmarshal([]byte(r.Header.Get("X-Reserved")), &reserved)
		h.ServeWS(w, r, r.Header.Get("X-Name"), r.Header.Get("X-Owner"), "token-"+r.Header.Get("X-Name"), reserved)
	})
	srv := &http.Server{Handler: mux, ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
	go srv.Serve(s.ln)
	s.http = &http.Client{Transport: &http.Transport{DialContext: s.ln.dial, DisableKeepAlives: true}}
	return s, func() {
		for _, c := range s.calls {
			c.cancel()
		}
		for _, w := range s.workers {
			w.conn.Close()
		}
		synctest.Wait()
		s.sched.Stop()
		stopReaper()
		srv.Close()
		s.http.CloseIdleConnections()
	}
}

type nopStats struct{}

func (nopStats) Record(string, string, int, int) {}

func (s *sim) shuffleAliases() {
	models := []string{"m1", "m2", "m3"}
	s.rng.Shuffle(3, func(i, j int) { models[i], models[j] = models[j], models[i] })
	s.policy.mu.Lock()
	defer s.policy.mu.Unlock()
	s.policy.aliases = map[string][]types.AliasTarget{"fast": {{Model: models[0], Priority: 0}, {Model: models[1], Priority: 1}}}
}

func pick[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

func (s *sim) connect() {
	s.n++
	w := &simWorker{closed: make(chan struct{}), name: fmt.Sprintf("w%d", s.n), owner: pick(s.rng, "alice", "bob", "carol"), jobs: map[string]*simJob{}, limited: map[string]time.Time{}, max: 1 + s.rng.IntN(3), slots: map[string]int{}}
	if s.rng.IntN(3) == 0 {
		w.reserved = map[string]int{pick(s.rng, "m1", "m2", "*"): 1}
	}
	for _, m := range []string{"m1", "m2", "m3"} {
		if s.rng.IntN(3) > 0 {
			w.models = append(w.models, m)
			if s.rng.IntN(3) == 0 {
				w.slots[m] = 1
			}
		}
	}
	if len(w.models) == 0 {
		w.models = []string{"m1"}
	}
	rv, _ := json.Marshal(w.reserved)
	conn, _, err := (&websocket.Dialer{NetDialContext: s.ln.dial}).Dial("ws://router/ws/client", http.Header{"X-Name": {w.name}, "X-Owner": {w.owner}, "X-Reserved": {string(rv)}})
	if err != nil {
		s.fail("connect: %v", err)
	}
	w.conn = conn
	go w.read()
	go w.ping()
	s.workers = append(s.workers, w)
	s.register(w)
	s.note("connect %s owner=%s max=%d models=%v slots=%v reserved=%v", w.name, w.owner, w.max, w.models, w.slots, w.reserved)
}

func (s *sim) register(w *simWorker) {
	var infos []types.ModelInfo
	for _, m := range w.models {
		infos = append(infos, types.ModelInfo{Name: m, MaxConcurrent: w.slots[m]})
	}
	s.send(w, types.RegisterMsg{Type: "register", Models: infos, MaxConcurrent: w.max})
}

func (s *sim) send(w *simWorker, v any) {
	if err := w.conn.WriteJSON(v); err != nil {
		s.fail("%s: write: %v", w.name, err)
	}
}

func (s *sim) request() {
	s.n++
	c := &simCall{prompt: fmt.Sprintf("req-%d;", s.n), owner: pick(s.rng, "alice", "bob", "carol", "dave"), model: pick(s.rng, "m1", "m2", "m3", "fast", "any"), stream: s.rng.IntN(2) == 0, at: time.Now()}
	if s.rng.IntN(4) == 0 && len(s.calls) > 0 { // the same question again
		o := s.calls[len(s.calls)-1]
		c.prompt, c.owner, c.model, c.stream = o.prompt, o.owner, o.model, o.stream
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	s.calls = append(s.calls, c)
	s.note("request %s owner=%s model=%s stream=%v", c.prompt, c.owner, c.model, c.stream)
	body, _ := json.Marshal(map[string]any{"model": c.model, "stream": c.stream, "messages": []map[string]string{{"role": "user", "content": c.prompt + strings.Repeat(" shared words", 200)}}})
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://router/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+c.owner)
	go c.run(s.http, req)
}

func (c *simCall) run(client *http.Client, req *http.Request) {
	resp, err := client.Do(req)
	c.mu.Lock()
	defer c.mu.Unlock()
	defer func() { c.finished = true }()
	if err != nil {
		c.failure = err.Error()
		return
	}
	defer resp.Body.Close()
	c.status = resp.StatusCode
	if !c.stream || resp.StatusCode != 200 {
		c.mu.Unlock()
		data, err := io.ReadAll(resp.Body)
		c.mu.Lock()
		if err != nil || resp.StatusCode != 200 {
			c.failure = fmt.Sprintf("%d %s %v", resp.StatusCode, data, err)
			return
		}
		var out struct {
			Choices []struct{ Message struct{ Content string } }
			Error   any
		}
		json.Unmarshal(data, &out)
		if out.Error != nil || len(out.Choices) != 1 {
			c.failure = string(data)
			return
		}
		c.text, c.ended = out.Choices[0].Message.Content, true
		return
	}
	sc := bufio.NewScanner(resp.Body)
	for {
		c.mu.Unlock()
		ok := sc.Scan()
		c.mu.Lock()
		if !ok {
			break
		}
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if c.ended || c.failure != "" && data != "[DONE]" {
			c.failure = "output after the end: " + data
			return
		}
		if data == "[DONE]" {
			c.ended = c.failure == ""
			continue
		}
		var out struct {
			Choices []struct{ Delta struct{ Content string } }
			Error   any
		}
		json.Unmarshal([]byte(data), &out)
		if out.Error != nil {
			c.failure = data
			continue
		}
		for _, ch := range out.Choices {
			c.text += ch.Delta.Content
		}
	}
	if !c.ended && c.failure == "" {
		c.failure = "stream cut off"
	}
}

func (s *sim) live() (out []*simWorker) {
	for _, w := range s.workers {
		if !w.gone {
			out = append(out, w)
		}
	}
	return out
}

func (s *sim) someJob() (*simWorker, *simJob) {
	type wj struct {
		w *simWorker
		j *simJob
	}
	var all []wj
	for _, w := range s.live() {
		for _, j := range w.held() {
			all = append(all, wj{w, j})
		}
	}
	if len(all) == 0 {
		return nil, nil
	}
	sort.Slice(all, func(i, k int) bool { return all[i].j.prompt+all[i].w.name < all[k].j.prompt+all[k].w.name })
	x := all[s.rng.IntN(len(all))]
	return x.w, x.j
}

func (w *simWorker) drop(id string) {
	w.mu.Lock()
	delete(w.jobs, id)
	w.mu.Unlock()
}

func (s *sim) finish(w *simWorker, j *simJob) {
	last := fmt.Sprintf("%s%s.end", j.prompt, w.name)
	j.said += last
	if s.complete[j.prompt] == nil {
		s.complete[j.prompt] = map[string]bool{}
	}
	s.complete[j.prompt][j.said] = true
	w.drop(j.id)
	s.note("finish %s on %s", j.prompt, w.name)
	s.send(w, types.ChunkMsg{Type: "chunk", RequestID: j.id, Delta: last, Done: true, FinishReason: "stop", Usage: &types.UsageInfo{PromptTokens: 5, CompletionTokens: 5}})
}

func (s *sim) step() {
	w, j := s.someJob()
	r := s.rng.IntN(100)
	switch {
	case r < 32:
		s.request()
	case r < 52 && j != nil:
		s.finish(w, j)
	case r < 64 && j != nil:
		s.note("chunk %s on %s", j.prompt, w.name)
		piece := fmt.Sprintf("%s%s.%d ", j.prompt, w.name, s.rng.IntN(100))
		j.said += piece
		s.send(w, types.ChunkMsg{Type: "chunk", RequestID: j.id, Delta: piece})
	case r < 70 && j != nil:
		s.harmed[j.prompt] = true
		m := types.ErrorMsg{Type: "error", RequestID: j.id, Message: "boom", Final: s.rng.IntN(2) == 0, Status: pick(s.rng, 0, 500, 429)}
		if m.Status == 429 {
			w.limited[j.model] = time.Now().Add(10 * time.Second)
		}
		w.drop(j.id)
		s.note("error %s on %s status=%d final=%v", j.prompt, w.name, m.Status, m.Final)
		s.send(w, m)
	case r < 73 && j != nil:
		s.harmed[j.prompt] = true
		w.draining, w.drainedAt = true, time.Now()
		w.drop(j.id)
		s.note("shutdown release %s on %s", j.prompt, w.name)
		s.send(w, types.ReleaseMsg{Type: "release", RequestID: j.id, Reason: types.ReleaseShutdown})
	case r < 78 && len(s.live()) > 0:
		w := pick(s.rng, s.live()...)
		was := w.localBusy
		if w.localBusy = s.rng.IntN(w.max + 1); was == 0 {
			w.busySince = time.Now()
		}
		s.note("local busy %s=%d", w.name, w.localBusy)
		s.send(w, types.LocalBusyMsg{Type: "local_busy", Slots: w.localBusy})
	case r < 82 && len(s.live()) > 0:
		w := pick(s.rng, s.live()...)
		for _, j := range w.held() {
			s.harmed[j.prompt] = true
		}
		w.gone = true
		s.note("disconnect %s", w.name)
		w.conn.Close()
	case r < 88:
		if len(s.live()) < 5 {
			s.connect()
		}
	case r < 93:
		var open []*simCall
		for _, c := range s.calls {
			if !c.done() {
				open = append(open, c)
			}
		}
		if len(open) > 0 {
			c := pick(s.rng, open...)
			c.canceled = true
			s.note("cancel %s", c.prompt)
			c.cancel()
		}
	case r < 95 && j != nil && len(s.live()) > 1:
		// A client answers a job it does not hold.
		if in := pick(s.rng, s.live()...); in != w {
			s.note("%s interferes with %s", in.name, j.prompt)
			s.send(in, types.ChunkMsg{Type: "chunk", RequestID: j.id, Delta: "forged", Done: s.rng.IntN(2) == 0})
			s.send(in, types.ErrorMsg{Type: "error", RequestID: j.id, Message: "forged", Final: true})
		}
	case r < 96:
		s.shuffleAliases()
		s.note("aliases %v", s.policy.AliasTargets())
		s.sched.Wake()
	default:
		d := time.Duration(s.rng.IntN(12000)) * time.Millisecond
		if s.rng.IntN(12) == 0 {
			d = time.Duration(s.rng.IntN(30)) * time.Minute
			for _, c := range s.calls {
				if !c.done() {
					s.harmed[c.prompt] = true
				}
			}
		}
		s.note("sleep %v", d)
		time.Sleep(d)
	}
}

// check compares the settled router with the rules it must always keep.
func (s *sim) check() {
	s.t.Helper()
	synctest.Wait()

	waiting := map[string]int{}
	for _, c := range s.calls {
		if !c.done() {
			waiting[c.prompt]++
		}
	}

	// Each piece of work is in one place only.
	where := map[string]string{}
	jobs := map[string]int{}
	queued := s.q.Snapshot()
	for _, r := range queued {
		raw, _ := json.Marshal(r.Messages)
		p := promptRE.FindString(string(raw))
		if where[r.ID] != "" {
			s.fail("%s is queued twice", p)
		}
		where[r.ID] = "queue"
		jobs[p]++
	}
	byClient := map[string][]hub.InFlightRecord{}
	for _, rec := range s.hub.AllInFlightJobs() {
		raw, _ := json.Marshal(rec.Req.Messages)
		p := promptRE.FindString(string(raw))
		if where[rec.Req.ID] != "" {
			s.fail("%s is both in the queue and running", p)
		}
		where[rec.Req.ID] = rec.ClientName
		jobs[p]++
		byClient[rec.ClientName] = append(byClient[rec.ClientName], rec)
	}

	// Every caller has work under way, and no work has lost all its callers.
	for p, n := range waiting {
		if jobs[p] == 0 {
			s.fail("%d callers wait on %s, which is neither queued nor running", n, p)
		}
		if !s.policy.opts.Coalesce && jobs[p] != n {
			s.fail("%d callers wait on %s, which has %d jobs", n, p, jobs[p])
		}
	}
	for p, n := range jobs {
		if waiting[p] == 0 {
			s.fail("%d jobs for %s, which nobody is waiting on", n, p)
		}
	}

	clients := map[string]types.ClientSummary{}
	for _, c := range s.hub.Clients() {
		clients[c.Name] = c
	}
	alive := 0
	for _, w := range s.live() {
		c, recs := clients[w.name], byClient[w.name]
		held := w.held()
		alive += len(recs)
		if len(held) != len(recs) || c.InFlight != len(recs)+w.localBusy {
			s.fail("%s holds %d jobs, the router lists %d and counts %d in use with %d local", w.name, len(held), len(recs), c.InFlight, w.localBusy)
		}
		if len(recs) > w.max {
			s.fail("%s runs %d jobs with %d slots", w.name, len(recs), w.max)
		}
		perModel, others, perOwner := map[string]int{}, map[string]int{}, map[string]int{}
		for _, r := range recs {
			if held[r.Req.ID] == nil {
				s.fail("%s does not have job %s", w.name, r.Req.ID)
			}
			if w.draining && r.DispatchedAt.After(w.drainedAt) {
				s.fail("%s was given %s after it began to shut down", w.name, r.Req.ID)
			}
			if w.owner == "bob" && r.Req.Owner != "bob" {
				for _, o := range recs {
					if o.Req.Owner == "bob" && o.DispatchedAt.Before(r.DispatchedAt) {
						s.fail("%s took %s's job while its owner was using it", w.name, r.Req.Owner)
					}
				}
				if w.localBusy > 0 && w.busySince.Before(r.DispatchedAt) {
					s.fail("%s took %s's job while busy with local work", w.name, r.Req.Owner)
				}
			}
			perModel[r.Req.Model]++
			if r.Req.Owner != w.owner {
				others[r.Req.Model]++
				perOwner[r.Req.Owner]++
			}
			if !s.policy.Pair(r.Req.Owner, c).Allowed || !simModelAllowed(r.Req.Owner, r.Req.Model) {
				s.fail("%s runs %s for %s, who may not use it", w.name, r.Req.Model, r.Req.Owner)
			}
		}
		for m, n := range perModel {
			if n > c.SlotsFor(m) {
				s.fail("%s runs %d of %s with %d slots", w.name, n, m, c.SlotsFor(m))
			}
			if res := (types.Pairing{Reserved: w.reserved}).ReservedFor(m); others[m] > 0 && others[m] > c.SlotsFor(m)-res {
				s.fail("%s runs %d of %s for others, reserving %d of %d", w.name, others[m], m, res, c.SlotsFor(m))
			}
		}
		if w.owner == "bob" {
			for o, n := range perOwner {
				if n > 1 {
					s.fail("%s runs %d for %s, limit 1", w.name, n, o)
				}
			}
		}
	}

	if n := len(where) - len(queued); n != alive {
		s.fail("%d jobs are running but only %d on connected clients", n, alive)
	}

	if !s.policy.opts.PrefixAffinity {
		s.checkNothingIdles(queued, clients, byClient)
	}
	s.checkAnswers()
}

// checkNothingIdles fails if a queued request could be running. It restates the
// placement rules without using any of the scheduler's code.
func (s *sim) checkNothingIdles(queued []types.InferenceRequest, clients map[string]types.ClientSummary, running map[string][]hub.InFlightRecord) {
	s.t.Helper()
	aliases := s.policy.AliasTargets()
	for _, r := range queued {
		names := []string{r.Model}
		if r.Model == "any" {
			names = []string{"m1", "m2", "m3"}
		}
		for _, t := range aliases[r.Model] {
			names = append(names, t.Model)
		}
		for _, w := range s.live() {
			c, recs := clients[w.name], running[w.name]
			if w.draining || len(recs)+w.localBusy >= w.max || !s.policy.Pair(r.Owner, c).Allowed {
				continue
			}
			mine := r.Owner == w.owner
			ownerBusy, same := w.localBusy > 0, 0
			for _, x := range recs {
				ownerBusy = ownerBusy || x.Req.Owner == w.owner
				if x.Req.Owner == r.Owner {
					same++
				}
			}
			if !mine && w.owner == "bob" && (ownerBusy || same > 0) {
				continue
			}
			for _, m := range names {
				// The end of a rate limit is only noticed at the next tick.
				if !c.Models[m] || !simModelAllowed(r.Owner, m) || len(r.AllowedModels) > 0 && !r.ModelAllowed(m) || time.Now().Before(w.limited[m].Add(6*time.Second)) {
					continue
				}
				n, others := 0, 0
				for _, x := range recs {
					if x.Req.Model == m {
						n++
						if x.Req.Owner != w.owner {
							others++
						}
					}
				}
				res := (types.Pairing{Reserved: w.reserved}).ReservedFor(m)
				if n < c.SlotsFor(m) && (mine || res == 0 || others < c.SlotsFor(m)-res) {
					raw, _ := json.Marshal(r.Messages)
					s.fail("%s waits for %s while %s has room for it", promptRE.FindString(string(raw)), m, w.name)
				}
			}
		}
	}
}

// checkAnswers fails unless every finished call got exactly the text one worker
// produced for it from start to finish, or an error with a reason.
func (s *sim) checkAnswers() {
	s.t.Helper()
	for _, c := range s.calls {
		c.mu.Lock()
		if !c.finished || c.canceled {
			c.mu.Unlock()
			continue
		}
		switch {
		case c.ended && c.failure == "":
			if !s.complete[c.prompt][c.text] {
				s.fail("%s was answered %q, which no worker said", c.prompt, c.text)
			}
		case c.status == http.StatusServiceUnavailable && strings.Contains(c.failure, "no worker"):
		case c.status == http.StatusForbidden:
		case c.status == http.StatusTooManyRequests && c.owner == "dave":
		case !s.harmed[c.prompt]:
			s.fail("%s failed without cause: %s", c.prompt, c.failure)
		}
		c.mu.Unlock()
	}
}

func runSim(t *testing.T, seed uint64, steps int) {
	synctest.Test(t, func(t *testing.T) {
		s, stop := newSim(t, seed)
		defer stop()
		for range 2 {
			s.connect()
		}
		s.check()
		for range steps {
			// Several events before settling, so that they overlap.
			for range 1 + s.rng.IntN(3) {
				s.step()
			}
			s.check()
		}
		// Everything accepted must still be answered once workers behave.
		for range 3 {
			s.connect()
		}
		s.check()
		for range 2000 {
			w, j := s.someJob()
			if j == nil {
				break
			}
			s.finish(w, j)
			s.check()
		}
		for _, c := range s.calls {
			if !c.done() {
				s.note("leftover %s model=%s owner=%s", c.prompt, c.model, c.owner)
				c.canceled = true
				c.cancel()
			}
		}
		s.check()
		if n := s.q.Len(); n != 0 {
			s.fail("%d requests left in the queue", n)
		}
	})
}

func TestModel(t *testing.T) {
	api.SetLogger(quiet())
	for i := range *modelSeeds {
		seed := *modelSeed + uint64(i)
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) { runSim(t, seed, *modelSteps) })
	}
}
