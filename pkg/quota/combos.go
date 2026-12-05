package quota

import (
	"sync"
	"time"
)

// QuotaModelPrefix is quotaModelNaming.ts's QUOTA_MODEL_PREFIX.
const QuotaModelPrefix = "qtSd/"

// QuotaModelName builds the canonical qtSd virtual model name for a quota
// group: `qtSd/<groupSlug>/<provider>/<model>` (quotaModelNaming.ts:38-44).
func QuotaModelName(groupName, provider, model string) string {
	return QuotaModelPrefix + QuotaGroupSlug(groupName) + "/" + provider + "/" + model
}

// QuotaModelNameParts is parseQuotaModelName's result.
type QuotaModelNameParts struct {
	GroupSlug string
	Provider  string
	Model     string
}

// ParseQuotaModelName is parseQuotaModelName: split the remainder on "/", need
// at least group/provider/model, and keep ":"-free model ids whole.
func ParseQuotaModelName(name string) (QuotaModelNameParts, bool) {
	if len(name) < len(QuotaModelPrefix) || name[:len(QuotaModelPrefix)] != QuotaModelPrefix {
		return QuotaModelNameParts{}, false
	}
	rest := name[len(QuotaModelPrefix):]
	parts := splitN(rest, "/", 3)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return QuotaModelNameParts{}, false
	}
	return QuotaModelNameParts{GroupSlug: parts[0], Provider: parts[1], Model: parts[2]}, true
}

func splitN(value, sep string, n int) []string {
	out := make([]string, 0, n)
	for n > 1 {
		idx := indexOf(value, sep)
		if idx < 0 {
			break
		}
		out = append(out, value[:idx])
		value = value[idx+len(sep):]
		n--
	}
	out = append(out, value)
	return out
}

func indexOf(value, sep string) int {
	for i := 0; i+len(sep) <= len(value); i++ {
		if value[i:i+len(sep)] == sep {
			return i
		}
	}
	return -1
}

// ComboStep is one ComboModelStep of a managed qtSd combo (quotaCombos.ts:257-263):
// a model target pinned to one pool connection.
type ComboStep struct {
	Kind         string `json:"kind"`
	Model        string `json:"model"`
	ProviderID   string `json:"providerId"`
	ConnectionID string `json:"connectionId"`
	Weight       int    `json:"weight"`
}

// QuotaCombo is a managed quota-share combo row, the shape createCombo/updateCombo
// persist (quotaCombos.ts:266-274): name, one step per pool connection,
// strategy "quota-share", hidden from the plain combo list.
type QuotaCombo struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Models    []ComboStep `json:"models"`
	Strategy  string      `json:"strategy"`
	IsHidden  bool        `json:"isHidden"`
	CreatedAt string      `json:"createdAt"`
	UpdatedAt string      `json:"updatedAt"`
}

// ComboStore is GoRoute's store for the managed combo rows. OmniRoute keeps
// them in the combos table (src/lib/db/combos.ts); GoRoute keeps the quota
// subset it mints and prunes itself, keyed by name like getComboByName.
type ComboStore struct {
	mu     sync.Mutex
	byName map[string]*QuotaCombo
	order  []string
	now    func() time.Time
}

// NewComboStore returns an empty combo store.
func NewComboStore() *ComboStore {
	return &ComboStore{
		byName: map[string]*QuotaCombo{},
		now:    func() time.Time { return time.Now().UTC() },
	}
}

func copyCombo(combo *QuotaCombo) QuotaCombo {
	out := *combo
	out.Models = append([]ComboStep(nil), combo.Models...)
	return out
}

// Upsert creates a combo or replaces the row with the same name, as
// getComboByName → updateCombo/createCombo do.
func (s *ComboStore) Upsert(name string, steps []ComboStep, strategy string, hidden bool) QuotaCombo {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().Format(time.RFC3339Nano)
	if existing, ok := s.byName[name]; ok {
		existing.Models = append([]ComboStep(nil), steps...)
		existing.Strategy = strategy
		existing.IsHidden = hidden
		existing.UpdatedAt = now
		return copyCombo(existing)
	}
	combo := &QuotaCombo{
		ID:        newUUID(),
		Name:      name,
		Models:    append([]ComboStep(nil), steps...),
		Strategy:  strategy,
		IsHidden:  hidden,
		CreatedAt: now,
		UpdatedAt: now,
	}
	s.byName[name] = combo
	s.order = append(s.order, name)
	return copyCombo(combo)
}

// GetByName returns a combo by its canonical name.
func (s *ComboStore) GetByName(name string) (QuotaCombo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	combo, ok := s.byName[name]
	if !ok {
		return QuotaCombo{}, false
	}
	return copyCombo(combo), true
}

// DeleteByName removes a combo; false when it did not exist.
func (s *ComboStore) DeleteByName(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byName[name]; !ok {
		return false
	}
	delete(s.byName, name)
	next := s.order[:0]
	for _, existing := range s.order {
		if existing != name {
			next = append(next, existing)
		}
	}
	s.order = next
	return true
}

// List returns every combo in creation order.
func (s *ComboStore) List() []QuotaCombo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]QuotaCombo, 0, len(s.order))
	for _, name := range s.order {
		if combo, ok := s.byName[name]; ok {
			out = append(out, copyCombo(combo))
		}
	}
	return out
}
