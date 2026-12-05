package quota

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

// PoolAllocation is OmniRoute's quota allocation row: one API key's share of a
// pool, its cap, policy and (consent pools only) what it lends to other keys.
type PoolAllocation struct {
	APIKeyID       string   `json:"apiKeyId"`
	Weight         float64  `json:"weight"`
	CapValue       *float64 `json:"capValue,omitempty"`
	CapUnit        string   `json:"capUnit,omitempty"`
	Policy         string   `json:"policy"`
	LendingPercent int      `json:"lendingPercent,omitempty"`
	LendingUntil   *int64   `json:"lendingUntil,omitempty"`
}

// QuotaPool mirrors OmniRoute's QuotaPool (src/lib/db/quotaPools.ts:87): a set
// of member connections sharing one provider budget, with per-key allocations.
type QuotaPool struct {
	ID            string           `json:"id"`
	ConnectionID  string           `json:"connectionId"`
	ConnectionIDs []string         `json:"connectionIds"`
	Name          string           `json:"name"`
	GroupID       string           `json:"groupId"`
	CreatedAt     string           `json:"createdAt"`
	Allocations   []PoolAllocation `json:"allocations"`
	BorrowMode    string           `json:"borrowMode"`
	// MemberBreakdown is not stored on the pool row; it is a PATCH-only flag
	// that the admin route persists next to the pool (same as OmniRoute's
	// quotaMemberBreakdown table). Kept here so GET can report it.
	MemberBreakdown bool `json:"memberBreakdown,omitempty"`
}

// QuotaGroup is OmniRoute's quota group (src/lib/db/quotaGroups.ts).
type QuotaGroup struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	CreatedAt string `json:"createdAt"`
}

// PoolCreate is the validated PoolCreateSchema input.
type PoolCreate struct {
	ConnectionID  string
	ConnectionIDs []string
	Name          string
	GroupID       string
	Allocations   []PoolAllocation
	BorrowMode    string
}

// PoolUpdate is the validated PoolUpdateSchema input. Nil pointers mean "not
// supplied" so PATCH only touches the fields the caller sent.
type PoolUpdate struct {
	Name            *string
	GroupID         *string
	ConnectionIDs   []string
	Allocations     []PoolAllocation
	AllocationsSet  bool
	Exclusive       *bool
	MemberBreakdown *bool
	BorrowMode      *string
}

// ErrPoolNotFound and ErrGroupNotFound are returned by the store helpers.
var (
	ErrPoolNotFound   = errors.New("pool not found")
	ErrGroupNotFound  = errors.New("group not found")
	ErrGroupInUse     = errors.New("group has pools")
	ErrGroupProtected = errors.New("protected group")
)

// PoolStore is the in-process quota pool store. It is the GoRoute equivalent of
// OmniRoute's SQLite-backed quota_pools/quota_allocations/quota_groups/
// quota_schedules tables (src/lib/db/quotaPools.ts, quotaGroups.ts,
// quotaSchedules.ts) and keeps the same ordering (createdAt ascending).
type PoolStore struct {
	mu         sync.Mutex
	pools      map[string]*QuotaPool
	order      []string
	groups     map[string]*QuotaGroup
	groupOrder []string
	schedules  map[string][]map[string]any
	now        func() time.Time
	// path is the JSON snapshot this store persists to. It is empty for stores
	// that are intentionally in-memory (unit tests).
	path string
}

// poolSnapshot is the persisted form of the store: OmniRoute keeps these rows
// in SQLite (quota_pools/quota_allocations/quota_groups/quota_schedules), so a
// restarted GoRoute must reload them for the consumption ledger's pool ids to
// keep resolving.
type poolSnapshot struct {
	Pools     []QuotaPool                 `json:"pools"`
	Groups    []QuotaGroup                `json:"groups"`
	Schedules map[string][]map[string]any `json:"schedules"`
}

// NewPoolStore returns an empty store.
func NewPoolStore() *PoolStore {
	return &PoolStore{
		pools:     map[string]*QuotaPool{},
		groups:    map[string]*QuotaGroup{},
		schedules: map[string][]map[string]any{},
		now:       func() time.Time { return time.Now().UTC() },
	}
}

// SetPersistence points the store at a JSON snapshot and loads it when present.
// Later mutations are written back atomically (temp file + rename), so quota
// pools, groups and schedules survive a process restart like OmniRoute's
// SQLite tables do.
func (s *PoolStore) SetPersistence(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = path
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var snapshot poolSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return fmt.Errorf("load quota pools: %w", err)
	}
	s.pools = map[string]*QuotaPool{}
	s.order = nil
	for i := range snapshot.Pools {
		pool := snapshot.Pools[i]
		if pool.ID == "" {
			continue
		}
		if len(pool.ConnectionIDs) == 0 {
			pool.ConnectionIDs = []string{pool.ConnectionID}
		}
		s.pools[pool.ID] = &pool
		s.order = append(s.order, pool.ID)
	}
	s.groups = map[string]*QuotaGroup{}
	s.groupOrder = nil
	for i := range snapshot.Groups {
		group := snapshot.Groups[i]
		if group.ID == "" {
			continue
		}
		s.groups[group.ID] = &group
		s.groupOrder = append(s.groupOrder, group.ID)
	}
	s.schedules = map[string][]map[string]any{}
	for poolID, schedules := range snapshot.Schedules {
		s.schedules[poolID] = schedules
	}
	return nil
}

// persistLocked writes the store snapshot. Callers hold s.mu.
func (s *PoolStore) persistLocked() {
	if s.path == "" {
		return
	}
	snapshot := poolSnapshot{
		Pools:     make([]QuotaPool, 0, len(s.order)),
		Groups:    make([]QuotaGroup, 0, len(s.groupOrder)),
		Schedules: s.schedules,
	}
	for _, id := range s.order {
		if pool, ok := s.pools[id]; ok {
			snapshot.Pools = append(snapshot.Pools, copyPool(pool))
		}
	}
	for _, id := range s.groupOrder {
		if group, ok := s.groups[id]; ok {
			snapshot.Groups = append(snapshot.Groups, *group)
		}
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000-0000-4000-8000-000000000000"
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func normalizeBorrowMode(mode string) string {
	if mode == "consent" {
		return "consent"
	}
	return "saturation"
}

func copyPool(pool *QuotaPool) QuotaPool {
	out := *pool
	out.ConnectionIDs = append([]string(nil), pool.ConnectionIDs...)
	out.Allocations = append([]PoolAllocation{}, pool.Allocations...)
	for i := range out.Allocations {
		if pool.Allocations[i].CapValue != nil {
			v := *pool.Allocations[i].CapValue
			out.Allocations[i].CapValue = &v
		}
		if pool.Allocations[i].LendingUntil != nil {
			v := *pool.Allocations[i].LendingUntil
			out.Allocations[i].LendingUntil = &v
		}
	}
	return out
}

// ListAll returns every pool in creation order (used by the self-service view).
func (s *PoolStore) ListAll() []QuotaPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]QuotaPool, 0, len(s.order))
	for _, id := range s.order {
		if pool, ok := s.pools[id]; ok {
			out = append(out, copyPool(pool))
		}
	}
	return out
}

// List is the admin GET /api/quota/pools result: a page plus the full total.
func (s *PoolStore) List(limit, offset int) ([]QuotaPool, int) {
	all := s.ListAll()
	total := len(all)
	if offset < 0 {
		offset = 0
	}
	if offset > len(all) {
		offset = len(all)
	}
	all = all[offset:]
	if limit > 0 && limit < len(all) {
		all = all[:limit]
	}
	return all, total
}

// Get returns one pool by id.
func (s *PoolStore) Get(id string) (QuotaPool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool, ok := s.pools[id]
	if !ok {
		return QuotaPool{}, false
	}
	return copyPool(pool), true
}

// Create inserts a pool (and its allocations) and returns it.
func (s *PoolStore) Create(input PoolCreate) QuotaPool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool := s.insertLocked(input)
	s.persistLocked()
	return copyPool(pool)
}

func (s *PoolStore) insertLocked(input PoolCreate) *QuotaPool {
	members := input.ConnectionIDs
	if len(members) == 0 {
		members = []string{input.ConnectionID}
	}
	groupID := input.GroupID
	if groupID == "" {
		groupID = "group-demo"
	}
	pool := &QuotaPool{
		ID:            newUUID(),
		ConnectionID:  members[0],
		ConnectionIDs: append([]string(nil), members...),
		Name:          input.Name,
		GroupID:       groupID,
		CreatedAt:     s.now().Format(time.RFC3339Nano),
		Allocations:   append([]PoolAllocation{}, input.Allocations...),
		BorrowMode:    normalizeBorrowMode(input.BorrowMode),
	}
	s.pools[pool.ID] = pool
	s.order = append(s.order, pool.ID)
	return pool
}

func allocationFingerprint(allocations []PoolAllocation) string {
	parts := make([]string, 0, len(allocations))
	for _, a := range allocations {
		capValue := ""
		if a.CapValue != nil {
			capValue = formatFloat(*a.CapValue)
		}
		parts = append(parts, a.APIKeyID+"|"+formatFloat(a.Weight)+"|"+capValue+"|"+a.CapUnit+"|"+a.Policy+"|"+
			formatInt(a.LendingPercent))
	}
	sort.Strings(parts)
	out := ""
	for _, p := range parts {
		out += p + ";"
	}
	return out
}

// Ensure implements POST /api/quota/pools?ensure=true (OmniRoute's ensurePool):
// an existing pool with the same name and primary connection is updated instead
// of duplicated.
func (s *PoolStore) Ensure(input PoolCreate) (QuotaPool, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.order {
		pool, ok := s.pools[id]
		if !ok || pool.Name != input.Name {
			continue
		}
		if pool.ConnectionID != input.ConnectionID && (len(input.ConnectionIDs) == 0 || pool.ConnectionID != input.ConnectionIDs[0]) {
			continue
		}
		updated := allocationFingerprint(pool.Allocations) != allocationFingerprint(input.Allocations) ||
			normalizeBorrowMode(pool.BorrowMode) != normalizeBorrowMode(input.BorrowMode) ||
			input.GroupID != "" && input.GroupID != pool.GroupID
		if updated {
			pool.Allocations = append([]PoolAllocation{}, input.Allocations...)
			pool.BorrowMode = normalizeBorrowMode(input.BorrowMode)
			if input.GroupID != "" {
				pool.GroupID = input.GroupID
			}
		}
		if updated {
			s.persistLocked()
		}
		return copyPool(pool), false, updated
	}
	pool := s.insertLocked(input)
	s.persistLocked()
	return copyPool(pool), true, false
}

// Update applies a PATCH; the second result is false when the pool is unknown.
func (s *PoolStore) Update(id string, input PoolUpdate) (QuotaPool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool, ok := s.pools[id]
	if !ok {
		return QuotaPool{}, false
	}
	if input.Name != nil {
		pool.Name = *input.Name
	}
	if input.GroupID != nil {
		pool.GroupID = *input.GroupID
	}
	if len(input.ConnectionIDs) > 0 {
		pool.ConnectionIDs = append([]string(nil), input.ConnectionIDs...)
		pool.ConnectionID = input.ConnectionIDs[0]
	}
	if input.AllocationsSet {
		pool.Allocations = append([]PoolAllocation{}, input.Allocations...)
	}
	if input.BorrowMode != nil {
		pool.BorrowMode = normalizeBorrowMode(*input.BorrowMode)
	}
	if input.MemberBreakdown != nil {
		pool.MemberBreakdown = *input.MemberBreakdown
	}
	s.persistLocked()
	return copyPool(pool), true
}

// Delete removes a pool and its schedules; false when it did not exist.
func (s *PoolStore) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pools[id]; !ok {
		return false
	}
	delete(s.pools, id)
	delete(s.schedules, id)
	next := s.order[:0]
	for _, existing := range s.order {
		if existing != id {
			next = append(next, existing)
		}
	}
	s.order = next
	s.persistLocked()
	return true
}

// SetPoolLending records a key's lending consent on its allocation.
func (s *PoolStore) SetPoolLending(poolID, apiKeyID string, percent int, until *int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	pool, ok := s.pools[poolID]
	if !ok {
		return false
	}
	for i := range pool.Allocations {
		if pool.Allocations[i].APIKeyID != apiKeyID {
			continue
		}
		pool.Allocations[i].LendingPercent = percent
		pool.Allocations[i].LendingUntil = until
		s.persistLocked()
		return true
	}
	return false
}

// ─── groups ──────────────────────────────────────────────────────────────────

// ListGroups returns groups in creation order.
func (s *PoolStore) ListGroups() []QuotaGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]QuotaGroup, 0, len(s.groupOrder))
	for _, id := range s.groupOrder {
		if group, ok := s.groups[id]; ok {
			out = append(out, *group)
		}
	}
	return out
}

// CreateGroup adds a group; the name is trimmed by the caller's validation.
func (s *PoolStore) CreateGroup(name string) QuotaGroup {
	s.mu.Lock()
	defer s.mu.Unlock()
	group := &QuotaGroup{ID: newUUID(), Name: name, CreatedAt: s.now().Format(time.RFC3339Nano)}
	s.groups[group.ID] = group
	s.groupOrder = append(s.groupOrder, group.ID)
	s.persistLocked()
	return *group
}

// RenameGroup updates a group's name.
func (s *PoolStore) RenameGroup(id, name string) (QuotaGroup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.groups[id]
	if !ok {
		return QuotaGroup{}, false
	}
	group.Name = name
	s.persistLocked()
	return *group, true
}

// GetGroup returns one group.
func (s *PoolStore) GetGroup(id string) (QuotaGroup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	group, ok := s.groups[id]
	if !ok {
		return QuotaGroup{}, false
	}
	return *group, true
}

// DeleteGroup removes a group, refusing the protected seed group and groups
// that still have pools (both are 409s in OmniRoute's route).
func (s *PoolStore) DeleteGroup(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "group-demo" {
		return ErrGroupProtected
	}
	if _, ok := s.groups[id]; !ok {
		return ErrGroupNotFound
	}
	for _, pool := range s.pools {
		if pool.GroupID == id {
			return ErrGroupInUse
		}
	}
	delete(s.groups, id)
	next := s.groupOrder[:0]
	for _, existing := range s.groupOrder {
		if existing != id {
			next = append(next, existing)
		}
	}
	s.groupOrder = next
	s.persistLocked()
	return nil
}

// ─── schedules ───────────────────────────────────────────────────────────────

// Schedules returns the pool's time-aware windows.
func (s *PoolStore) Schedules(poolID string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, 0, len(s.schedules[poolID]))
	for _, schedule := range s.schedules[poolID] {
		copied := make(map[string]any, len(schedule))
		for k, v := range schedule {
			copied[k] = v
		}
		out = append(out, copied)
	}
	return out
}

// ReplaceSchedules replaces the pool's whole schedule set (PUT semantics).
func (s *PoolStore) ReplaceSchedules(poolID string, schedules []map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored := make([]map[string]any, 0, len(schedules))
	for _, schedule := range schedules {
		copied := make(map[string]any, len(schedule))
		for k, v := range schedule {
			copied[k] = v
		}
		stored = append(stored, copied)
	}
	s.schedules[poolID] = stored
	s.persistLocked()
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatInt(v int) string {
	if v == 0 {
		return ""
	}
	return strconv.Itoa(v)
}
