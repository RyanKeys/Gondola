package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Section 30 stage C tests: the honest outcome labels (section
// 30.4). A client that leaves is recorded as a client that left —
// 499 while queued, "client canceled while generating" once
// proxied — and 502 "backend connect failed" is reserved for a
// genuine backend failure with the client still present.

func entriesMatching(d *Dispatcher, pred func(activityEntry) bool) []activityEntry {
	var out []activityEntry
	for _, e := range d.activity.recent(activityCapacity) {
		if pred(e) {
			out = append(out, e)
		}
	}
	return out
}

func hasDetail(d *Dispatcher, detail string) bool {
	return len(entriesMatching(d, func(e activityEntry) bool { return e.Detail == detail })) > 0
}

func TestProxyQueuedCancelRecords499(t *testing.T) {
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
	// The trace (section 30.4): a 499 route entry labelled as a
	// queued cancellation, its Ms the wait — and no response
	// entry, because there was no response.
	waitForCond(t, "499 record", func() bool { return hasDetail(d, "client canceled while queued") })
	matches := entriesMatching(d, func(e activityEntry) bool { return e.Detail == "client canceled while queued" })
	if len(matches) != 1 {
		t.Fatalf("queued-cancel records = %d, want 1", len(matches))
	}
	rec := matches[0]
	if rec.Kind != "route" || rec.Status != statusClientClosedRequest || rec.Backend != "box" || rec.Requested != "named-model" {
		t.Fatalf("queued-cancel record = %+v, want route/499/box/named-model", rec)
	}
	if rec.Ms <= 0 {
		t.Fatalf("queued-cancel record Ms = %d, want the positive wait", rec.Ms)
	}
	if hasDetail(d, "backend connect failed") {
		t.Fatal("a queued cancellation was recorded as a backend connect failure")
	}
	if got := len(entriesMatching(d, func(e activityEntry) bool { return e.Kind == "response" })); got != 0 {
		t.Fatalf("response entries for a never-proxied request = %d, want 0", got)
	}
	if got := backend.received(); got != 1 {
		t.Fatalf("backend received %d requests, want 1 (the cancelled request was never proxied)", got)
	}
	backend.open()
	select {
	case res := <-ch1:
		if res.err != nil {
			t.Fatalf("first request failed: %v", res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first request did not complete")
	}
}

func TestProxyMidGenerationCancelLabel(t *testing.T) {
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body) // a read body is what lets the server notice a disconnect
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"partial":true}`))
		w.(http.Flusher).Flush()
		// Hold the stream open until the client leaves (or the
		// test lets go): the release channel keeps cleanup from
		// ever deadlocking on the handler.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer backend.Close()
	defer close(release)

	d := admissionTestDispatcher(t, backend.URL, 0)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/chat",
		strings.NewReader(`{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed before streaming: %v", err)
	}
	buf := make([]byte, 64)
	if _, err := resp.Body.Read(buf); err != nil {
		t.Fatalf("reading first chunk: %v", err)
	}
	cancel() // the client leaves mid-generation
	_ = resp.Body.Close()

	waitForCond(t, "canceled-while-generating response entry", func() bool {
		return len(entriesMatching(d, func(e activityEntry) bool {
			return e.Kind == "response" && e.Detail == "client canceled while generating"
		})) == 1
	})
	if hasDetail(d, "backend connect failed") {
		t.Fatal("a mid-generation cancellation was recorded as a backend connect failure")
	}
	// The route entry keeps the backend's real status: the
	// backend did its job; the client left.
	routes := entriesMatching(d, func(e activityEntry) bool { return e.Kind == "route" })
	if len(routes) != 1 || routes[0].Status != http.StatusOK {
		t.Fatalf("route entries = %+v, want one with the backend's 200", routes)
	}
}

func TestProxyConnectCancelLabel(t *testing.T) {
	var posts atomic.Int32
	release := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe
			w.WriteHeader(http.StatusOK)
			return
		}
		posts.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // a read body is what lets the server notice a disconnect
		// Never send headers; die with the client's context
		// (or when the test lets go, so cleanup cannot hang).
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer backend.Close()
	defer close(release)

	d := admissionTestDispatcher(t, backend.URL, 0)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	ch := postAsync(srv.URL+"/api/chat", ctx, `{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`)
	waitForCond(t, "request at backend", func() bool { return posts.Load() == 1 })
	cancel() // the client leaves while the upstream call is in flight
	select {
	case res := <-ch:
		if res.err == nil {
			t.Fatalf("cancelled request returned no error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled request did not return")
	}
	waitForCond(t, "canceled-while-generating route entry", func() bool {
		return len(entriesMatching(d, func(e activityEntry) bool {
			return e.Kind == "route" && e.Detail == "client canceled while generating" && e.Status == statusClientClosedRequest
		})) == 1
	})
	if hasDetail(d, "backend connect failed") {
		t.Fatal("a client cancellation in flight was recorded as a backend connect failure")
	}
}

func TestProxyGenuineConnectFailureStays502(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe passes...
			w.WriteHeader(http.StatusOK)
			return
		}
		// ...but the proxied request dies at the transport:
		// hijack and slam the connection shut.
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer backend.Close()

	d := admissionTestDispatcher(t, backend.URL, 0)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/chat", "application/json",
		strings.NewReader(`{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(raw), "backend connect failed") {
		t.Fatalf("genuine failure response = %d %q, want 502 backend connect failed", resp.StatusCode, raw)
	}
	matches := entriesMatching(d, func(e activityEntry) bool { return e.Detail == "backend connect failed" })
	if len(matches) != 1 || matches[0].Status != http.StatusBadGateway {
		t.Fatalf("connect-fail records = %+v, want one 502", matches)
	}
	if got := len(entriesMatching(d, func(e activityEntry) bool { return e.Status == statusClientClosedRequest })); got != 0 {
		t.Fatalf("499 records for a genuine failure = %d, want 0", got)
	}
}

func TestProxyNormalCompletionLabelsUnchanged(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet { // reachability probe
			w.WriteHeader(http.StatusOK)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer backend.Close()

	d := admissionTestDispatcher(t, backend.URL, 0)
	srv := httptest.NewServer(d.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/chat", "application/json",
		strings.NewReader(`{"model":"named-model","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	waitForCond(t, "response entry", func() bool {
		return len(entriesMatching(d, func(e activityEntry) bool { return e.Kind == "response" })) == 1
	})
	responses := entriesMatching(d, func(e activityEntry) bool { return e.Kind == "response" })
	if !strings.HasPrefix(responses[0].Detail, "response complete") {
		t.Fatalf("response detail = %q, want the completion summary", responses[0].Detail)
	}
	routes := entriesMatching(d, func(e activityEntry) bool { return e.Kind == "route" })
	if len(routes) != 1 || routes[0].Status != http.StatusOK || routes[0].Detail != "" {
		t.Fatalf("route entries = %+v, want one clean 200", routes)
	}
}
