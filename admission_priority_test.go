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
	"testing"
	"time"
)

// Section 30 stage B tests: priority classes — the role/header
// signal, class ordering at admission, aging, FIFO within a
// class, no preemption of a generating request, and the header's
// consumption at the proxy (never forwarded upstream).

// priorityTestDispatcher builds a dispatcher whose single backend
// carries the given budget (0 = none) and whose config declares
// all four roles the section 30.2 table names, so role requests
// for brain and coder route to distinct served models on box.
func priorityTestDispatcher(t *testing.T, upURL string, maxContext int, extra string) *Dispatcher {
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
    overrides: {box: brain-model}
  coder:
    default: coder-model
    overrides: {box: coder-model}
  heavy:
    default: heavy-model
    overrides: {box: heavy-model}
  utility:
    default: utility-model
    overrides: {box: utility-model}
default_mode: home
modes:
  home:
    default: box
server:
  listen: 127.0.0.1:0
  state_file: %s
%s`, upURL, ctxLine, filepath.Join(t.TempDir(), "mode.json"), extra)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func TestPriorityClassSignal(t *testing.T) {
	d := priorityTestDispatcher(t, "http://127.0.0.1:1", 0, "")
	cfg := d.cfg
	req := func(model string, headers map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/api/chat", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		return r
	}
	cases := []struct {
		name       string
		routeModel string
		cls        *classification
		headers    map[string]string
		want       priorityClass
	}{
		{"role brain", "brain", nil, nil, classInteractive},
		{"role utility", "utility", nil, nil, classNormal},
		{"role coder", "coder", nil, nil, classBackground},
		{"role heavy", "heavy", nil, nil, classBackground},
		{"classified brain", "brain", &classification{Class: "brain"}, nil, classInteractive},
		{"classified utility", "utility", &classification{Class: "utility"}, nil, classNormal},
		{"classified coder", "coder", &classification{Class: "coder"}, nil, classBackground},
		{"named model", "named-model", nil, nil, classNormal},
		{"model-less", "", nil, nil, classNormal},
		{"pin is normal", "named-model", nil, map[string]string{"X-Backend": "box"}, classNormal},
		{"pin over role", "brain", nil, map[string]string{"X-Backend": "box"}, classNormal},
		{"header raises coder", "coder", nil, map[string]string{"X-Priority": "interactive"}, classInteractive},
		{"header lowers brain", "brain", nil, map[string]string{"X-Priority": "background"}, classBackground},
		{"header normalises case", "coder", nil, map[string]string{"X-Priority": " Normal "}, classNormal},
		{"invalid header ignored (coder)", "coder", nil, map[string]string{"X-Priority": "urgent"}, classBackground},
		{"invalid header ignored (brain)", "brain", nil, map[string]string{"X-Priority": "urgent"}, classInteractive},
		{"empty header ignored", "coder", nil, map[string]string{"X-Priority": ""}, classBackground},
	}
	for _, tc := range cases {
		if got := requestPriorityClass(cfg, req(tc.routeModel, tc.headers), tc.routeModel, tc.cls); got != tc.want {
			t.Errorf("%s: class = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestQueueAgingConfig(t *testing.T) {
	// Negative is a startup error.
	if _, err := parseConfig([]byte(`
backends:
  box: {url: "http://127.0.0.1:1", default_model: m}
default_mode: home
modes:
  home: {default: box}
queue_aging_sec: -5
server: {listen: "127.0.0.1:0", state_file: "x.json"}
`)); err == nil || !strings.Contains(err.Error(), "queue_aging_sec") {
		t.Fatalf("negative queue_aging_sec: err = %v, want a queue_aging_sec startup error", err)
	}
	// Omitted: the documented 300s default reaches the controller.
	d := priorityTestDispatcher(t, "http://127.0.0.1:1", 100, "")
	if d.admit.aging != 300*time.Second {
		t.Fatalf("default aging = %v, want 300s", d.admit.aging)
	}
	// Explicit: honoured as given.
	d2 := priorityTestDispatcher(t, "http://127.0.0.1:1", 100, "queue_aging_sec: 42\n")
	if d2.admit.aging != 42*time.Second {
		t.Fatalf("explicit aging = %v, want 42s", d2.admit.aging)
	}
}

func TestAdmissionPriorityOrdering(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	ctx := context.Background()
	if _, err := a.acquire(ctx, "box", 100, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	// Arrival order is background, normal, interactive — the
	// reverse of admission order.
	chB := acquireAsync(a, ctx, 60, classBackground, false, nil, 0)
	waitForCond(t, "background queued", func() bool { return a.queued("box") == 1 })
	chN := acquireAsync(a, ctx, 60, classNormal, false, nil, 0)
	waitForCond(t, "normal queued", func() bool { return a.queued("box") == 2 })
	chI := acquireAsync(a, ctx, 60, classInteractive, false, nil, 0)
	waitForCond(t, "interactive queued", func() bool { return a.queued("box") == 3 })
	// Budget frees in slices: interactive first, then normal,
	// then background — each admission refills the budget, so the
	// next class waits for the next completion.
	a.release("box", 100)
	awaitAdmitted(t, chI, "interactive")
	assertNotAdmitted(t, chN, "normal (interactive's admission refilled the budget)")
	assertNotAdmitted(t, chB, "background")
	a.release("box", 60)
	awaitAdmitted(t, chN, "normal")
	assertNotAdmitted(t, chB, "background")
	a.release("box", 60)
	awaitAdmitted(t, chB, "background")
	a.release("box", 60)
}

func TestAdmissionPriorityFIFOWithinClass(t *testing.T) {
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	ctx := context.Background()
	if _, err := a.acquire(ctx, "box", 100, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	ch1 := acquireAsync(a, ctx, 60, classBackground, false, nil, 0)
	waitForCond(t, "first background queued", func() bool { return a.queued("box") == 1 })
	ch2 := acquireAsync(a, ctx, 60, classBackground, false, nil, 0)
	waitForCond(t, "second background queued", func() bool { return a.queued("box") == 2 })
	a.release("box", 100)
	awaitAdmitted(t, ch1, "first background (FIFO within class)")
	assertNotAdmitted(t, ch2, "second background")
	a.release("box", 60)
	awaitAdmitted(t, ch2, "second background")
	a.release("box", 60)
}

// fakeClock is a manually advanced clock for aging tests: the
// controller's nowFn reads it, so enqueue times and aging steps
// are exact, with no real-time waiting on step boundaries.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Set(t time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = t
}

func TestAdmissionAgingPromotion(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()

	// A background waiter aged one step stands in the normal
	// FIFO at its ORIGINAL enqueue time — ahead of a normal
	// request that arrived later — and the registry shows the
	// promotion while it waits.
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a := d.admit
	clock := &fakeClock{now: base}
	a.nowFn = clock.Now
	a.aging = time.Minute
	if _, err := a.acquire(ctx, "box", 100, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	idB := d.now.add(inflightEntry{Requested: "named-model", Backend: "box", Path: "/api/chat", Class: classBackground.String()})
	chB := acquireAsync(a, ctx, 60, classBackground, false, nil, idB)
	waitForCond(t, "background queued", func() bool { return a.queued("box") == 1 })
	clock.Set(base.Add(30 * time.Second))
	chN := acquireAsync(a, ctx, 60, classNormal, false, nil, 0)
	waitForCond(t, "normal queued", func() bool { return a.queued("box") == 2 })
	clock.Set(base.Add(61 * time.Second)) // background has aged one step: effective normal
	waitForCond(t, "registry shows aged class", func() bool {
		for _, v := range d.now.snapshot() {
			if v.ID == idB {
				return v.PriorityClass == "background" && v.EffectiveClass == "normal" && v.QueuePosition == 1
			}
		}
		return false
	})
	a.release("box", 100)
	awaitAdmitted(t, chB, "aged background (ahead of the later normal arrival)")
	assertNotAdmitted(t, chN, "normal")
	a.release("box", 60)
	awaitAdmitted(t, chN, "normal")
	a.release("box", 60)

	// Aged two steps, a background waiter stands in the
	// interactive FIFO at its original enqueue time — ahead of
	// an interactive request that arrived after it.
	d2 := admissionTestDispatcher(t, "http://127.0.0.1:1", 100)
	a2 := d2.admit
	clock2 := &fakeClock{now: base}
	a2.nowFn = clock2.Now
	a2.aging = time.Minute
	if _, err := a2.acquire(ctx, "box", 100, classNormal, false, nil, 0); err != nil {
		t.Fatal(err)
	}
	chB2 := acquireAsync(a2, ctx, 60, classBackground, false, nil, 0)
	waitForCond(t, "background queued", func() bool { return a2.queued("box") == 1 })
	clock2.Set(base.Add(121 * time.Second)) // effective interactive now
	chI2 := acquireAsync(a2, ctx, 60, classInteractive, false, nil, 0)
	waitForCond(t, "interactive queued", func() bool { return a2.queued("box") == 2 })
	a2.release("box", 100)
	awaitAdmitted(t, chB2, "aged background (ahead of the later interactive arrival)")
	assertNotAdmitted(t, chI2, "interactive")
	a2.release("box", 60)
	awaitAdmitted(t, chI2, "interactive")
	a2.release("box", 60)
}

// roleChatBody builds a role request whose estimated size is
// ~600 input tokens + the 512 no-history output fallback = 1112 —
// oversize against the 1000-token proxy-test budget, so exactly
// one is ever in flight and the next one queues.
func roleChatBody(role string) string {
	return `{"model":"` + role + `","messages":[{"role":"user","content":"` + strings.Repeat("x", 2400) + `"}]}`
}

func postAsyncHeaders(url string, ctx context.Context, body string, headers map[string]string) chan acquireResult {
	ch := make(chan acquireResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			ch <- acquireResult{err: err}
			return
		}
		for k, v := range headers {
			req.Header.Set(k, v)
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

func awaitProxy(t *testing.T, ch chan acquireResult, what string) acquireResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s failed: %v", what, res.err)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not complete", what)
		return acquireResult{}
	}
}

func TestProxyPriorityNoPreemption(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	d := priorityTestDispatcher(t, backend.srv.URL, 1000, "")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"

	// A background coder turn is admitted and generating; the
	// backend holds it. An interactive brain request arriving
	// now must QUEUE — priority never interrupts a generation in
	// flight — and must not reach the backend until the coder
	// turn completes.
	chCoder := postAsync(url, context.Background(), roleChatBody("coder"))
	waitForCond(t, "coder at backend", func() bool { return backend.received() == 1 })
	chBrain := postAsync(url, context.Background(), roleChatBody("brain"))
	waitForCond(t, "brain queued", func() bool { return d.admit.queued("box") == 1 })
	if got := backend.received(); got != 1 {
		t.Fatalf("backend received %d requests while brain queued, want 1 (no preemption)", got)
	}
	snap := d.now.snapshot()
	if len(snap) != 2 {
		t.Fatalf("registry = %d entries, want 2", len(snap))
	}
	if snap[1].PriorityClass != "interactive" || snap[1].QueuePosition != 1 {
		t.Fatalf("queued brain entry = class %q position %d, want interactive at 1", snap[1].PriorityClass, snap[1].QueuePosition)
	}
	if snap[0].PriorityClass != "background" {
		t.Fatalf("generating coder entry class = %q, want background", snap[0].PriorityClass)
	}
	backend.open()
	awaitProxy(t, chCoder, "coder")
	awaitProxy(t, chBrain, "brain")
	// The backend saw the coder turn first and the brain turn
	// second: admission order followed completion, never
	// interrupted it.
	if got := backend.body(0); !strings.Contains(got, `"coder-model"`) {
		t.Fatalf("first backend request = %q, want the coder turn", got)
	}
	if got := backend.body(1); !strings.Contains(got, `"brain-model"`) {
		t.Fatalf("second backend request = %q, want the brain turn", got)
	}
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after drain = %d, want 0", got)
	}
}

func TestProxyPriorityHeaderOverrideAndNamedPassThrough(t *testing.T) {
	backend := newGatedBackend()
	defer backend.srv.Close()
	defer backend.open()

	d := priorityTestDispatcher(t, backend.srv.URL, 1000, "")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"
	namedBody := bigChatBody()

	// A named-model request (normal) is admitted and held. A
	// coder request carrying X-Priority: interactive queues
	// ahead of a second named-model request: the header raises
	// it past its background role default, end to end.
	ch1 := postAsync(url, context.Background(), namedBody)
	waitForCond(t, "first request at backend", func() bool { return backend.received() == 1 })
	chCoder := postAsyncHeaders(url, context.Background(), roleChatBody("coder"), map[string]string{"X-Priority": "interactive"})
	waitForCond(t, "coder queued", func() bool { return d.admit.queued("box") == 1 })
	chNamed := postAsync(url, context.Background(), namedBody)
	waitForCond(t, "named queued", func() bool { return d.admit.queued("box") == 2 })
	snap := d.now.snapshot()
	if len(snap) != 3 {
		t.Fatalf("registry = %d entries, want 3", len(snap))
	}
	byServed := map[string]inflightView{}
	for _, v := range snap {
		byServed[v.Served] = v
	}
	if v := byServed["coder-model"]; v.PriorityClass != "interactive" || v.QueuePosition != 1 {
		t.Fatalf("queued coder entry = class %q position %d, want interactive at 1 (header override)", v.PriorityClass, v.QueuePosition)
	}
	if v := byServed["named-model"]; v.QueuePosition != 2 {
		t.Fatalf("queued named entry position = %d, want 2", v.QueuePosition)
	}
	// The named-model entries carry the normal class — asserted
	// on the queued one, whose snapshot row is unambiguous.
	queuedNamed := snap[2]
	if queuedNamed.Requested != "named-model" || queuedNamed.PriorityClass != "normal" {
		t.Fatalf("queued named entry = requested %q class %q, want named-model/normal", queuedNamed.Requested, queuedNamed.PriorityClass)
	}
	backend.open()
	awaitProxy(t, ch1, "first named")
	awaitProxy(t, chCoder, "coder")
	awaitProxy(t, chNamed, "second named")
	// Admission order at the backend: the held named request,
	// then the raised coder turn, then the queued named request
	// — which emerges byte-identical, model and body untouched
	// by its wait (section 30.6).
	if got := backend.body(1); !strings.Contains(got, `"coder-model"`) {
		t.Fatalf("second backend request = %q, want the raised coder turn", got)
	}
	if got := backend.body(2); got != namedBody {
		t.Fatalf("queued named request reached the backend altered:\ngot  %q\nwant %q", got, namedBody)
	}
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after drain = %d, want 0", got)
	}
}

// headerBackend echoes every request and records the headers it
// arrived with.
type headerBackend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	headers []http.Header
}

func newHeaderBackend() *headerBackend {
	h := &headerBackend{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.headers = append(h.headers, r.Header.Clone())
		h.mu.Unlock()
		_, _ = w.Write(raw)
	}))
	return h
}

func TestProxyPriorityHeaderNotForwarded(t *testing.T) {
	backend := newHeaderBackend()
	defer backend.srv.Close()

	d := priorityTestDispatcher(t, backend.srv.URL, 0, "") // no budget: pass-through path
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	url := srv.URL + "/api/chat"
	body := `{"model":"brain","messages":[{"role":"user","content":"hi"}]}`

	// A valid X-Priority and a garbage one alike: the request is
	// served (an unrecognised value is ignored, never an error)
	// and the header is consumed by gondola — the backend never
	// sees it.
	for _, value := range []string{"background", "urgent"} {
		awaitProxy(t, postAsyncHeaders(url, context.Background(), body, map[string]string{"X-Priority": value}), "request with X-Priority: "+value)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if len(backend.headers) != 2 {
		t.Fatalf("backend saw %d requests, want 2", len(backend.headers))
	}
	for i, h := range backend.headers {
		if got := h.Get("X-Priority"); got != "" {
			t.Fatalf("request %d: X-Priority forwarded upstream as %q, want consumed", i+1, got)
		}
	}
}
