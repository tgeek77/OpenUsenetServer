package reader

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// StandaloneState persists subscriptions, read markers, identity, and NNTP
// server settings to a local JSON file when running without OpenUsenetServer.
type StandaloneState struct {
	mu   sync.Mutex
	path string
	data stateData
}

type stateData struct {
	Server        ServerConfig     `json:"server"`
	DisplayName   string           `json:"display_name"`
	Email         string           `json:"email"`
	Subscriptions []string         `json:"subscriptions"`
	ReadState     map[string]int64 `json:"read_state"`
}

// OpenStandaloneState loads state.json from dir (if dir is empty, stays in-memory).
// Env-supplied defaults are used only when no server host has been saved yet.
func OpenStandaloneState(dir string, defaults ServerConfig) (*StandaloneState, error) {
	st := &StandaloneState{
		data: stateData{
			Server:    defaults.Normalize(),
			ReadState: map[string]int64{},
		},
	}
	if strings.TrimSpace(dir) == "" {
		return st, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	st.path = filepath.Join(dir, "state.json")
	raw, err := os.ReadFile(st.path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, err
	}
	var loaded stateData
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return nil, err
	}
	if loaded.ReadState == nil {
		loaded.ReadState = map[string]int64{}
	}
	if strings.TrimSpace(loaded.Server.Host) == "" && strings.TrimSpace(defaults.Host) != "" {
		loaded.Server = defaults.Normalize()
	} else {
		loaded.Server = loaded.Server.Normalize()
	}
	st.data = loaded
	return st, nil
}

func (s *StandaloneState) saveLocked() error {
	if s.path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *StandaloneState) Server() ServerConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Server
}

func (s *StandaloneState) SaveServer(cfg ServerConfig, clearPassword bool) (ServerConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prevPass := s.data.Server.Password
	cfg = cfg.Normalize()
	if cfg.Password == "" && !clearPassword {
		cfg.Password = prevPass
	}
	if err := cfg.Validate(); err != nil {
		return ServerConfig{}, err
	}
	s.data.Server = cfg
	return cfg, s.saveLocked()
}

func (s *StandaloneState) Identity() (displayName, email string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.DisplayName, s.data.Email
}

func (s *StandaloneState) SaveIdentity(displayName, email string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.DisplayName = strings.TrimSpace(displayName)
	s.data.Email = strings.TrimSpace(email)
	return s.saveLocked()
}

func (s *StandaloneState) Subscriptions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]string(nil), s.data.Subscriptions...)
	sort.Strings(out)
	return out
}

func (s *StandaloneState) Subscribe(group string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	group = strings.TrimSpace(group)
	for _, g := range s.data.Subscriptions {
		if g == group {
			return nil
		}
	}
	s.data.Subscriptions = append(s.data.Subscriptions, group)
	sort.Strings(s.data.Subscriptions)
	return s.saveLocked()
}

func (s *StandaloneState) Unsubscribe(group string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	group = strings.TrimSpace(group)
	out := s.data.Subscriptions[:0]
	for _, g := range s.data.Subscriptions {
		if g != group {
			out = append(out, g)
		}
	}
	s.data.Subscriptions = out
	return s.saveLocked()
}

func (s *StandaloneState) GetReadState(group string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.ReadState[group]
}

func (s *StandaloneState) SetReadState(group string, num int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if num > s.data.ReadState[group] {
		s.data.ReadState[group] = num
		return s.saveLocked()
	}
	return nil
}
