// Package sheets adapts the three tabs of the TRIAX v4 recruiting ledger.
// Clients and credentials are supplied by the caller. This package starts no jobs.
package sheets

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/triax/hub/server/recruit"
	api "google.golang.org/api/sheets/v4"
)

const (
	master   = "進捗管理台帳"
	adults   = "社会人リスト"
	students = "学生リスト"
)

var headers = [][]string{
	{"候補ID", "選手名", "区分", "所属チーム", "出身大学", "ポジション", "連絡可否", "連絡手段", "進捗", "主担当", "備考"},
	{"候補ID", "選手名", "所属チーム", "Pos", "出身大学", "リーグ", "生年月日", "TRIAX選手（生年）", "サマリ元行"},
	{"候補ID", "選手名", "大学名", "Pos", "卒業生No.", "卒業生一覧の備考", "TRIAX選手（生年）", "サマリ元行"},
}

// Read identities from the rosters by ID, never by row number. Do not fetch
// birth dates, roster comments or formulas in the computed columns B:F.
var ranges = []string{
	master + "!A1:K1", adults + "!A1:I1", students + "!A1:H1",
	master + "!A2:A", master + "!H2:K", adults + "!A2:E", students + "!A2:C",
}

var idPattern = regexp.MustCompile("^[A-Za-z0-9_-]{1,80}$")

type Ledger struct {
	service *api.Service
	id      string
	mu      sync.Mutex // serializes writes through one adapter, not external editors
}

var _ recruit.Ledger = (*Ledger)(nil)

func New(svc *api.Service, spreadsheetID string) *Ledger {
	return &Ledger{service: svc, id: strings.TrimSpace(spreadsheetID)}
}

// Sheets API errors can include workbook IDs, source data and cell values.
// Do not surface them in Slack or logs.
func (l *Ledger) read(ctx context.Context, refs ...string) ([]*api.ValueRange, error) {
	if l.service == nil || l.id == "" {
		return nil, recruit.ErrInvalid
	}
	result, err := l.service.Spreadsheets.Values.BatchGet(l.id).Ranges(refs...).ValueRenderOption("FORMULA").Context(ctx).Do()
	if err != nil {
		return nil, errors.New("台帳を読み込めませんでした")
	}
	if len(result.ValueRanges) != len(refs) {
		return nil, recruit.ErrInvalid
	}
	for _, v := range result.ValueRanges {
		if v == nil {
			return nil, recruit.ErrInvalid
		}
	}
	return result.ValueRanges, nil
}

func cell(v *api.ValueRange, i, j int) string {
	if i >= len(v.Values) || j >= len(v.Values[i]) || v.Values[i][j] == nil {
		return ""
	}
	return fmt.Sprint(v.Values[i][j])
}

type snapshot struct {
	players []recruit.Player
	rows    map[string]int // 1-based grid coordinates, including blank rows
}

func (l *Ledger) snapshot(ctx context.Context) (*snapshot, error) {
	data, err := l.read(ctx, ranges...)
	if err != nil {
		return nil, err
	}
	for i, header := range headers {
		for j, want := range header {
			if cell(data[i], 0, j) != want {
				return nil, fmt.Errorf("シート%dの見出しがv4と異なります: %w", i+1, recruit.ErrInvalid)
			}
		}
	}

	roster := map[string]recruit.Player{}
	for k, list := range data[5:] {
		for i := range list.Values {
			id, name := cell(list, i, 0), cell(list, i, 1)
			if id == "" && name == "" {
				continue
			}
			if !idPattern.MatchString(id) || strings.TrimSpace(name) == "" || strings.HasPrefix(name, "=") {
				return nil, recruit.ErrInvalid
			}
			if _, ok := roster[id]; ok {
				return nil, recruit.ErrConflict
			}
			p := recruit.Player{ID: id, Name: name}
			if k == 0 {
				p.Category, p.Team, p.University = "社会人", cell(list, i, 2), cell(list, i, 4)
			} else {
				p.Category, p.University = "学生", cell(list, i, 2)
			}
			if strings.HasPrefix(p.Team, "=") || strings.HasPrefix(p.University, "=") {
				return nil, recruit.ErrInvalid
			}
			roster[id] = p
		}
	}
	s := &snapshot{rows: make(map[string]int)}
	for i := 0; i < max(len(data[3].Values), len(data[4].Values)); i++ {
		id := cell(data[3], i, 0)
		if id == "" {
			for j := range 4 {
				if cell(data[4], i, j) != "" {
					return nil, recruit.ErrConflict
				}
			}
			continue
		}
		p, ok := roster[id]
		if !ok || s.rows[id] != 0 {
			return nil, recruit.ErrConflict
		}
		s.rows[id] = i + 2
		p.Contact, p.Progress, p.Owner, p.Notes = cell(data[4], i, 0), cell(data[4], i, 1), cell(data[4], i, 2), cell(data[4], i, 3)
		s.players = append(s.players, p)
	}
	if len(s.players) != len(roster) {
		return nil, recruit.ErrConflict
	}
	return s, nil
}

func (l *Ledger) List(ctx context.Context) ([]recruit.Player, error) {
	s, err := l.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	return s.players, nil
}

func validContact(s string) bool {
	switch s {
	case "インスタ公式", "メール（HP問い合わせ）", "LINE", "未コンタクト":
		return true
	}
	return false
}

func validChange(field recruit.Field, before, after string) (string, bool) {
	if strings.TrimSpace(after) == "" || utf8.RuneCountInString(after) > 50000 {
		return "", false
	}
	switch field {
	case recruit.Contact:
		return "H", validContact(after)
	case recruit.Progress:
		switch after {
		case "未コンタクト", "返信待ち", "要返信", "練習参加予定", "練習参加済み", "入部済み":
			return "I", true
		}
	case recruit.Owner:
		return "J", true
	case recruit.Notes:
		return "K", before == "" || strings.HasPrefix(after, before+"\n")
	}
	return "", false
}

// Change always resolves the ID afresh, then checks the exact ID and cell again
// immediately before the RAW single-cell update. Sheets has no compare-and-swap
// for Values.Update. A concurrent human edit in the final HTTP gap is possible.
func (l *Ledger) Change(ctx context.Context, id string, field recruit.Field, before, after string) error {
	col, valid := validChange(field, before, after)
	if !valid || !idPattern.MatchString(id) {
		return recruit.ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s, err := l.snapshot(ctx)
	if err != nil {
		return err
	}
	row := s.rows[id]
	if row == 0 {
		return recruit.ErrConflict
	}
	target := fmt.Sprintf("%s!%s%d", master, col, row)
	check, err := l.read(ctx, fmt.Sprintf("%s!A%d", master, row), target)
	if err != nil {
		return err
	}
	actual := cell(check[1], 0, 0)
	if cell(check[0], 0, 0) != id || strings.HasPrefix(actual, "=") {
		return recruit.ErrConflict
	}
	if actual == after {
		return nil
	}
	if actual != before {
		return recruit.ErrConflict
	}
	values := &api.ValueRange{Values: [][]any{{after}}}
	result, err := l.service.Spreadsheets.Values.Update(l.id, target, values).ValueInputOption("RAW").Context(ctx).Do()
	if err != nil || result.UpdatedCells != 1 {
		return errors.New("台帳更新の結果を確認できません。再読込してください")
	}
	return nil
}
