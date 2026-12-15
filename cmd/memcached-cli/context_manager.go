package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yeqown/memcached"
)

// contextManager handles multiple memcached contexts
type contextManager struct {
	mu              sync.RWMutex
	contexts        map[string]*Context
	current         string
	path            string
	historyMaxLines int
	historyEnabled  bool

	currentClient  memcached.Client
	historyManager *kvCommandHistoryManager
	resetCurrent   func() string // callback to reset current context before saving
}

type storedConfig struct {
	Current         string              `json:"current"`
	HistoryMaxLines int                 `json:"history_max_lines"`
	HistoryEnabled  bool                `json:"history_enabled"`
	Contexts        map[string]*Context `json:"contexts"`
}

func readConfig(path string) (storedConfig, error) {
	cfg := storedConfig{Contexts: make(map[string]*Context)}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg.HistoryMaxLines = 10000
		cfg.HistoryEnabled = true
		return cfg, nil
	}
	if err != nil {
		return storedConfig{}, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return storedConfig{}, err
	}
	return cfg, nil
}

func (cfg storedConfig) save(path string) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// newContextManager creates a new context manager
func newContextManager() (*contextManager, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}

	path := filepath.Join(home, ".memcached-cli", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}

	cfg, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	m := &contextManager{
		contexts:        cfg.Contexts,
		current:         cfg.Current,
		path:            path,
		historyMaxLines: cfg.HistoryMaxLines,
		historyEnabled:  cfg.HistoryEnabled,
	}
	if m.current != "" {
		m.currentClient, err = createClient(m.contexts[m.current])
		if err != nil {
			return nil, err
		}
	}
	if m.historyEnabled {
		m.historyManager, err = newHistoryManager(true, m.historyMaxLines)
		if err != nil {
			return nil, err
		}
	}

	return m, nil
}

func (m *contextManager) close() error {
	m.save()

	if m.currentClient != nil {
		return m.currentClient.Close()
	}

	return nil
}

// save writes contexts to disk
func (m *contextManager) save() error {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.resetCurrent != nil {
		m.current = m.resetCurrent()
	}

	logger.Debugf("saving context to %s, current=%s, contexts=%+v", m.path, m.current, m.contexts)
	cfg := storedConfig{
		Current:         m.current,
		HistoryMaxLines: m.historyMaxLines,
		HistoryEnabled:  m.historyEnabled,
		Contexts:        m.contexts,
	}
	return cfg.save(m.path)
}

// addTemporaryContext creates a new temporary context for interactive use
// which will be deleted when the CLI exits, so it's not persistent.
//
// The temporary context would be set as the current context when the CLI starts,
// and it will be deleted when the CLI exits.
//
// The temporary context is used to store the current context name, so it can be
// used to switch back to the original context when the CLI exits.
func (m *contextManager) addTemporaryContext(servers, hashStrategy string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	ctx := &Context{
		Name:      "temporary", // temporary context name
		Servers:   servers,
		Config:    defaultConfig(&hashStrategy),
		CreatedAt: time.Now(),
		LastUsed:  time.Now(),
	}

	m.contexts[ctx.Name] = ctx
	m.resetCurrent = func() string {
		return m.current
	}
	m.current = ctx.Name
}

// CreateContext creates a new context with the given name and configuration
func (m *contextManager) newContext(name, servers string, config *clientConfig) error {
	m.mu.Lock()

	if _, exists := m.contexts[name]; exists {
		m.mu.Unlock()
		return fmt.Errorf("context %s already exists", name)
	}

	if config == nil {
		defaultConfig := defaultConfig(nil)
		config = &defaultConfig
	}

	ctx := &Context{
		Name:      name,
		Servers:   servers,
		Config:    *config,
		CreatedAt: time.Now(),
		LastUsed:  time.Now(),
	}

	m.contexts[name] = ctx
	if m.current == "" {
		m.current = name
	}
	m.mu.Unlock()

	return m.save()
}

// UseContext sets the current context
func (m *contextManager) useContext(name string) error {
	if m.current == name {
		return nil
	}

	m.mu.Lock()

	if _, exists := m.contexts[name]; !exists {
		m.mu.Unlock()
		return fmt.Errorf("context %s not found", name)
	}

	m.current = name
	m.contexts[name].LastUsed = time.Now()
	// FIXED: REPL switch current context DIDN'T reset the client.
	m.currentClient = nil
	m.mu.Unlock()

	return nil
}

// DeleteContext removes a context
func (m *contextManager) deleteContext(name string) error {
	m.mu.Lock()

	if _, exists := m.contexts[name]; !exists {
		m.mu.Unlock()
		return fmt.Errorf("context %s not found", name)
	}

	delete(m.contexts, name)
	if m.current == name {
		m.current = ""
	}
	m.mu.Unlock()

	return m.save()
}

// ListContexts returns all context names
func (m *contextManager) listContexts() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	names := make([]string, 0, len(m.contexts))
	for name := range m.contexts {
		names = append(names, name)
	}
	return names
}

// GetCurrentContext returns the current context
func (m *contextManager) getCurrentContext() (*Context, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	if m.current == "" {
		return nil, fmt.Errorf("no context selected")
	}

	return m.contexts[m.current], nil
}

func (m *contextManager) getClientWithContext(ctxName string) (memcached.Client, error) {
	if ctxName == "" {
		return m.getCurrentClient()
	}

	m.mu.RLock()
	ctx, exists := m.contexts[ctxName]
	m.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("context %s not found", ctxName)
	}
	client, err := createClient(ctx)
	if err != nil {
		return nil, err
	}

	return client, nil
}

func (m *contextManager) getCurrentClient() (memcached.Client, error) {
	m.mu.RLock()
	if m.currentClient != nil {
		clientCopy := m.currentClient
		m.mu.RUnlock()
		return clientCopy, nil
	}
	m.mu.RUnlock()

	currentCtx, err := m.getCurrentContext()
	if err != nil {
		return nil, err
	}

	// re-init
	client, err := createClient(currentCtx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.currentClient = client
	m.mu.Unlock()

	return client, nil
}

func (m *contextManager) getHistoryManager() *kvCommandHistoryManager {
	if !m.historyEnabled {
		return nil
	}

	return m.historyManager
}

func (m *contextManager) configureHistory(enabled bool, maxLines int) error {
	// Only change history settings on disk. The REPL may be using a temporary
	// server or a different context from the one saved by the CLI.
	cfg, err := readConfig(m.path)
	if err != nil {
		return err
	}
	cfg.HistoryEnabled = enabled
	cfg.HistoryMaxLines = maxLines

	var history *kvCommandHistoryManager
	if enabled {
		history, err = newHistoryManager(true, maxLines)
		if err != nil {
			return err
		}
	}
	if err := cfg.save(m.path); err != nil {
		_ = history.close()
		return err
	}
	if err := m.historyManager.close(); err != nil {
		logger.Warnf("failed to close history: %v", err)
	}
	m.historyManager = history
	m.historyEnabled = enabled
	m.historyMaxLines = maxLines
	return nil
}
