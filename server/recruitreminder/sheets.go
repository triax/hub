package recruitreminder

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/api/sheets/v4"
)

const (
	progressTab = "進捗管理台帳"
	masterTab   = "担当者マスタ"
)

var (
	memberIDPattern = regexp.MustCompile(`^[UW][A-Z0-9]{8,13}$`)
	errLedgerSchema = errors.New("unexpected reminder ledger structure")
)

// ReadLedger reads only the two requested ranges. Use effective values so
// formula-backed IDs and dates don't depend on the spreadsheet's display locale.
func ReadLedger(ctx context.Context, svc *sheets.Service, book string) (Ledger, error) {
	if svc == nil || book == "" {
		return Ledger{}, errLedgerSchema
	}
	doc, err := svc.Spreadsheets.Get(book).
		Ranges("'"+progressTab+"'!A:K", "'"+masterTab+"'!A:B").
		Fields("spreadsheetId,sheets(properties(sheetId,title),data(startRow,startColumn,rowData(values(effectiveValue))))").
		Context(ctx).Do()
	if err != nil {
		// Google errors can contain request URLs and cell data.
		return Ledger{}, errors.New("reminder ledger read failed")
	}
	if doc == nil || doc.SpreadsheetId != book {
		return Ledger{}, errLedgerSchema
	}
	headers := map[string][]string{
		progressTab: {"候補ID", "選手名", "区分", "所属チーム", "出身大学", "ポジション", "リクルートステータス", "主担当", "次のアクション", "アクション予定日", "備考"},
		masterTab:   {"主担当の候補", "SlackユーザーID"},
	}
	var ledger Ledger
	for _, tab := range doc.Sheets {
		if tab == nil || tab.Properties == nil {
			return Ledger{}, errLedgerSchema
		}
		title := tab.Properties.Title
		if title != masterTab && title != progressTab {
			continue
		}
		header, ok := headers[title]
		if !ok || len(tab.Data) != 1 {
			return Ledger{}, errLedgerSchema
		}
		data := tab.Data[0]
		if data == nil || data.StartRow != 0 || data.StartColumn != 0 || len(data.RowData) == 0 {
			return Ledger{}, errLedgerSchema
		}
		for i, want := range header {
			if sheetText(data.RowData[0], i) != want {
				return Ledger{}, errLedgerSchema
			}
		}
		delete(headers, title)
		rows := data.RowData[1:]
		if title == masterTab {
			ledger.Members = readMembers(rows)
			continue
		}
		ledger.GID = tab.Properties.SheetId
		for _, row := range rows {
			name := sheetText(row, 1)
			if name == "" { // A列だけ自動採番された未入力行は対象外。
				continue
			}
			id := sheetText(row, 0)
			if id == "0" {
				id = ""
			}
			ledger.People = append(ledger.People, Person{
				ID: id, Name: name, Position: sheetText(row, 5), Status: sheetText(row, 6),
				Owners: splitOwners(sheetText(row, 7)), Action: sheetText(row, 8),
				Date: sheetDate(row, 9), Note: sheetText(row, 10),
			})
		}
	}
	if len(headers) != 0 {
		return Ledger{}, errLedgerSchema
	}
	return ledger, nil
}

func sheetValue(row *sheets.RowData, i int) *sheets.ExtendedValue {
	if row == nil || len(row.Values) <= i || row.Values[i] == nil {
		return nil
	}
	return row.Values[i].EffectiveValue
}

func sheetText(row *sheets.RowData, i int) string {
	v := sheetValue(row, i)
	if v != nil {
		if v.StringValue != nil {
			return strings.TrimSpace(*v.StringValue)
		}
		if v.NumberValue != nil {
			return strconv.FormatFloat(*v.NumberValue, 'f', -1, 64)
		}
	}
	return ""
}

func sheetDate(row *sheets.RowData, i int) time.Time {
	v := sheetValue(row, i)
	if v != nil && v.NumberValue != nil {
		// Sheets serial day 0 is 1899-12-30. Ignore fractions (time of day).
		if n := *v.NumberValue; n >= 1 && n < 2958466 {
			return time.Date(1899, 12, 30, 0, 0, 0, 0, JST).AddDate(0, 0, int(n))
		}
		return time.Time{}
	}
	// Text dates without a year or with ambiguous month/day order are undated.
	value := sheetText(row, i)
	for _, layout := range []string{"2006/1/2", "2006-1-2", "2006年1月2日"} {
		if d, err := time.ParseInLocation(layout, value, JST); err == nil && d.Year() >= 1900 {
			return d
		}
	}
	return time.Time{}
}

func splitOwners(raw string) []string {
	var owners []string
	seen := make(map[string]bool)
	for _, s := range strings.FieldsFunc(raw, func(r rune) bool {
		return strings.ContainsRune(",，、\n\r;；", r)
	}) {
		if name := strings.TrimSpace(s); name != "" && !seen[name] {
			seen[name] = true
			owners = append(owners, name)
		}
	}
	return owners
}

// A label must map to exactly one member and vice versa. Unresolved labels
// remain in Person.Owners to allow plain-text attribution without a mention.
func readMembers(rows []*sheets.RowData) map[string]string {
	names, ids := map[string]int{}, map[string]int{}
	members := map[string]string{}
	for _, row := range rows {
		name, id := sheetText(row, 0), sheetText(row, 1)
		names[name]++
		ids[id]++
		if name != "" && memberIDPattern.MatchString(id) {
			members[name] = id
		}
	}
	for name, id := range members {
		if names[name] != 1 || ids[id] != 1 {
			delete(members, name)
		}
	}
	return members
}
