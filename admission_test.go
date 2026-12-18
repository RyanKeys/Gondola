package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Section 30 stage A tests: per-backend token-budget admission —
// the accounting, the FIFO queue, the oversize-alone rule, the
// unset-budget pass-through, queued-cancel removal, the wake
// gate, and named-model pass-through under queueing (model and
// body byte-identical, response bytes identical).

func admissionTestDispatcher(t *testing.T, upURL string, maxContext int) *Dispatcher {
	t.Helper()
	ctxLine := ""
	if maxContext > 0 {
		ctxLine = fmt.Sprintf("    max_context: %d\n", maxContext)
	}
	cfgText := fmt.Sprintf(`
backends:
  box:
    url: %s
    default_model: named-model
%sroles:
  brain:
    default: brain-model
    overrides: {box: named-model}
default_mode: home
modes:
  home:
    default: box
server:
  listen: 127.0.0.1:0
  state_file: %s
`, upURL, ctxLine, filepath.Join(t.TempDir(), "mode.json"))
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

type acquireResult struct {
	oversize bool
	err      error
}

func acquireAsync(a *admissionController, ctx context.Context, size int, class priorityClass, mayWake bool, up func() bool, nowID uint64) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		over, err := a.acquire(ctx, "box", size, class, mayWake, up, nowID)
		ch <- acquireResult{over, err}
	}()
	return ch
}

func waitForCond(t *testing.T, what string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func assertNotAdmitted(t *testing.T, ch chan acquireResult, what string) {
	t.Helper()
	select {
	case res := <-ch:
		t.Fatalf("%s admitted unexpectedly (oversize=%v err=%v)", what, res.oversize, res.err)
	case <-time.After(250 * time.Millisecond):
	}
}

func awaitAdmitted(t *testing.T, ch chan acquireResult, what string) acquireResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s: acquire failed: %v", what, res.err)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: not admitted within 5s", what)
		return acquireResult{}
	}
}

func TestAdmissionBudgetAccounting(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 65536)
	a := d.admit
	if got := a.budget("box"); got != 65536 {
		t.Fatalf("budget = %d, want 65536", got)
	}
	ctx := context.Background()
	idA := d.now.add(inflightEntry{Requested: "named-model", Backend: "box", Path: "/api/chat"})
	over, err := a.acquire(ctx, "box", 40000, classNormal, false, nil, idA)
	if err != nil || over {
		t.Fatalf("first acquire = (oversize=%v, err=%v), want admitted, not oversize", over, err)
	}
	if got := d.inflight.charged("box"); got != 40000 {
		t.Fatalf("in-flight tokens = %d, want 40000", got)
	}
	// B does not fit beside A (40000 + 40000 > 65536): it queues,
	// visibly, at position 1.
	idB := d.now.add(inflightEntry{Requested: "named-model", Backend: "box", Path: "/api/chat"})
	chB := acquireAsync(a, ctx, 40000, classNormal, false, nil, idB)
	assertNotAdmitted(t, chB, "B")
	if got := a.queued("box"); got != 1 {
		t.Fatalf("queued = %d, want 1", got)
	}
	snap := d.now.snapshot()
	if len(snap) != 2 || snap[1].QueuePosition != 1 {
		t.Fatalf("registry snapshot = %+v, want B at queue position 1", snap)
	}
	// Admission happens as in-flight work completes.
	a.release("box", 40000)
	res := awaitAdmitted(t, chB, "B")
	if res.oversize {
		t.Fatalf("B admitted as oversize, want normal admission")
	}
	if got := d.inflight.charged("box"); got != 40000 {
		t.Fatalf("in-flight tokens after B admitted = %d, want 40000 (B's charge)", got)
	}
	if got := d.now.snapshot()[1].QueuePosition; got != 0 {
		t.Fatalf("B queue position after admission = %d, want 0", got)
	}
	a.release("box", 40000)
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after drain = %d, want 0", got)
	}
}

func TestAdmissionFIFOOrder(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	ctx := context.Background()
	if _, err := a.acquire(ctx, "box", 60, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	chB := acquireAsync(a, ctx, 60, classNormal, false, nil, 0)
	waitForCond(t, "B queued", func() bool { return a.queued("box") == 1 })
	chC := acquireAsync(a, ctx, 60, classNormal, false, nil, 0)
	waitForCond(t, "C queued", func() bool { return a.queued("box") == 2 })
	a.release("box", 60)
	awaitAdmitted(t, chB, "B")
	assertNotAdmitted(t, chC, "C (FIFO: B's admission refilled the budget)")
	a.release("box", 60)
	awaitAdmitted(t, chC, "C")
	a.release("box", 60)
}

func TestAdmissionOversizeAlone(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	ctx := context.Background()
	// Oversize against an empty backend: admitted at once, alone.
	over, err := a.acquire(ctx, "box", 150, classNormal, false, nil, 0)
	if err != nil || !over {
		t.Fatalf("oversize acquire = (oversize=%v, err=%v), want admitted oversize", over, err)
	}
	// While it runs, even a small request queues — the oversize
	// request owns the backend until it completes.
	chSmall := acquireAsync(a, ctx, 10, classNormal, false, nil, 0)
	waitForCond(t, "small queued", func() bool { return a.queued("box") == 1 })
	assertNotAdmitted(t, chSmall, "small behind oversize")
	// A second oversize request queues behind the small one
	// (FIFO), and is admitted only when the backend is empty.
	chBig := acquireAsync(a, ctx, 200, classNormal, false, nil, 0)
	waitForCond(t, "big queued", func() bool { return a.queued("box") == 2 })
	a.release("box", 150)
	awaitAdmitted(t, chSmall, "small")
	assertNotAdmitted(t, chBig, "second oversize (backend not empty)")
	a.release("box", 10)
	res := awaitAdmitted(t, chBig, "second oversize")
	if !res.oversize {
		t.Fatalf("second oversize admitted without the oversize flag")
	}
	a.release("box", 200)
}

func TestAdmissionQueuedCancelRemoval(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	if _, err := a.acquire(context.Background(), "box", 90, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	idB := d.now.add(inflightEntry{Requested: "named-model", Backend: "box", Path: "/api/chat"})
	ctx, cancel := context.WithCancel(context.Background())
	chB := acquireAsync(a, ctx, 50, classNormal, false, nil, idB)
	waitForCond(t, "B queued", func() bool { return a.queued("box") == 1 })
	cancel()
	select {
	case res := <-chB:
		if res.err == nil {
			t.Fatalf("cancelled acquire returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled acquire did not return")
	}
	if got := a.queued("box"); got != 0 {
		t.Fatalf("queued after cancel = %d, want 0", got)
	}
	if got := d.inflight.charged("box"); got != 90 {
		t.Fatalf("in-flight tokens after cancel = %d, want 90 (the cancelled request never held budget)", got)
	}
	if got := d.now.snapshot()[0].QueuePosition; got != 0 {
		t.Fatalf("cancelled entry queue position = %d, want 0", got)
	}
	// The next admission proceeds as if B had never queued.
	a.release("box", 90)
	if _, err := a.acquire(context.Background(), "box", 50, classNormal, false, nil, 0); err != nil {
		t.Fatalf("acquire after cancel+release: %v", err)
	}
	a.release("box", 50)
}

func TestAdmissionWakeGate(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 65536)
	a := d.admit
	var upFlag atomic.Bool
	upFlag.Store(true)
	up := func() bool { return upFlag.Load() }
	ctx := context.Background()
	if _, err := a.acquire(ctx, "box", 60000, classNormal, false, up, 0); err != nil {
		t.Fatal(err)
	}
	// B queues behind A. The backend then "dies": when A
	// completes, B must NOT be admitted into a dead backend it
	// cannot wake — it waits, unfailed, for the backend's return.
	chB := acquireAsync(a, ctx, 40000, classNormal, false, up, 0)
	waitForCond(t, "B queued", func() bool { return a.queued("box") == 1 })
	upFlag.Store(false)
	a.release("box", 60000)
	assertNotAdmitted(t, chB, "B (backend down, may not wake)")
	if got := a.queued("box"); got != 1 {
		t.Fatalf("queued while backend down = %d, want 1 (still waiting, not failed)", got)
	}
	upFlag.Store(true)
	awaitAdmitted(t, chB, "B after backend returns")
	a.release("box", 40000)

	// The same queue with wake rights: the head request is
	// admitted while the backend is still down — the proxy's
	// ordinary wake path follows, so the queue never holds a
	// wake hostage.
	if _, err := a.acquire(ctx, "box", 60000, classNormal, false, up, 0); err != nil {
		t.Fatal(err)
	}
	chC := acquireAsync(a, ctx, 40000, classNormal, true, up, 0)
	waitForCond(t, "C queued", func() bool { return a.queued("box") == 1 })
	upFlag.Store(false)
	a.release("box", 60000)
	res := awaitAdmitted(t, chC, "C (may wake)")
	if res.oversize {
		t.Fatalf("C admitted as oversize, want normal")
	}
	a.release("box", 40000)
}

func TestAdmissionEstimate(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 65536)
	_, mode := d.modes.Current()
	// No history: the cap stands when present; the 512 fallback
	// stands when it is not (section 26.11a behaviour, reused).
	if got := d.admissionEstimate(mode, "named-model", "", "box", "named-model", 100, 34000); got != 34100 {
		t.Fatalf("estimate with cap, no history = %d, want 34100", got)
	}
	if got := d.admissionEstimate(mode, "named-model", "", "box", "named-model", 100, 0); got != 612 {
		t.Fatalf("estimate with no cap, no history = %d, want 612", got)
	}
	// With a trusted prior (~100 measured tokens), the 34000 cap
	// is only a ceiling: the reservation is the prior, not the
	// cap — the exact case that made the incident's estimates
	// explode.
	for i := 0; i < 5; i++ {
		d.activity.add(activityEntry{Kind: "response", Backend: "box", Served: "named-model", EvalCount: 100})
	}
	if got := d.admissionEstimate(mode, "named-model", "", "box", "named-model", 100, 34000); got != 200 {
		t.Fatalf("estimate with prior = %d, want 200 (cap demoted to ceiling)", got)
	}
}

// gatedBackend holds every POST until released, echoing each
// request body back verbatim, and records what it received.
type gatedBackend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  [][]byte
	release chan struct{}
	once    sync.Once
}

func newGatedBackend() *gatedBackend {
	g := &gatedBackend{release: make(chan struct{})}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.bodies = append(g.bodies, raw)
		g.mu.Unlock()
		<-g.release
		_, _ = w.Write(raw)
	}))
	return g
}

func (g *gatedBackend) received() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.bodies)
}

func (g *gatedBackend) body(i int) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return string(g.bodies[i])
}

func (g *gatedBackend) open() { g.once.Do(func() { close(g.release) }) }

func postAsync(url string, ctx context.Context, body string) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			ch <- acquireResult{err: err}
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- acquireResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		ch <- acquireResult{oversize: string(raw) == body, err: err}
	}()
	return ch
}

// bigChatBody builds a named-model chat request whose estimated
// size is ~600 input tokens + the 512 no-history output fallback
// = 1112 — oversize against the 1000-token test budget.
func bigChatBody() string {
	return `{"model":"named-model","messages":[{"role":"user","content":"` + strings.Repeat("x", 2400) + `"}]}`
}

func TestProxyAdmissionNamedModelPassThrough(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	d := admissionTestDispatcher(t, backend.srv.URL, 1000)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"
	body := bigChatBody()

	// The first request is oversize against the budget and is
	// admitted alone; the backend holds it.
	ch1 := postAsync(url, context.Background(), body)
	waitForCond(t, "first request at backend", func() bool { return backend.received() == 1 })
	// The second identical request cannot be admitted while the
	// first is in flight: it waits in gondola's queue and never
	// reaches the backend.
	ch2 := postAsync(url, context.Background(), body)
	waitForCond(t, "second request queued", func() bool { return d.admit.queued("box") == 1 })
	if got := backend.received(); got != 1 {
		t.Fatalf("backend received %d requests while the second queued, want 1", got)
	}
	snap := d.now.snapshot()
	if len(snap) != 2 {
		t.Fatalf("registry = %d entries, want 2", len(snap))
	}
	if snap[1].QueuePosition != 1 || snap[1].EstTokens != 1112 {
		t.Fatalf("queued entry = position %d est %d, want position 1 est 1112", snap[1].QueuePosition, snap[1].EstTokens)
	}
	if snap[1].Requested != "named-model" || snap[1].Served != "named-model" {
		t.Fatalf("queued named model altered: requested=%q served=%q", snap[1].Requested, snap[1].Served)
	}
	// Release: both complete, and the queued request emerges
	// byte-identical — model and body exactly as sent.
	backend.open()
	for i, ch := range []chan acquireResult{ch1, ch2} {
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("request %d failed: %v", i+1, res.err)
			}
			if !res.oversize { // postAsync reports body equality in this field
				t.Fatalf("request %d response was not the echoed request body", i+1)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d did not complete", i+1)
		}
	}
	if got := backend.body(1); got != body {
		t.Fatalf("queued request reached the backend altered:\ngot  %q\nwant %q", got, body)
	}
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after drain = %d, want 0", got)
	}
}

func TestProxyNoBudgetNeverQueues(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	d := admissionTestDispatcher(t, backend.srv.URL, 0) // no max_context: no admission control
	if got := d.admit.budget("box"); got != 0 {
		t.Fatalf("budget without max_context = %d, want 0", got)
	}
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"
	body := bigChatBody()
	ch1 := postAsync(url, context.Background(), body)
	ch2 := postAsync(url, context.Background(), body)
	// Both requests pass straight through to the backend, which
	// holds them: no queueing, timing identical to pre-section-30.
	waitForCond(t, "both requests at backend", func() bool { return backend.received() == 2 })
	if got := d.admit.queued("box"); got != 0 {
		t.Fatalf("queued on a budgetless backend = %d, want 0", got)
	}
	backend.open()
	for _, ch := range []chan acquireResult{ch1, ch2} {
		select {
		case res := <-ch:
			if res.err != nil {
				t.Fatalf("request failed: %v", res.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("request did not complete")
		}
	}
}

func TestProxyQueuedClientCancel(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	d := admissionTestDispatcher(t, backend.srv.URL, 1000)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"
	body := bigChatBody()

	ch1 := postAsync(url, context.Background(), body)
	waitForCond(t, "first request at backend", func() bool { return backend.received() == 1 })
	ctx, cancel := context.WithCancel(context.Background())
	ch2 := postAsync(url, ctx, body)
	waitForCond(t, "second request queued", func() bool { return d.admit.queued("box") == 1 })
	cancel() // the client walks away while queued
	select {
	case res := <-ch2:
		if res.err == nil {
			t.Fatalf("cancelled queued request returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled queued request did not return")
	}
	waitForCond(t, "queue drained after cancel", func() bool { return d.admit.queued("box") == 0 })
	backend.open()
	select {
	case res := <-ch1:
		if res.err != nil {
			t.Fatalf("first request failed: %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not complete")
	}
	if got := backend.received(); got != 1 {
		t.Fatalf("backend received %d requests, want 1 (the cancelled request was never proxied)", got)
	}
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after drain = %d, want 0", got)
	}
}
