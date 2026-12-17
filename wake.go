package main

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// reachable reports whether a backend is answering, probed in its
// own dialect (SPEC.md section 23.4): Ollama backends answer
// GET /api/version; openai backends answer GET /health — up means
// HTTP 200, whether or not a model is currently loaded (a chat
// request triggers the load).
func reachable(client *http.Client, b BackendCfg) bool {
	path := "/api/version"
	if b.IsOpenAI() {
		path = "/health"
	}
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(b.URL, "/")+path, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// sendMagic sends one Wake-on-LAN magic packet for mac to each broadcast
// address on UDP port 9.
func sendMagic(mac string, broadcasts []string) error {
	macBytes, err := net.ParseMAC(mac)
	if err != nil {
		return fmt.Errorf("bad mac %q: %w", mac, err)
	}
	packet := make([]byte, 0, 102)
	for i := 0; i < 6; i++ {
		packet = append(packet, 0xff)
	}
	for i := 0; i < 16; i++ {
		packet = append(packet, macBytes...)
	}
	if len(broadcasts) == 0 {
		broadcasts = []string{"255.255.255.255"}
	}
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return err
	}
	defer conn.Close()
	for _, addr := range broadcasts {
		ua, err := net.ResolveUDPAddr("udp", addr+":9")
		if err != nil {
			continue
		}
		_, _ = conn.WriteToUDP(packet, ua)
	}
	return nil
}

// sendMagicFn is sendMagic behind a variable so tests can observe
// wake sends without emitting packets.
var sendMagicFn = sendMagic

// wakeTargets lists the backends a mode can route to: its default
// plus every backend a role is assigned to, sorted for determinism.
func wakeTargets(cfg *Config, mode ModeCfg) []string {
	set := map[string]bool{mode.Default: true}
	for _, backend := range mode.Roles {
		set[backend] = true
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// wakeAhead sends one magic packet to each of the mode's machines
// that is asleep, wakeable, and allowed to wake in this mode
// (SPEC.md section 18). It runs when a mode is explicitly set, so
// machines are warm before the first request arrives; it never runs
// at startup or on a TTL fallback, and it does not wait for machines
// to come up — requests still go through ensureUp as before.
func (d *Dispatcher) wakeAhead(modeName string) {
	mode, ok := d.cfg.Modes[modeName]
	if !ok || !mode.Wake {
		return
	}
	for _, name := range wakeTargets(d.cfg, mode) {
		b := d.cfg.Backends[name]
		if b.MAC == "" || reachable(d.probeClient, b) {
			continue
		}
		// The machine is up but its service is unhealthy: a magic
		// packet cannot help it, and the failure penalty already
		// steers traffic away (section 32.2).
		if d.backendServiceDown(name, mode) {
			d.logf("WAKE-AHEAD-SKIP backend=%s mode=%s reason=service-down", name, modeName)
			continue
		}
		if err := sendMagicFn(b.MAC, b.WOLBroadcasts); err != nil {
			d.logf("WAKE-AHEAD-FAIL backend=%s err=%v", name, err)
			continue
		}
		d.logf("WAKE-AHEAD backend=%s mode=%s", name, modeName)
		d.activity.add(activityEntry{Kind: "wake", Mode: modeName, Backend: name, Detail: "wake-ahead on mode switch"})
	}
}

// waker coalesces wake attempts per backend and remembers when the
// last attempt finished, so repeat requests can skip another full
// wake wait (section 32.1).
type waker struct {
	mu       sync.Mutex
	locks    map[string]*sync.Mutex
	lastWake map[string]time.Time
}

func newWaker() *waker {
	return &waker{locks: map[string]*sync.Mutex{}, lastWake: map[string]time.Time{}}
}

func (w *waker) lockFor(name string) *sync.Mutex {
	w.mu.Lock()
	defer w.mu.Unlock()
	l, ok := w.locks[name]
	if !ok {
		l = &sync.Mutex{}
		w.locks[name] = l
	}
	return l
}

// noteWake records that a wake attempt for name finished (success or
// failure) at at.
func (w *waker) noteWake(name string, at time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lastWake[name] = at
}

// recentlyWoken reports whether a wake attempt for name finished less
// than cooldown ago.
func (w *waker) recentlyWoken(name string, now time.Time, cooldown time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	at, ok := w.lastWake[name]
	return ok && now.Sub(at) < cooldown
}

// wakeCooldown is how long after a completed wake attempt a repeat
// request may not start another one. One wake cycle per wake timeout
// keeps repeated traffic to a dead backend from re-blocking for the
// full timeout on every request (section 32.1).
func (d *Dispatcher) wakeCooldown() time.Duration {
	if d.cfg.WakeTimeoutDur > 0 {
		return d.cfg.WakeTimeoutDur
	}
	return 150 * time.Second
}

// serviceDownWindow is the failure window over which a recorded
// service-down observation suppresses magic packets (section 32.2).
func (d *Dispatcher) serviceDownWindow(mode ModeCfg) time.Duration {
	if policy, ok := mode.autoPolicy(); ok && policy.FailureWindowSec > 0 {
		return time.Duration(policy.FailureWindowSec * float64(time.Second))
	}
	return time.Duration(defaultFailureWindowSec * float64(time.Second))
}

// backendServiceDown reports whether the failure tracker holds a
// recent upstream-error observation for name: the machine answered,
// so it is up and only its service is unhealthy.
func (d *Dispatcher) backendServiceDown(name string, mode ModeCfg) bool {
	if d.failures == nil {
		return false
	}
	return d.failures.serviceDownWithin(name, time.Now(), d.serviceDownWindow(mode))
}

// ensureUp returns true when the backend is answering. When it is down,
// it wakes it only if the backend has a MAC and the mode allows waking
// (SPEC.md section 5.2); otherwise it returns false immediately. A
// recent completed wake attempt suppresses a repeat attempt for one
// wake timeout (section 32.1), and a service-down observation
// suppresses magic packets entirely (section 32.2).
func (d *Dispatcher) ensureUp(name string, mode ModeCfg) bool {
	b := d.cfg.Backends[name]
	if reachable(d.probeClient, b) {
		return true
	}
	if b.MAC == "" || !mode.Wake {
		return false
	}
	// Fail promptly when the machine is known to be up with an
	// unhealthy service: waking cannot help, and the failure
	// penalty steers auto traffic away.
	if d.backendServiceDown(name, mode) {
		d.logf("WAKE-SKIP backend=%s reason=service-down", name)
		return false
	}
	lock := d.waker.lockFor(name)
	lock.Lock()
	defer lock.Unlock()
	if reachable(d.probeClient, b) {
		return true
	}
	// Re-check under the lock: a peer may have recorded service-down
	// or completed a wake while this request waited.
	if d.backendServiceDown(name, mode) {
		d.logf("WAKE-SKIP backend=%s reason=service-down", name)
		return false
	}
	if d.waker.recentlyWoken(name, time.Now(), d.wakeCooldown()) {
		d.logf("WAKE-SKIP backend=%s reason=cooldown", name)
		return false
	}
	// Record the attempt when it ends (not when it starts) so that
	// requests that waited on this wake see the cooldown too.
	defer d.waker.noteWake(name, time.Now())
	d.logf("WAKE backend=%s mac=%s", name, b.MAC)
	deadline := time.Now().Add(d.cfg.WakeTimeoutDur)
	lastSent := time.Time{}
	for time.Now().Before(deadline) {
		if time.Since(lastSent) >= 30*time.Second {
			if err := sendMagicFn(b.MAC, b.WOLBroadcasts); err != nil {
				d.logf("WAKE-FAIL backend=%s err=%v", name, err)
				return false
			}
			lastSent = time.Now()
		}
		time.Sleep(5 * time.Second)
		if reachable(d.wakeProbeClient, b) {
			d.logf("WAKE-OK backend=%s", name)
			return true
		}
	}
	return false
}
