package sheets

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/triax/hub/server/recruit"
	api "google.golang.org/api/sheets/v4"
)

// The formula templates are fixed. No names, messages or IDs are interpolated.
// ROW() keeps a newly appended row independent of ordering and blank rows.
const candidateID = "INDEX($A:$A,ROW())"

func profileFormula(adultColumn, studentColumn string) string {
	lookup := func(tab, col string) string {
		if col == "" {
			return `""`
		}
		return fmt.Sprintf(`IFERROR(INDEX('%s'!$%s:$%s,MATCH(%s,'%s'!$A:$A,0))&"","")`, tab, col, col, candidateID, tab)
	}
	return fmt.Sprintf(`=IF(INDEX($C:$C,ROW())="社会人",%s,IF(INDEX($C:$C,ROW())="学生",%s,""))`,
		lookup(adults, adultColumn), lookup(students, studentColumn))
}

func categoryFormula() string {
	a := fmt.Sprintf("COUNTIF('%s'!$A:$A,%s)", adults, candidateID)
	s := fmt.Sprintf("COUNTIF('%s'!$A:$A,%s)", students, candidateID)
	return fmt.Sprintf(`=IF(COUNTIF($A:$A,%s)>1,"ID重複",IF(%s+%s<>1,"要照合",IF(%s=1,"社会人","学生")))`, candidateID, a, s, a)
}

func textCell(value string) *api.CellData {
	if value == "" {
		return &api.CellData{}
	}
	return &api.CellData{UserEnteredValue: &api.ExtendedValue{StringValue: &value}}
}

func formulaCell(value string) *api.CellData {
	return &api.CellData{UserEnteredValue: &api.ExtendedValue{FormulaValue: &value}}
}

func appendRow(sheetID int64, values ...*api.CellData) *api.Request {
	return &api.Request{AppendCells: &api.AppendCellsRequest{
		SheetId: sheetID, ForceSendFields: []string{"SheetId"}, Fields: "userEnteredValue",
		Rows: []*api.RowData{{Values: values}},
	}}
}

func sameName(a, b string) bool {
	return strings.EqualFold(strings.Join(strings.Fields(a), ""), strings.Join(strings.Fields(b), ""))
}

// Register only accepts a separately approved identity. Initial progress and
// owner must go through Change after their own approvals. One batch appends to
// the appropriate roster and the ledger together, never to both rosters.
func (l *Ledger) Register(ctx context.Context, p recruit.Player) error {
	if l.service == nil || l.id == "" || !idPattern.MatchString(p.ID) || strings.TrimSpace(p.Name) == "" ||
		p.Progress != "" || p.Owner != "" || p.Contact != "" && !validContact(p.Contact) ||
		(p.Category != "学生" && p.Category != "社会人") {
		return recruit.ErrInvalid
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	tab := adults
	profile := []*api.CellData{textCell(p.ID), textCell(p.Name), textCell(p.Team), textCell(""), textCell(p.University)}
	if p.Category == "学生" {
		tab = students
		profile = []*api.CellData{textCell(p.ID), textCell(p.Name), textCell(p.University)}
	}
	book, err := l.service.Spreadsheets.Get(l.id).Fields("sheets(properties(sheetId,title))").Context(ctx).Do()
	if err != nil {
		return errors.New("台帳のシート情報を確認できませんでした")
	}
	ids := map[string]int64{}
	for _, sheet := range book.Sheets {
		if sheet != nil && sheet.Properties != nil {
			ids[sheet.Properties.Title] = sheet.Properties.SheetId
		}
	}
	mid, okMaster := ids[master]
	rid, okRoster := ids[tab]
	if !okMaster || !okRoster || mid == rid {
		return recruit.ErrInvalid
	}

	s, err := l.snapshot(ctx)
	if err != nil {
		return err
	}
	for _, old := range s.players {
		if strings.EqualFold(p.ID, old.ID) || sameName(p.Name, old.Name) {
			return recruit.ErrConflict
		}
	}

	batch := &api.BatchUpdateSpreadsheetRequest{Requests: []*api.Request{
		appendRow(rid, profile...),
		appendRow(mid, textCell(p.ID), formulaCell(profileFormula("B", "B")), formulaCell(categoryFormula()),
			formulaCell(profileFormula("C", "")), formulaCell(profileFormula("E", "C")), formulaCell(profileFormula("D", "D")),
			textCell(""), textCell(p.Contact), textCell(""), textCell(""), textCell(p.Notes)),
	}}
	_, err = l.service.Spreadsheets.BatchUpdate(l.id, batch).Context(ctx).Do()
	if err != nil {
		return errors.New("新規登録の結果を確認できません。名簿と台帳を再読込してください")
	}
	return nil
}
