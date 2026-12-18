package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const ProvidersFilename = "llm-providers.json"

type providersDiskFile struct {
	DefaultProviderID string           `json:"defaultProviderId,omitempty"`
	Providers         []ProviderConfig `json:"providers"`
}

// Store persists outbound LLM provider configurations in <dataDir>/llm-providers.json.
type Store struct {
	mu        sync.RWMutex
	path      string
	defaultID string
	items     map[string]ProviderConfig
}

// OpenStore opens or initializes the provider configuration store.
func OpenStore(dataDir string) *Store {
	s := &Store{
		path:  filepath.Join(dataDir, ProvidersFilename),
		items: make(map[string]ProviderConfig),
	}
	s.load()
	return s
}

func (s *Store) load() {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return
	}
	var doc providersDiskFile
	if json.Unmarshal(raw, &doc) != nil {
		return
	}
	s.defaultID = strings.TrimSpace(doc.DefaultProviderID)
	for _, cfg := range doc.Providers {
		id := normalizeProviderID(cfg.ID)
		if id == "" {
			continue
		}
		cfg.ID = id
		if k, err := NormalizeKind(string(cfg.Kind)); err == nil {
			cfg.Kind = k
		}
		s.items[id] = cfg
	}
}

func (s *Store) saveLocked() error {
	if strings.TrimSpace(s.path) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	list := make([]ProviderConfig, 0, len(s.items))
	for _, cfg := range s.items {
		list = append(list, cfg)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	raw, err := json.MarshalIndent(providersDiskFile{
		DefaultProviderID: s.defaultID,
		Providers:         list,
	}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".llm-providers-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	ok = true
	return nil
}

func normalizeProviderID(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' || r == '.' {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

// Summarize returns a secret-free view of cfg.
func Summarize(cfg ProviderConfig) ProviderSummary {
	keys := make([]string, 0, len(cfg.Headers))
	for k := range cfg.Headers {
		if strings.TrimSpace(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return ProviderSummary{
		ID:            cfg.ID,
		Name:          cfg.Name,
		Kind:          cfg.Kind,
		BaseURL:       cfg.BaseURL,
		DefaultModel:  cfg.DefaultModel,
		ContextWindow: InferContextWindow(cfg.Kind, cfg.DefaultModel, cfg.ContextWindow),
		HasAPIKey:     strings.TrimSpace(cfg.APIKey) != "",
		APIKeyHint:    maskAPIKey(cfg.APIKey),
		HeaderKeys:    keys,
		TimeoutSec:    cfg.TimeoutSec,
		Enabled:       cfg.Enabled,
	}
}

// ListSummaries returns all configured providers without exposing secret keys.
func (s *Store) ListSummaries() ([]ProviderSummary, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ProviderSummary, 0, len(s.items))
	for _, cfg := range s.items {
		out = append(out, Summarize(cfg))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, s.defaultID
}

// Upsert validates and persists a provider config. If updating an existing provider
// with an empty APIKey, the previously saved APIKey is preserved.
func (s *Store) Upsert(cfg ProviderConfig) (ProviderSummary, error) {
	kind, err := NormalizeKind(string(cfg.Kind))
	if err != nil {
		return ProviderSummary{}, err
	}
	id := normalizeProviderID(cfg.ID)
	if id == "" {
		id = normalizeProviderID(cfg.Name)
	}
	if id == "" {
		return ProviderSummary{}, errors.New("INVALID_PROVIDER: id or name is required")
	}
	if strings.TrimSpace(cfg.Name) == "" {
		cfg.Name = id
	}
	cfg.ID = id
	cfg.Kind = kind
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.DefaultModel = strings.TrimSpace(cfg.DefaultModel)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.items[id]; ok {
		if cfg.APIKey == "" {
			cfg.APIKey = existing.APIKey
		}
		if len(cfg.Headers) == 0 && len(existing.Headers) > 0 {
			cfg.Headers = existing.Headers
		}
	}
	s.items[id] = cfg
	if err := s.saveLocked(); err != nil {
		return ProviderSummary{}, err
	}
	return Summarize(cfg), nil
}

// Delete removes a provider by ID.
func (s *Store) Delete(id string) error {
	clean := normalizeProviderID(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[clean]; !ok {
		return fmt.Errorf("PROVIDER_NOT_FOUND: %q", id)
	}
	delete(s.items, clean)
	if s.defaultID == clean {
		s.defaultID = ""
	}
	return s.saveLocked()
}

// SetDefault sets the default outbound provider ID (empty clears to webllm default).
func (s *Store) SetDefault(id string) error {
	clean := normalizeProviderID(id)
	s.mu.Lock()
	defer s.mu.Unlock()
	if clean != "" {
		if _, ok := s.items[clean]; !ok {
			return fmt.Errorf("PROVIDER_NOT_FOUND: %q", id)
		}
	}
	s.defaultID = clean
	return s.saveLocked()
}

// Resolve instantiates an enabled Provider by ID (or default if id is empty).
func (s *Store) Resolve(id string) (Provider, ProviderConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	target := normalizeProviderID(id)
	if target == "" {
		target = s.defaultID
	}
	if target == "" {
		return nil, ProviderConfig{}, errors.New("PROVIDER_NOT_CONFIGURED: no default LLM provider selected")
	}
	cfg, ok := s.items[target]
	if !ok {
		return nil, ProviderConfig{}, fmt.Errorf("PROVIDER_NOT_FOUND: %q", target)
	}
	if !cfg.Enabled {
		return nil, ProviderConfig{}, fmt.Errorf("PROVIDER_DISABLED: %q is disabled", target)
	}
	p, err := NewProvider(cfg)
	if err != nil {
		return nil, ProviderConfig{}, err
	}
	return p, cfg, nil
}
