package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Section 31 stage B tests: preempt-by-abort. The controller
// tests drive the rule directly against a fake clock — the
// threshold, the longest-running selection, the
// would-actually-unblock test, one abort per wait, the
// per-backend cooldown — and the proxy tests run the whole path
// against fake backends: the Gondola-held child context, the
// 499 outcome before headers, the truncated stream after them,
// and the aborted generation's exclusion from the output
// priors.

// fakeGen is one simulated admitted generation: an acquire plus
// a registration, the way the proxy wires them, with a cancel
// that counts its calls.
type fakeGen struct {
	cancelCalls atomic.Int32
	cancel      context.CancelFunc
}

func startFakeGen(t *testing.T, d *Dispatcher, size int, class priorityClass, model string) (uint64, *fakeGen) {
	t.Helper()
	a := d.admit
	id := d.now.add(inflightEntry{Requested: model, Backend: "box", Path: "/api/chat", Class: class.String()})
	if _, err := a.acquire(context.Background(), "box", size, class, false, nil, id); err != nil {
		t.Fatalf("generation acquire: %v", err)
	}
	g := &fakeGen{}
	_, cancel := context.WithCancel(context.Background())
	g.cancel = func() { g.cancelCalls.Add(1); cancel() }
	a.registerGen(id, "box", size, class, model, g.cancel)
	return id, g
}

// unwindGen simulates the aborted (or completed) generation's
// handler returning: registration dropped, charge released.
func unwindGen(d *Dispatcher, id uint64, size int) {
	d.admit.unregisterGen(id)
	d.admit.release("box", size)
}

func abortTestController(t *testing.T, base time.Time) (*Dispatcher, *fakeClock) {
	t.Helper()
	d := admissionTestDispatcher(t, "http://127.0.0.1:1", 1000)
	clock := &fakeClock{now: base}
	d.admit.nowFn = clock.Now
	d.admit.abortWait = time.Minute
	return d, clock
}

func TestAbortFiresAfterThreshold(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	genID, gen := startFakeGen(t, d, 900, classBackground, "coder-model")
	waiterID := d.now.add(inflightEntry{Requested: "brain-model", Backend: "box", Path: "/api/chat", Class: "interactive"})
	chW := acquireAsync(a, context.Background(), 500, classInteractive, false, nil, waiterID)
	waitForCond(t, "interactive waiter queued", func() bool { return a.queued("box") == 1 })

	// Before the threshold the backstop does not move, however
	// long the generation has already run.
	clock.Set(base.Add(59 * time.Second))
	time.Sleep(1300 * time.Millisecond) // at least one probe tick
	if got := gen.cancelCalls.Load(); got != 0 {
		t.Fatalf("abort fired before the threshold (%d cancels)", got)
	}

	// Past it, the one blocking background generation is
	// aborted — and the waiter is admitted only when the
	// generation's unwind releases its charge: the abort is a
	// cancellation, not a budget transfer.
	clock.Set(base.Add(61 * time.Second))
	waitForCond(t, "abort fired", func() bool { return gen.cancelCalls.Load() == 1 })
	if ms, ok := a.genAbort(genID); !ok || ms != 61000 {
		t.Fatalf("genAbort = (%d, %v), want (61000, true)", ms, ok)
	}
	assertNotAdmitted(t, chW, "waiter before the aborted generation unwinds")
	unwindGen(d, genID, 900)
	awaitAdmitted(t, chW, "interactive waiter")
	if got := d.inflight.charged("box"); got != 500 {
		t.Fatalf("in-flight tokens = %d, want the waiter's 500", got)
	}
	a.release("box", 500)
}

func TestAbortWaiterClassGate(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	// Only a declared-interactive waiter can trigger an abort.
	// A normal or background waiter waits its turn, at any wait
	// length (an aged background waiter's effective class is
	// irrelevant here: aging moves queue position, not identity).
	for _, class := range []priorityClass{classNormal, classBackground} {
		d, clock := abortTestController(t, base)
		a := d.admit
		genID, gen := startFakeGen(t, d, 900, classBackground, "coder-model")
		ctx, cancel := context.WithCancel(context.Background())
		chW := acquireAsync(a, ctx, 500, class, false, nil, 0)
		waitForCond(t, "waiter queued", func() bool { return a.queued("box") == 1 })
		clock.Set(base.Add(300 * time.Second))
		time.Sleep(1300 * time.Millisecond)
		if got := gen.cancelCalls.Load(); got != 0 {
			t.Fatalf("class %s waiter triggered %d aborts, want 0", class, got)
		}
		cancel()
		select {
		case res := <-chW:
			if res.err == nil {
				t.Fatalf("class %s waiter: cancelled acquire returned no error", class)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("class %s waiter: cancelled acquire did not return", class)
		}
		unwindGen(d, genID, 900)
	}
}

func TestAbortSelectsLongestRunning(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	genAID, genA := startFakeGen(t, d, 400, classBackground, "coder-model")
	clock.Set(base.Add(10 * time.Second))
	genBID, genB := startFakeGen(t, d, 400, classBackground, "heavy-model")
	chW := acquireAsync(a, context.Background(), 500, classInteractive, false, nil, 0)
	waitForCond(t, "interactive waiter queued", func() bool { return a.queued("box") == 1 })

	// Either release alone would admit the waiter (800 - 400 +
	// 500 <= 1000); the longest-running generation is the one
	// deposed.
	clock.Set(base.Add(71 * time.Second))
	waitForCond(t, "abort fired", func() bool { return genA.cancelCalls.Load() == 1 })
	if got := genB.cancelCalls.Load(); got != 0 {
		t.Fatalf("younger generation aborted %d times, want 0 (longest-running is selected)", got)
	}
	unwindGen(d, genAID, 400)
	awaitAdmitted(t, chW, "interactive waiter")
	a.release("box", 500)
	unwindGen(d, genBID, 400)
}

func TestAbortNoAbortWhenReleaseWouldNotUnblock(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	// The budget is held mostly by a normal generation: freeing
	// the background one still leaves the waiter unadmittable,
	// so Gondola does not kill work that is not the obstacle.
	_, genNormal := startFakeGen(t, d, 700, classNormal, "named-model")
	_, genBg := startFakeGen(t, d, 200, classBackground, "coder-model")
	ctx, cancel := context.WithCancel(context.Background())
	chW := acquireAsync(a, ctx, 500, classInteractive, false, nil, 0)
	waitForCond(t, "interactive waiter queued", func() bool { return a.queued("box") == 1 })
	clock.Set(base.Add(300 * time.Second))
	time.Sleep(1300 * time.Millisecond)
	if got := genBg.cancelCalls.Load(); got != 0 {
		t.Fatalf("background generation aborted %d times although its release would not unblock the waiter", got)
	}
	if got := genNormal.cancelCalls.Load(); got != 0 {
		t.Fatalf("normal generation aborted %d times, want never", got)
	}
	cancel()
	select {
	case <-chW:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
}

func TestAbortOnePerWait(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	genAID, genA := startFakeGen(t, d, 400, classBackground, "coder-model")
	_, genB := startFakeGen(t, d, 400, classBackground, "heavy-model")
	chW := acquireAsync(a, context.Background(), 500, classInteractive, false, nil, 0)
	waitForCond(t, "interactive waiter queued", func() bool { return a.queued("box") == 1 })

	clock.Set(base.Add(61 * time.Second))
	waitForCond(t, "first abort fired", func() bool { return genA.cancelCalls.Load() == 1 })

	// The first generation has not unwound, the waiter still
	// waits, and the cooldown is long past: the wait has spent
	// its one abort, and the second generation is not deposed
	// for the same wait.
	clock.Set(base.Add(300 * time.Second))
	time.Sleep(1300 * time.Millisecond)
	if got := genB.cancelCalls.Load(); got != 0 {
		t.Fatalf("second abort for the same wait fired (%d), want one per wait", got)
	}
	unwindGen(d, genAID, 400)
	awaitAdmitted(t, chW, "interactive waiter")
	a.release("box", 500)
}

func TestAbortCooldown(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	genAID, genA := startFakeGen(t, d, 600, classBackground, "coder-model")
	genBID, genB := startFakeGen(t, d, 300, classBackground, "heavy-model")
	chW1 := acquireAsync(a, context.Background(), 200, classInteractive, false, nil, 0)
	waitForCond(t, "first waiter queued", func() bool { return a.queued("box") == 1 })
	clock.Set(base.Add(30 * time.Second))
	chW2 := acquireAsync(a, context.Background(), 800, classInteractive, false, nil, 0)
	waitForCond(t, "second waiter queued", func() bool { return a.queued("box") == 2 })

	// The first waiter's threshold crossing aborts the
	// longest-running generation; its unwind admits the first
	// waiter, whose completion leaves the second still blocked
	// by the younger generation.
	clock.Set(base.Add(61 * time.Second))
	waitForCond(t, "first abort fired", func() bool { return genA.cancelCalls.Load() == 1 })
	unwindGen(d, genAID, 600)
	awaitAdmitted(t, chW1, "first waiter")
	a.release("box", 200)

	// The second waiter has now waited its own 60s — but the
	// abort at base+61s started a 60s per-backend cooldown, and
	// inside it no second abort fires.
	clock.Set(base.Add(90 * time.Second))
	time.Sleep(1300 * time.Millisecond)
	if got := genB.cancelCalls.Load(); got != 0 {
		t.Fatalf("abort fired inside the cooldown (%d), want 0", got)
	}
	// Past the cooldown, the backstop moves again.
	clock.Set(base.Add(125 * time.Second))
	waitForCond(t, "post-cooldown abort fired", func() bool { return genB.cancelCalls.Load() == 1 })
	unwindGen(d, genBID, 300)
	awaitAdmitted(t, chW2, "second waiter")
	a.release("box", 800)
}

func TestAbortWaiterGoneBeforeThreshold(t *testing.T) {
	base := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	d, clock := abortTestController(t, base)
	a := d.admit

	_, gen := startFakeGen(t, d, 900, classBackground, "coder-model")
	ctx, cancel := context.WithCancel(context.Background())
	chW := acquireAsync(a, ctx, 500, classInteractive, false, nil, 0)
	waitForCond(t, "interactive waiter queued", func() bool { return a.queued("box") == 1 })
	clock.Set(base.Add(30 * time.Second))
	cancel() // the waiter leaves before its threshold
	select {
	case res := <-chW:
		if res.err == nil {
			t.Fatal("departed waiter's acquire returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("departed waiter's acquire did not return")
	}
	clock.Set(base.Add(300 * time.Second))
	time.Sleep(1300 * time.Millisecond)
	if got := gen.cancelCalls.Load(); got != 0 {
		t.Fatalf("abort fired for a waiter who already left (%d)", got)
	}
}

// --- proxy-level tests ---

// abortBackend is a fake backend that holds a configured number
// of POSTs — pre-headers, or after one streamed chunk — until
// the request's context dies (which is how it observes Gondola
// cancelling its upstream call), and answers the rest.
type abortBackend struct {
	srv     *httptest.Server
	mu      sync.Mutex
	bodies  [][]byte
	hold    atomic.Int32 // POSTs still to hold
	stream  bool         // held POSTs stream one chunk before holding
	chunk   string
	answer  func(reqBody []byte) []byte // nil: echo the request body
	release chan struct{}               // cleanup unblocks held handlers unconditionally
}

func newAbortBackend(stream bool, chunk string, answer func([]byte) []byte) *abortBackend {
	b := &abortBackend{stream: stream, chunk: chunk, answer: answer, release: make(chan struct{})}
	b.srv = httptest.NewServer(http.HandlerFunc(b.handle))
	return b
}

func (b *abortBackend) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet { // reachability probe
		w.WriteHeader(http.StatusOK)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	b.mu.Lock()
	b.bodies = append(b.bodies, raw)
	b.mu.Unlock()
	if b.hold.Add(-1) >= 0 {
		if b.stream {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(b.chunk))
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-b.release:
		}
		return
	}
	resp := raw
	if b.answer != nil {
		resp = b.answer(raw)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp)
}

func (b *abortBackend) received() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.bodies)
}

func (b *abortBackend) body(i int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.bodies[i])
}

func (b *abortBackend) close() {
	close(b.release)
	b.srv.Close()
}

type proxyResult struct {
	status int
	body   string
	err    error
}

func postFull(url string, ctx context.Context, body string) chan proxyResult {
	ch := make(chan proxyResult, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
		if err != nil {
			ch <- proxyResult{err: err}
			return
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- proxyResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		ch <- proxyResult{status: resp.StatusCode, body: string(raw), err: err}
	}()
	return ch
}

func awaitProxyResult(t *testing.T, ch chan proxyResult, what string) proxyResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s: request error: %v", what, res.err)
		}
		return res
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: did not complete", what)
		return proxyResult{}
	}
}

func TestProxyAbortPreHeaders(t *testing.T) {
	backend := newAbortBackend(false, "", nil)
	backend.hold.Store(1)

	d := priorityTestDispatcher(t, backend.srv.URL, 2000, "abort_wait_sec: 1\n")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	defer backend.close()
	url := srv.URL + "/api/chat"

	// A background coder generation is admitted and sits in
	// prefill at the backend. An interactive brain request
	// queues behind it; past the 1s threshold the backstop
	// aborts the coder generation, whose client — still
	// connected, still waiting — receives the honest answer.
	chCoder := postFull(url, context.Background(), roleChatBody("coder"))
	waitForCond(t, "coder at backend", func() bool { return backend.received() == 1 })
	chBrain := postFull(url, context.Background(), roleChatBody("brain"))
	waitForCond(t, "brain queued", func() bool { return d.admit.queued("box") == 1 })

	resCoder := awaitProxyResult(t, chCoder, "aborted coder request")
	if resCoder.status != statusClientClosedRequest {
		t.Fatalf("aborted request status = %d, want 499", resCoder.status)
	}
	if !strings.Contains(resCoder.body, "generation aborted for interactive priority") {
		t.Fatalf("aborted request body = %q, want the abort error", resCoder.body)
	}
	resBrain := awaitProxyResult(t, chBrain, "interactive waiter")
	if resBrain.status != http.StatusOK {
		t.Fatalf("interactive waiter status = %d, want 200 after the abort admitted it", resBrain.status)
	}

	// The record: a 499 route entry under the abort label, and
	// no response entry for the aborted request — there was no
	// response.
	waitForCond(t, "abort record", func() bool { return hasDetail(d, "aborted for interactive priority") })
	matches := entriesMatching(d, func(e activityEntry) bool { return e.Detail == "aborted for interactive priority" })
	if len(matches) != 1 || matches[0].Kind != "route" || matches[0].Status != statusClientClosedRequest || matches[0].Requested != "coder" {
		t.Fatalf("abort records = %+v, want one route/499 for the coder request", matches)
	}
	if got := len(entriesMatching(d, func(e activityEntry) bool {
		return e.Kind == "response" && e.Served == "coder-model"
	})); got != 0 {
		t.Fatalf("response entries for the aborted request = %d, want 0", got)
	}
	if hasDetail(d, "backend connect failed") || hasDetail(d, "client canceled while generating") {
		t.Fatal("the abort was recorded under a cancellation or connect-failure label")
	}
	if got := d.inflight.charged("box"); got != 0 {
		t.Fatalf("in-flight tokens after the abort and completion = %d, want 0 (charge fully released)", got)
	}
}

func TestProxyAbortMidStream(t *testing.T) {
	chunk := "{\"eval_count\":99999,\"partial\":true}\n"
	backend := newAbortBackend(true, chunk, nil)
	backend.hold.Store(1)

	d := priorityTestDispatcher(t, backend.srv.URL, 2000, "abort_wait_sec: 1\n")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	defer backend.close()
	url := srv.URL + "/api/chat"

	// The coder generation is streaming: its first chunk is
	// already the client's when the brain request queues and
	// the threshold crosses.
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(roleChatBody("coder")))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("coder request failed before streaming: %v", err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(chunk))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("reading first chunk: %v", err)
	}
	if string(got) != chunk {
		t.Fatalf("first chunk = %q, want %q", got, chunk)
	}

	chBrain := postFull(url, context.Background(), roleChatBody("brain"))
	waitForCond(t, "brain queued", func() bool { return d.admit.queued("box") == 1 })
	waitForCond(t, "abort record", func() bool { return hasDetail(d, "aborted for interactive priority") })

	// The stream simply stops: no terminal chunk, no invented
	// finish — the bytes the client holds are exactly the bytes
	// sent before the abort.
	rest, _ := io.ReadAll(resp.Body)
	if len(rest) != 0 {
		t.Fatalf("client received %q after the first chunk, want a truncated stream", rest)
	}
	resBrain := awaitProxyResult(t, chBrain, "interactive waiter")
	if resBrain.status != http.StatusOK {
		t.Fatalf("interactive waiter status = %d, want 200", resBrain.status)
	}

	// The route entry — added with the backend's 200 when the
	// stream began — is rewritten by the abort: 499, the abort
	// label, and no measured token count, so the partial
	// generation's 99999 eval_count reaches neither the record
	// nor the priors.
	routes := entriesMatching(d, func(e activityEntry) bool { return e.Kind == "route" && e.Requested == "coder" })
	if len(routes) != 1 || routes[0].Status != statusClientClosedRequest || routes[0].Detail != "aborted for interactive priority" {
		t.Fatalf("coder route entries = %+v, want one rewritten to 499/aborted", routes)
	}
	if routes[0].EvalCount != 0 {
		t.Fatalf("aborted route entry EvalCount = %d, want 0 (no partial counters recorded)", routes[0].EvalCount)
	}
	if got := len(entriesMatching(d, func(e activityEntry) bool {
		return e.Kind == "response" && e.Served == "coder-model"
	})); got != 0 {
		t.Fatalf("response entries for the aborted request = %d, want 0", got)
	}
	if hasDetail(d, "client canceled while generating") {
		t.Fatal("the abort was recorded as a client cancellation")
	}
}

func TestProxyAbortPriorsUnchanged(t *testing.T) {
	evalBody := func([]byte) []byte {
		return []byte(`{"model":"coder-model","message":{"role":"assistant","content":"done"},"done":true,"eval_count":100,"prompt_eval_count":10}`)
	}
	backend := newAbortBackend(false, "", evalBody)

	// Budget 1000, deliberately: with the prior trusted, the
	// big coder generation's estimate drops to ~700 (its output
	// priced at the prior, not the cap), while the brain
	// request's ~1112 estimate is oversize against the budget
	// and can only run alone — so it queues behind the
	// generation, and only the abort admits it.
	d := priorityTestDispatcher(t, backend.srv.URL, 1000, "abort_wait_sec: 1\n")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	defer backend.close()
	url := srv.URL + "/api/chat"

	// Five genuine coder completions at eval_count 100 build a
	// trusted prior for the pair.
	for i := 0; i < 5; i++ {
		res := awaitProxyResult(t, postFull(url, context.Background(),
			`{"model":"coder","messages":[{"role":"user","content":"hi"}]}`), "prior-building completion")
		if res.status != http.StatusOK {
			t.Fatalf("completion %d status = %d, want 200", i, res.status)
		}
	}
	priors := d.outputPriors(AutoCfg{})
	if got := priors[priorKey("box", "coder-model")]; got != 100 {
		t.Fatalf("prior before the abort = %d, want 100", got)
	}

	// An aborted coder generation contributes nothing: no
	// response entry, and the prior stands exactly where the
	// genuine completions left it.
	backend.hold.Store(1)
	chCoder := postFull(url, context.Background(), roleChatBody("coder"))
	waitForCond(t, "coder at backend", func() bool { return backend.received() == 6 })
	chBrain := postFull(url, context.Background(), roleChatBody("brain"))
	waitForCond(t, "brain queued", func() bool { return d.admit.queued("box") == 1 })
	resCoder := awaitProxyResult(t, chCoder, "aborted coder request")
	if resCoder.status != statusClientClosedRequest {
		t.Fatalf("aborted request status = %d, want 499", resCoder.status)
	}
	if res := awaitProxyResult(t, chBrain, "interactive waiter"); res.status != http.StatusOK {
		t.Fatalf("interactive waiter status = %d, want 200", res.status)
	}
	if got := len(entriesMatching(d, func(e activityEntry) bool {
		return e.Kind == "response" && e.Served == "coder-model"
	})); got != 5 {
		t.Fatalf("coder response entries = %d, want the original 5", got)
	}
	priors = d.outputPriors(AutoCfg{})
	if got := priors[priorKey("box", "coder-model")]; got != 100 {
		t.Fatalf("prior after the abort = %d, want 100 (aborted generations teach the estimator nothing)", got)
	}
}

func TestProxyAbortClampedGenerationStillAbortable(t *testing.T) {
	backend := newAbortBackend(false, "", nil)
	backend.hold.Store(1)

	d := priorityTestDispatcher(t, backend.srv.URL, 2000, "abort_wait_sec: 1\n")
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()
	defer backend.close()
	url := srv.URL + "/api/chat"

	// The clamp and the abort compose: the coder request's
	// fantasy cap is rewritten to the background ceiling before
	// proxying (the backend's copy proves it), and the clamped
	// generation is exactly as abortable as an unclamped one.
	clampedBody := `{"model":"coder","messages":[{"role":"user","content":"` + strings.Repeat("x", 2400) + `"}],"max_tokens":999999}`
	chCoder := postFull(url, context.Background(), clampedBody)
	waitForCond(t, "coder at backend", func() bool { return backend.received() == 1 })
	if got := backend.body(0); !strings.Contains(got, `"max_tokens":2048`) {
		t.Fatalf("backend received %q, want the cap clamped to 2048", got)
	}
	chBrain := postFull(url, context.Background(), roleChatBody("brain"))
	waitForCond(t, "brain queued", func() bool { return d.admit.queued("box") == 1 })
	resCoder := awaitProxyResult(t, chCoder, "aborted clamped request")
	if resCoder.status != statusClientClosedRequest {
		t.Fatalf("aborted clamped request status = %d, want 499", resCoder.status)
	}
	if res := awaitProxyResult(t, chBrain, "interactive waiter"); res.status != http.StatusOK {
		t.Fatalf("interactive waiter status = %d, want 200", res.status)
	}
}

// --- config and settings ---

func abortConfigDispatcher(t *testing.T, extra string) *Dispatcher {
	t.Helper()
	cfgText := fmt.Sprintf(`
backends:
  box:
    url: http://127.0.0.1:1
    default_model: named-model
    max_context: 1000
roles:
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
%s`, filepath.Join(t.TempDir(), "mode.json"), extra)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func TestAbortWaitConfig(t *testing.T) {
	d := abortConfigDispatcher(t, "")
	if got := d.cfg.abortWait(); got != 60*time.Second {
		t.Fatalf("default abortWait = %v, want 60s", got)
	}
	if got := d.admit.abortWait; got != 60*time.Second {
		t.Fatalf("controller abortWait = %v, want 60s", got)
	}
	d = abortConfigDispatcher(t, "abort_wait_sec: 5\n")
	if got := d.cfg.abortWait(); got != 5*time.Second {
		t.Fatalf("configured abortWait = %v, want 5s", got)
	}
	cfgText := `
backends:
  box: {url: "http://127.0.0.1:1", default_model: m}
roles:
  brain: {default: m}
default_mode: home
modes:
  home: {default: box}
abort_wait_sec: -1
server:
  listen: 127.0.0.1:0
  state_file: /tmp/mode.json
`
	if _, err := parseConfig([]byte(cfgText)); err == nil || !strings.Contains(err.Error(), "abort_wait_sec") {
		t.Fatalf("negative abort_wait_sec error = %v, want a startup error naming the field", err)
	}
}

func TestSettingsRoundTripPreservesAbortWait(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "dispatcher.yaml")
	cfgText := fmt.Sprintf(`
backends:
  box: {url: "http://127.0.0.1:1", default_model: m}
roles:
  brain: {default: m}
default_mode: home
modes:
  home: {default: box}
abort_wait_sec: 7
server:
  listen: 127.0.0.1:0
  state_file: %s
  admin_token: sekrit
`, filepath.Join(dir, "mode.json"))
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher(cfg)
	d.cfgPath = cfgPath
	if err := os.WriteFile(cfgPath, []byte(cfgText), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, d, "GET", "/admin/settings", "sekrit", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	var got struct {
		Settings settingsDoc `json:"settings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Settings.AbortWaitSec != 7 {
		t.Fatalf("settings doc dropped abort_wait_sec: %+v", got.Settings)
	}
	body, _ := json.Marshal(map[string]any{"settings": got.Settings, "renames": map[string]string{}})
	rec = doReq(t, d, "PUT", "/admin/settings", "sekrit", string(body))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT settings: got %d (%s)", rec.Code, rec.Body.String())
	}
	saved, err := d.loadSavedConfig()
	if err != nil {
		t.Fatal(err)
	}
	if saved.AbortWaitSec != 7 {
		t.Fatalf("saved abort_wait_sec = %d, want 7 (a console save must not drop it)", saved.AbortWaitSec)
	}
}
