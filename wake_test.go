package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// Section 32 tests: the wake path remembers a completed attempt so
// repeat requests do not re-block for another wake timeout, and a
// service-down observation suppresses magic packets.

func wakeTestDispatcher(t *testing.T, timeout time.Duration) *Dispatcher {
	t.Helper()
	cfgText := fmt.Sprintf(`
backends:
  sleepy:
    url: http://127.0.0.1:1
    default_model: m1
    mac: "AA:BB:CC:DD:EE:01"
default_mode: home
modes:
  home:
    default: sleepy
    wake: true
server:
  listen: 127.0.0.1:0
  state_file: %s
  wake_timeout: %s
`, filepath.Join(t.TempDir(), "mode.json"), timeout)
	cfg, err := parseConfig([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}
	return NewDispatcher(cfg)
}

func stubMagic(t *testing.T) *int {
	t.Helper()
	var calls int
	old := sendMagicFn
	sendMagicFn = func(string, []string) error {
		calls++
		// End the wake loop after the first send; the tests care
		// that a packet was attempted, not how the loop polls.
		return fmt.Errorf("stop after send")
	}
	t.Cleanup(func() { sendMagicFn = old })
	return &calls
}

func TestEnsureUpWakesColdBackend(t *testing.T) {
	d := wakeTestDispatcher(t, 100*time.Millisecond)
	calls := stubMagic(t)
	mode := d.cfg.Modes["home"]

	if d.ensureUp("sleepy", mode) {
		t.Fatal("a down backend must not report up")
	}
	if *calls != 1 {
		t.Fatalf("a cold backend must be woken once, got %d magic sends", *calls)
	}
	if !d.waker.recentlyWoken("sleepy", time.Now(), d.wakeCooldown()) {
		t.Fatal("a completed wake attempt must start the cooldown")
	}
}

func TestEnsureUpCooldownSkipsRepeatWake(t *testing.T) {
	// A wide cooldown keeps the two calls comfortably inside it; the
	// stub ends each attempt before the loop can sleep.
	d := wakeTestDispatcher(t, 5*time.Second)
	calls := stubMagic(t)
	mode := d.cfg.Modes["home"]

	if d.ensureUp("sleepy", mode) {
		t.Fatal("first request: down backend must not report up")
	}
	if *calls != 1 {
		t.Fatalf("first request: want one magic send, got %d", *calls)
	}

	start := time.Now()
	if d.ensureUp("sleepy", mode) {
		t.Fatal("repeat request: down backend must not report up")
	}
	if *calls != 1 {
		t.Fatalf("repeat request inside the cooldown re-sent magic: %d sends", *calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("repeat request inside the cooldown blocked for %v", elapsed)
	}
}

func TestEnsureUpCooldownExpires(t *testing.T) {
	d := wakeTestDispatcher(t, 100*time.Millisecond)
	calls := stubMagic(t)
	mode := d.cfg.Modes["home"]

	d.waker.noteWake("sleepy", time.Now().Add(-d.wakeCooldown()-time.Second))
	if d.ensureUp("sleepy", mode) {
		t.Fatal("down backend must not report up")
	}
	if *calls != 1 {
		t.Fatalf("after the cooldown a cold backend must be woken, got %d sends", *calls)
	}
}

func TestEnsureUpJustWokenBackendAnsweredPromptly(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	d := wakeTestDispatcher(t, 100*time.Millisecond)
	calls := stubMagic(t)
	d.cfg.Backends["sleepy"] = BackendCfg{URL: up.URL, DefaultModel: "m1", MAC: "AA:BB:CC:DD:EE:01"}
	mode := d.cfg.Modes["home"]

	// A just-woken backend is answering: the cooldown must not
	// block it or trigger another packet.
	d.waker.noteWake("sleepy", time.Now())
	if !d.ensureUp("sleepy", mode) {
		t.Fatal("an answering backend must report up even inside the cooldown")
	}
	if *calls != 0 {
		t.Fatalf("an answering backend must not be magic-packeted, got %d sends", *calls)
	}
}

func TestEnsureUpSkipsWakeWhenServiceDown(t *testing.T) {
	d := wakeTestDispatcher(t, 100*time.Millisecond)
	calls := stubMagic(t)
	mode := d.cfg.Modes["home"]

	d.failures.recordServiceDown("sleepy", time.Now())
	start := time.Now()
	if d.ensureUp("sleepy", mode) {
		t.Fatal("service-down backend must not report up")
	}
	if *calls != 0 {
		t.Fatalf("a service-down backend must not be magic-packeted, got %d sends", *calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("service-down skip blocked for %v", elapsed)
	}

	// Wake-ahead obeys the same rule.
	d.wakeAhead("home")
	if *calls != 0 {
		t.Fatalf("wake-ahead must not packet a service-down backend, got %d sends", *calls)
	}

	// Once the observation ages out, the backend is wakeable again.
	d.failures.recordServiceDown("sleepy", time.Now().Add(-d.serviceDownWindow(mode)-time.Second))
	if d.ensureUp("sleepy", mode) {
		t.Fatal("down backend must not report up")
	}
	if *calls != 1 {
		t.Fatalf("after the service-down window a cold backend must be woken, got %d sends", *calls)
	}
}
