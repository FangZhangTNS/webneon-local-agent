package state

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"webllm-local-agent/internal/protocol"
)

const metaKeyActiveProject = "active_project_id"

// ProjectManager manages first-class projects stored in SQLite WAL (`wla.db`).
type ProjectManager struct {
	mu       sync.RWMutex
	dataDir  string
	sqlStore *SQLiteStore
}

// NewProjectManager attaches to the shared SQLiteStore (or opens one under dataDir).
func NewProjectManager(dataDir string, shared *SQLiteStore) *ProjectManager {
	if strings.TrimSpace(dataDir) == "" {
		dataDir = DefaultConfigDir()
	}
	st := shared
	if st == nil {
		st, _ = OpenSQLiteStore(dataDir)
	}
	return &ProjectManager{
		dataDir:  dataDir,
		sqlStore: st,
	}
}

func normalizeProjectPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("INVALID_PROJECT_PATH: path is required")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("INVALID_PROJECT_PATH: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("INVALID_PROJECT_PATH: %w", err)
	}
	if !info.IsDir() {
		abs = filepath.Dir(abs)
	}
	return filepath.Clean(abs), nil
}

func slugProjectID(name string) string {
	s := strings.ToLower(safeFilePart(name))
	if s == "" || s == "agent" {
		s = "proj"
	}
	return s
}

func reservedProjectID(id string) bool {
	return strings.EqualFold(id, protocol.DefaultTaskID) || strings.EqualFold(id, "none")
}

func (m *ProjectManager) ActiveProjectID() string {
	if m == nil || m.sqlStore == nil {
		return ""
	}
	val, _ := m.sqlStore.GetMeta(metaKeyActiveProject)
	return strings.TrimSpace(val)
}

func (m *ProjectManager) SetActive(idOrName string) (protocol.Project, error) {
	if m == nil || m.sqlStore == nil {
		return protocol.Project{}, errors.New("PROJECT_STORE_UNAVAILABLE")
	}
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" || reservedProjectID(idOrName) {
		if err := m.sqlStore.SetMeta(metaKeyActiveProject, ""); err != nil {
			return protocol.Project{}, err
		}
		return protocol.Project{ID: protocol.DefaultTaskID, Name: "Default", DefaultMode: "ssh", Active: true}, nil
	}
	p, ok, err := m.Lookup(idOrName)
	if err != nil {
		return protocol.Project{}, err
	}
	if !ok {
		return protocol.Project{}, fmt.Errorf("PROJECT_NOT_FOUND: %q", idOrName)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	p.LastOpenedAt = now
	p.UpdatedAt = now
	if err := m.sqlStore.UpsertProject(p); err != nil {
		return protocol.Project{}, err
	}
	if err := m.sqlStore.SetMeta(metaKeyActiveProject, p.ID); err != nil {
		return protocol.Project{}, err
	}
	return m.enrichProject(p, p.ID), nil
}

func (m *ProjectManager) Upsert(req protocol.ProjectUpsertRequest) (protocol.Project, error) {
	if m == nil || m.sqlStore == nil {
		return protocol.Project{}, errors.New("PROJECT_STORE_UNAVAILABLE")
	}
	absPath, err := normalizeProjectPath(req.Path)
	if err != nil {
		return protocol.Project{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = filepath.Base(absPath)
	}
	mode := strings.ToLower(strings.TrimSpace(req.DefaultMode))
	if mode != "sandbox" {
		mode = "ssh"
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	existing, err := m.sqlStore.ListProjects()
	if err != nil {
		return protocol.Project{}, err
	}
	if reservedProjectID(strings.TrimSpace(req.ID)) {
		return protocol.Project{}, fmt.Errorf("INVALID_PROJECT_ID: reserved project ID %q", req.ID)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var target protocol.Project
	found := false
	for _, p := range existing {
		if sameProjectPath(p.Path, absPath) || (req.ID != "" && strings.EqualFold(p.ID, strings.TrimSpace(req.ID))) {
			target = p
			found = true
			break
		}
	}

	if !found {
		id := strings.TrimSpace(req.ID)
		if id == "" {
			base := slugProjectID(name)
			id = base
			used := map[string]bool{}
			for _, p := range existing {
				used[strings.ToLower(p.ID)] = true
			}
			for suffix := 2; reservedProjectID(id) || used[strings.ToLower(id)]; suffix++ {
				id = fmt.Sprintf("%s-%d", base, suffix)
			}
		}
		target = protocol.Project{
			ID:           id,
			Name:         name,
			Path:         absPath,
			DefaultMode:  mode,
			Description:  strings.TrimSpace(req.Description),
			LastOpenedAt: now,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
	} else {
		if strings.TrimSpace(req.Name) != "" {
			target.Name = name
		}
		target.Path = absPath
		if strings.TrimSpace(req.DefaultMode) != "" {
			target.DefaultMode = mode
		}
		if req.Description != "" {
			target.Description = strings.TrimSpace(req.Description)
		}
		target.UpdatedAt = now
	}
	if req.Pinned != nil {
		target.Pinned = *req.Pinned
	}

	if err := m.sqlStore.UpsertProject(target); err != nil {
		return protocol.Project{}, err
	}
	activeID := m.ActiveProjectID()
	if activeID == "" {
		_ = m.sqlStore.SetMeta(metaKeyActiveProject, target.ID)
		activeID = target.ID
	}
	return m.enrichProject(target, activeID), nil
}

func (m *ProjectManager) Delete(idOrName string) (string, error) {
	if m == nil || m.sqlStore == nil {
		return "", errors.New("PROJECT_STORE_UNAVAILABLE")
	}
	p, ok, err := m.Lookup(idOrName)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("PROJECT_NOT_FOUND: %q", idOrName)
	}
	if err := m.sqlStore.DeleteProject(p.ID); err != nil {
		return "", err
	}
	if strings.EqualFold(m.ActiveProjectID(), p.ID) {
		_ = m.sqlStore.SetMeta(metaKeyActiveProject, "")
	}
	return p.ID, nil
}

func (m *ProjectManager) Find(idOrNameOrPath string) (protocol.Project, bool) {
	p, ok, _ := m.Lookup(idOrNameOrPath)
	return p, ok
}

func (m *ProjectManager) Lookup(needle string) (protocol.Project, bool, error) {
	if m == nil || m.sqlStore == nil {
		return protocol.Project{}, false, nil
	}
	list, err := m.sqlStore.ListProjects()
	if err != nil {
		return protocol.Project{}, false, err
	}
	p, ok, err := MatchProject(list, needle)
	if !ok {
		return p, false, err
	}
	return m.enrichProject(p, m.ActiveProjectID()), true, nil
}

// MatchProject resolves stable IDs before display names, independent of UI sorting.
func MatchProject(list []protocol.Project, needle string) (protocol.Project, bool, error) {
	needle = strings.TrimSpace(needle)
	if needle == "" || reservedProjectID(needle) {
		return protocol.Project{}, false, nil
	}
	for _, p := range list {
		if strings.EqualFold(p.ID, needle) {
			return p, true, nil
		}
	}
	var match protocol.Project
	for _, p := range list {
		if strings.EqualFold(p.Name, needle) || (p.Path != "" && sameProjectPath(p.Path, needle)) {
			if match.ID != "" {
				return protocol.Project{}, false, protocol.NewDomainError("AMBIGUOUS_PROJECT", 409, false, "", fmt.Sprintf("use the project ID for %q", needle), nil)
			}
			match = p
		}
	}
	return match, match.ID != "", nil
}

func (m *ProjectManager) List(sessionCounts map[string]int) protocol.ProjectsListResponse {
	if m == nil || m.sqlStore == nil {
		return protocol.ProjectsListResponse{Projects: []protocol.Project{}}
	}
	raw, _ := m.sqlStore.ListProjects()
	activeID := m.ActiveProjectID()
	out := make([]protocol.Project, 0, len(raw))
	for _, p := range raw {
		ep := m.enrichProject(p, activeID)
		if sessionCounts != nil {
			ep.SessionCount = sessionCounts[p.ID]
		}
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Pinned != out[j].Pinned {
			return out[i].Pinned
		}
		if out[i].Active != out[j].Active {
			return out[i].Active
		}
		if out[i].LastOpenedAt != out[j].LastOpenedAt {
			return out[i].LastOpenedAt > out[j].LastOpenedAt
		}
		return out[i].Name < out[j].Name
	})
	return protocol.ProjectsListResponse{
		ActiveProjectID: activeID,
		Projects:        out,
	}
}

func (m *ProjectManager) enrichProject(p protocol.Project, activeID string) protocol.Project {
	p.Active = activeID != "" && strings.EqualFold(p.ID, activeID)
	if p.Path != "" {
		p.IsGitRepo = findGitRoot(p.Path) != ""
		agents := DiscoverProjectAgentsFiles(p.Path)
		p.AgentsFiles = agents
		p.HasAgentsMD = len(agents) > 0
		p.PluginCount = len(DiscoverProjectPluginsOnly(m.dataDir, p.Path))
		p.PromptCount = len(DiscoverProjectPromptsOnly(p.Path))
		if dirExists(filepath.Join(p.Path, ".agents", "skills")) || dirExists(filepath.Join(p.Path, "skills")) {
			p.SkillCount = countSkillsInDir(filepath.Join(p.Path, ".agents", "skills")) +
				countSkillsInDir(filepath.Join(p.Path, "skills"))
		}
	}
	return p
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func countSkillsInDir(root string) int {
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(root, e.Name(), "SKILL.md")); err == nil {
			n++
		}
	}
	return n
}

func sameProjectPath(a, b string) bool {
	ca, cb := filepath.Clean(strings.TrimSpace(a)), filepath.Clean(strings.TrimSpace(b))
	if ca == "" || cb == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// --- SQLiteStore Project & MetaKV persistence methods ---

func (s *SQLiteStore) GetMeta(key string) (string, error) {
	if s == nil {
		return "", nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return "", nil
	}
	var val string
	err := s.db.QueryRow(`SELECT value FROM meta_kv WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return val, err
}

func (s *SQLiteStore) SetMeta(key, value string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(
		`INSERT INTO meta_kv(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, value,
	)
	return err
}

func (s *SQLiteStore) UpsertProject(p protocol.Project) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	pinned := 0
	if p.Pinned {
		pinned = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO projects(id, name, path, default_mode, description, pinned, last_opened_at, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name=excluded.name,
			path=excluded.path,
			default_mode=excluded.default_mode,
			description=excluded.description,
			pinned=excluded.pinned,
			last_opened_at=excluded.last_opened_at,
			updated_at=excluded.updated_at
	`, p.ID, p.Name, p.Path, p.DefaultMode, p.Description, pinned, p.LastOpenedAt, p.CreatedAt, p.UpdatedAt)
	return err
}

func (s *SQLiteStore) ListProjects() ([]protocol.Project, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT id, name, path, default_mode, description, pinned, last_opened_at, created_at, updated_at FROM projects`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.Project
	for rows.Next() {
		var p protocol.Project
		var pinned int
		if err := rows.Scan(&p.ID, &p.Name, &p.Path, &p.DefaultMode, &p.Description, &pinned, &p.LastOpenedAt, &p.CreatedAt, &p.UpdatedAt); err != nil {
			return nil, err
		}
		p.Pinned = pinned != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *SQLiteStore) DeleteProject(id string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`DELETE FROM projects WHERE id = ?`, id)
	return err
}
