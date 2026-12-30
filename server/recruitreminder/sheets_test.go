package recruitreminder

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

// Use an in-memory transport so the tests never access Google or ADC.
type ledgerTransport func(*http.Request) (*http.Response, error)

func (fn ledgerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func ledgerRow(values ...any) *sheets.RowData {
	row := &sheets.RowData{}
	for _, v := range values {
		cell := &sheets.CellData{}
		switch x := v.(type) {
		case string:
			cell.EffectiveValue = &sheets.ExtendedValue{StringValue: &x}
		case float64:
			cell.EffectiveValue = &sheets.ExtendedValue{NumberValue: &x}
		}
		row.Values = append(row.Values, cell)
	}
	return row
}

func ledgerFixture() *sheets.Spreadsheet {
	return &sheets.Spreadsheet{SpreadsheetId: "test-book", Sheets: []*sheets.Sheet{
		{Properties: &sheets.SheetProperties{Title: "学生リスト", SheetId: 9}},
		{Properties: &sheets.SheetProperties{Title: "担当者マスタ", SheetId: 8}, Data: []*sheets.GridData{{RowData: []*sheets.RowData{
			ledgerRow("主担当の候補", "SlackユーザーID"),
			ledgerRow("担当甲", " U00000001 "), ledgerRow("担当 乙 ", "W00000002"),
		}}}},
		{Properties: &sheets.SheetProperties{Title: "進捗管理台帳", SheetId: 5}, Data: []*sheets.GridData{{RowData: []*sheets.RowData{
			ledgerRow("候補ID", "選手名", "区分", "所属チーム", "出身大学", "ポジション", "リクルートステータス", "主担当", "次のアクション", "アクション予定日", "備考"),
			ledgerRow(7.0, " 選手A ", "", "", "", "WR", "連絡中（LINE）", "担当甲, 担当 乙、担当甲，担当丙\n担当丁", "練習参加する", 46391.5, " 初参加予定 "),
			ledgerRow("自動採番済", "　"),
			ledgerRow(0.0, "選手A", "", "", "", "DB", "練習参加済", nil, "食事をする", "2027/01/05"),
			ledgerRow("", "選手B"),
		}}}},
	}}
}

func readLedgerFixture(t *testing.T, doc *sheets.Spreadsheet, code int) (Ledger, error) {
	t.Helper()
	client := &http.Client{Transport: ledgerTransport(func(req *http.Request) (*http.Response, error) {
		q := req.URL.Query()
		if req.Method != http.MethodGet || req.URL.Path != "/v4/spreadsheets/test-book" ||
			!slices.Equal(q["ranges"], []string{"'進捗管理台帳'!A:K", "'担当者マスタ'!A:B"}) || !strings.Contains(q.Get("fields"), "effectiveValue") {
			t.Fatalf("unexpected spreadsheet request")
		}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b))}, nil
	})}
	svc, err := sheets.NewService(context.Background(), option.WithHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	return ReadLedger(context.Background(), svc, "test-book")
}

func TestReadLedger(t *testing.T) {
	got, err := readLedgerFixture(t, ledgerFixture(), 200)
	if err != nil {
		t.Fatal(err)
	}
	want := Ledger{
		GID:     5,
		Members: map[string]string{"担当甲": "U00000001", "担当 乙": "W00000002"},
		People: []Person{
			{ID: "7", Name: "選手A", Position: "WR", Status: "連絡中（LINE）", Owners: []string{"担当甲", "担当 乙", "担当丙", "担当丁"}, Action: "練習参加する", Date: time.Date(2027, 1, 4, 0, 0, 0, 0, JST), Note: "初参加予定"},
			{Name: "選手A", Position: "DB", Status: "練習参加済", Action: "食事をする", Date: time.Date(2027, 1, 5, 0, 0, 0, 0, JST)},
			{Name: "選手B"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestLedgerRejectsSchemaDriftAndRedactsErrors(t *testing.T) {
	for name, change := range map[string]func(*sheets.Spreadsheet){
		"wrong workbook": func(d *sheets.Spreadsheet) { d.SpreadsheetId = "other" },
		"missing tab":    func(d *sheets.Spreadsheet) { d.Sheets = d.Sheets[:2] },
		"duplicate tab":  func(d *sheets.Spreadsheet) { d.Sheets = append(d.Sheets, d.Sheets[1]) },
		"wrong master":   func(d *sheets.Spreadsheet) { d.Sheets[1].Data[0].RowData[0] = ledgerRow("氏名", "Slack") },
		"wrong column":   func(d *sheets.Spreadsheet) { d.Sheets[2].Data[0].RowData[0].Values[7] = nil },
		"shifted range":  func(d *sheets.Spreadsheet) { d.Sheets[2].Data[0].StartRow = 1 },
		"empty range":    func(d *sheets.Spreadsheet) { d.Sheets[2].Data[0].RowData = nil },
	} {
		t.Run(name, func(t *testing.T) {
			doc := ledgerFixture()
			change(doc)
			got, err := readLedgerFixture(t, doc, 200)
			if err != errLedgerSchema || !reflect.DeepEqual(got, Ledger{}) {
				t.Fatalf("expected schema error with empty result")
			}
		})
	}
	_, err := readLedgerFixture(t, ledgerFixture(), http.StatusForbidden)
	if err == nil || strings.Contains(err.Error(), "test-book") || strings.Contains(err.Error(), "選手A") {
		t.Fatal("expected redacted transport error")
	}
}

func TestLedgerAmbiguousMemberMappingsAreNotUsed(t *testing.T) {
	got := readMembers([]*sheets.RowData{
		ledgerRow("甲", "U00000001"), ledgerRow("甲", "U00000002"),
		ledgerRow("乙", "U00000003"), ledgerRow("丙", "U00000003"),
		ledgerRow("丁", "U00000004"), ledgerRow("丁", ""),
		ledgerRow("戊", "<@U00000005>"), ledgerRow("己", "U00000006"),
		ledgerRow("庚", "C00000007"), ledgerRow("辛", "U"),
	})
	if !reflect.DeepEqual(got, map[string]string{"己": "U00000006"}) {
		t.Fatal("ambiguous or invalid mappings must stay unresolved")
	}
}

func TestSheetDate(t *testing.T) {
	for _, v := range []any{"2027年1月4日", "2027-01-04", "2027/1/4", 46391.0, 46391.99} {
		if got := sheetDate(ledgerRow(v), 0); got != time.Date(2027, 1, 4, 0, 0, 0, 0, JST) {
			t.Errorf("date %v got %v", v, got)
		}
	}
	for _, v := range []any{"", "未定", "1/4", "2027-02-29", "01/04/2027", nil, -1.0, 0.0, 2958466.0} {
		if !sheetDate(ledgerRow(v), 0).IsZero() {
			t.Errorf("should not guess date %v", v)
		}
	}
}
