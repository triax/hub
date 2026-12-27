package recruit

import (
	"context"
	"slices"
	"sync"
)

// Memory is the offline ledger used by the review simulator and conformance tests.
type Memory struct {
	mu   sync.Mutex
	rows []Player
}

func NewMemory(rows ...Player) *Memory { return &Memory{rows: slices.Clone(rows)} }
func (m *Memory) List(ctx context.Context) ([]Player, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.rows), ctx.Err()
}
func (m *Memory) Register(ctx context.Context, p Player) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.ID == "" || p.Name == "" || p.Progress != "" || p.Owner != "" || (p.Category != "学生" && p.Category != "社会人") {
		return ErrInvalid
	}
	for _, old := range m.rows {
		if old.ID == p.ID || norm(old.Name) == norm(p.Name) {
			return ErrConflict
		}
	}
	m.rows = append(m.rows, p)
	return nil
}
func (m *Memory) Change(ctx context.Context, id string, field Field, before, after string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range m.rows {
		p := &m.rows[i]
		if p.ID != id {
			continue
		}
		var dst *string
		switch field {
		case Progress:
			dst = &p.Progress
		case Owner:
			dst = &p.Owner
		case Notes:
			dst = &p.Notes
		case Contact:
			dst = &p.Contact
		default:
			return ErrInvalid
		}
		if *dst != before {
			return ErrConflict
		}
		*dst = after
		return nil
	}
	return ErrConflict
}
