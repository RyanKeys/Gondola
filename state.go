package main

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

// ModeState persists the active mode. A missing or corrupt file means
// "start in the default mode" (SPEC.md section 8).
type ModeState struct {
	Mode  string    `json:"mode"`
	SetAt time.Time `json:"set_at"`
}

type StateStore struct {
	path string
	mu   sync.Mutex
}

func NewStateStore(path string) *StateStore { return &StateStore{path: path} }

func (s *StateStore) Get() (ModeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return ModeState{}, false
	}
	var st ModeState
	if err := json.Unmarshal(raw, &st); err != nil || st.Mode == "" {
		return ModeState{}, false
	}
	return st, true
}

func (s *StateStore) Set(mode string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.Marshal(ModeState{Mode: mode, SetAt: time.Now()})
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, raw, 0o600)
}

// ModeManager resolves the effective mode, applying TTL expiry.
// mu serializes effective-mode reads that may expire a TTL with
// explicit sets, so each real transition is observed exactly
// once. onChange, when installed by the Dispatcher, is called
// after mu is released for every successful transition — an
// explicit set and a TTL expiry alike (section 29).
type ModeManager struct {
	cfg      *Config
	store    *StateStore
	mu       sync.Mutex
	onChange func(from, to string)
}

func NewModeManager(cfg *Config, store *StateStore) *ModeManager {
	return &ModeManager{cfg: cfg, store: store}
}

type modeTransition struct{ from, to string }

func (m *ModeManager) notify(transitions []modeTransition) {
	if m.onChange == nil {
		return
	}
	for _, tr := range transitions {
		if tr.from != tr.to {
			m.onChange(tr.from, tr.to)
		}
	}
}

// currentLocked is Current with m.mu already held. The returned
// transition is non-nil only when this read successfully persisted
// a TTL fallback to a different mode.
func (m *ModeManager) currentLocked() (string, ModeCfg, *modeTransition) {
	st, ok := m.store.Get()
	if !ok {
		return m.cfg.DefaultMode, m.cfg.Modes[m.cfg.DefaultMode], nil
	}
	mc, defined := m.cfg.Modes[st.Mode]
	if !defined {
		return m.cfg.DefaultMode, m.cfg.Modes[m.cfg.DefaultMode], nil
	}
	if mc.TTLDur > 0 && !st.SetAt.IsZero() && time.Since(st.SetAt) > mc.TTLDur {
		var tr *modeTransition
		if err := m.store.Set(m.cfg.DefaultMode); err == nil && st.Mode != m.cfg.DefaultMode {
			tr = &modeTransition{from: st.Mode, to: m.cfg.DefaultMode}
		}
		return m.cfg.DefaultMode, m.cfg.Modes[m.cfg.DefaultMode], tr
	}
	return st.Mode, mc, nil
}

// Current returns the effective mode name and its config. A mode whose
// TTL has expired atomically falls back to the default mode.
func (m *ModeManager) Current() (string, ModeCfg) {
	m.mu.Lock()
	name, mode, tr := m.currentLocked()
	m.mu.Unlock()
	if tr != nil {
		m.notify([]modeTransition{*tr})
	}
	return name, mode
}

// ExpiresIn reports the remaining TTL of the active mode, or -1.
func (m *ModeManager) ExpiresIn() time.Duration {
	st, ok := m.store.Get()
	if !ok {
		return -1
	}
	mc, defined := m.cfg.Modes[st.Mode]
	if !defined || mc.TTLDur <= 0 {
		return -1
	}
	left := mc.TTLDur - time.Since(st.SetAt)
	if left < 0 {
		return 0
	}
	return left
}

func (m *ModeManager) Set(name string) error {
	if _, ok := m.cfg.Modes[name]; !ok {
		return &UnknownModeError{Name: name, Valid: m.cfg.ModeNames()}
	}
	m.mu.Lock()
	// Resolve the old effective mode first: a TTL that expired
	// before this explicit set is its own transition, and the
	// explicit set then transitions from the fallback.
	old, _, tr := m.currentLocked()
	err := m.store.Set(name)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	var transitions []modeTransition
	if tr != nil {
		transitions = append(transitions, *tr)
	}
	if old != name {
		transitions = append(transitions, modeTransition{from: old, to: name})
	}
	m.notify(transitions)
	return nil
}

type UnknownModeError struct {
	Name  string
	Valid []string
}

func (e *UnknownModeError) Error() string {
	return "unknown mode " + e.Name
}
