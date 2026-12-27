package sheets

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/triax/hub/server/recruit"
	"google.golang.org/api/option"
	api "google.golang.org/api/sheets/v4"
)

const bookPath = "/v4/spreadsheets/test-ledger"

type mockBook struct {
	values  map[string][][]any
	onWrite func(*testing.T, *http.Request)
	writes  atomic.Int32
}

func fakeBook(t *testing.T) (*Ledger, *mockBook) {
	t.Helper()
	f := &mockBook{values: map[string][][]any{
		"進捗管理台帳!A1:K1": {{"候補ID", "選手名", "区分", "所属チーム", "出身大学", "ポジション", "連絡可否", "連絡手段", "進捗", "主担当", "備考"}},
		"社会人リスト!A1:I1": {{"候補ID", "選手名", "所属チーム", "Pos", "出身大学", "リーグ", "生年月日", "TRIAX選手（生年）", "サマリ元行"}},
		"学生リスト!A1:H1":  {{"候補ID", "選手名", "大学名", "Pos", "卒業生No.", "卒業生一覧の備考", "TRIAX選手（生年）", "サマリ元行"}},
		"進捗管理台帳!A2:A":  {{"ST-1"}, {}, {"R-0001"}},
		"進捗管理台帳!H2:K":  {{}, {}, {"LINE", "返信待ち", "田中", "手入力"}},
		"社会人リスト!A2:E":  {{"R-0001", "北浜 太郎", "北浜クラブ", "OL", "南浜大"}},
		"学生リスト!A2:C":   {{"ST-1", "青山 二郎", "青葉大"}},
		"進捗管理台帳!A4":    {{"R-0001"}},
		"進捗管理台帳!H4":    {{"LINE"}},
		"進捗管理台帳!I4":    {{"返信待ち"}},
		"進捗管理台帳!J4":    {{"田中"}},
		"進捗管理台帳!K4":    {{"手入力"}},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == bookPath+"/values:batchGet":
			if r.URL.Query().Get("valueRenderOption") != "FORMULA" {
				t.Error("must detect formula cells")
			}
			data := api.BatchGetValuesResponse{}
			for _, ref := range r.URL.Query()["ranges"] {
				v, ok := f.values[ref]
				if !ok {
					t.Errorf("unexpected range %q", ref)
				}
				data.ValueRanges = append(data.ValueRanges, &api.ValueRange{Range: ref, Values: v})
			}
			json.NewEncoder(w).Encode(data)
		case r.Method == "GET" && r.URL.Path == bookPath:
			w.Write([]byte(`{"sheets":[{"properties":{"sheetId":0,"title":"進捗管理台帳"}},{"properties":{"sheetId":42,"title":"学生リスト"}},{"properties":{"sheetId":57,"title":"社会人リスト"}}]}`))
		case r.Method == "PUT" || r.Method == "POST":
			f.writes.Add(1)
			if f.onWrite == nil {
				t.Error("unexpected write")
				http.Error(w, "no", http.StatusBadRequest)
				return
			}
			f.onWrite(t, r)
			w.Write([]byte(`{"updatedCells":1,"replies":[{},{}]}`))
		default:
			t.Errorf("unexpected Sheets operation %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	svc, err := api.NewService(context.Background(), option.WithoutAuthentication(), option.WithEndpoint(server.URL+"/"), option.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return New(svc, "test-ledger"), f
}

func TestListJoinsRostersByID(t *testing.T) {
	l, _ := fakeBook(t)
	players, err := l.List(t.Context())
	want := []recruit.Player{
		{ID: "ST-1", Name: "青山 二郎", Category: "学生", University: "青葉大"},
		{ID: "R-0001", Name: "北浜 太郎", Category: "社会人", Team: "北浜クラブ", University: "南浜大", Contact: "LINE", Progress: "返信待ち", Owner: "田中", Notes: "手入力"},
	}
	if err != nil || !reflect.DeepEqual(players, want) {
		t.Fatalf("%+v %v", players, err)
	}
}

func TestChangeSingleRawCell(t *testing.T) {
	for _, tc := range []struct {
		field              recruit.Field
		col, before, after string
	}{
		{recruit.Contact, "H", "LINE", "インスタ公式"},
		{recruit.Progress, "I", "返信待ち", "練習参加予定"},
		{recruit.Owner, "J", "田中", "=文字列"},
		{recruit.Notes, "K", "手入力", "手入力\n発言の参照先"},
	} {
		t.Run(string(tc.field), func(t *testing.T) {
			l, b := fakeBook(t)
			b.onWrite = func(t *testing.T, r *http.Request) {
				var v api.ValueRange
				if r.Method != "PUT" || r.URL.Path != bookPath+"/values/進捗管理台帳!"+tc.col+"4" || r.URL.Query().Get("valueInputOption") != "RAW" {
					t.Errorf("unexpected write %s", r.URL)
				}
				if json.NewDecoder(r.Body).Decode(&v) != nil || !reflect.DeepEqual(v.Values, [][]any{{tc.after}}) {
					t.Errorf("expected just the target cell: %+v", v.Values)
				}
			}
			if err := l.Change(t.Context(), "R-0001", tc.field, tc.before, tc.after); err != nil || b.writes.Load() != 1 {
				t.Fatalf("change: %v, writes: %d", err, b.writes.Load())
			}
		})
	}
}

func TestConflictsNeverWrite(t *testing.T) {
	for _, tc := range []struct {
		name, ref string
		testData  [][]any
		want      error
	}{
		{"並べ替え", "進捗管理台帳!A4", [][]any{{"ST-1"}}, recruit.ErrConflict},
		{"手入力", "進捗管理台帳!I4", [][]any{{"要返信"}}, recruit.ErrConflict},
		{"同じ変更済み", "進捗管理台帳!I4", [][]any{{"練習参加予定"}}, nil},
		{"数式", "進捗管理台帳!I4", [][]any{{"=A2"}}, recruit.ErrConflict},
		{"列変更", "進捗管理台帳!A1:K1", [][]any{{"ID"}}, recruit.ErrInvalid},
		{"名簿の重複", "学生リスト!A2:C", [][]any{{"ST-1", "青山 二郎"}, {"R-0001", "別の選手"}}, recruit.ErrConflict},
		{"台帳の重複", "進捗管理台帳!A2:A", [][]any{{"R-0001"}, {"ST-1"}, {"R-0001"}}, recruit.ErrConflict},
		{"名簿のみ", "進捗管理台帳!A2:A", [][]any{{}, {}, {"R-0001"}}, recruit.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, b := fakeBook(t)
			b.values[tc.ref] = tc.testData
			err := l.Change(t.Context(), "R-0001", recruit.Progress, "返信待ち", "練習参加予定")
			if !errors.Is(err, tc.want) || b.writes.Load() != 0 {
				t.Fatalf("change: %v, writes: %d", err, b.writes.Load())
			}
		})
	}
}

func TestRegisterBatch(t *testing.T) {
	for _, tc := range []struct {
		class   string
		sheetID int64
		uniCol  int
	}{{"学生", 42, 2}, {"社会人", 57, 4}} {
		t.Run(tc.class, func(t *testing.T) {
			l, b := fakeBook(t)
			p := recruit.Player{ID: "R-0003", Name: "南浜 三郎", Category: tc.class, University: "南浜大", Contact: "LINE", Notes: "=文字列"}
			if tc.class == "社会人" {
				p.Team = "北浜クラブ"
			}
			b.onWrite = func(t *testing.T, r *http.Request) {
				var batch api.BatchUpdateSpreadsheetRequest
				if r.Method != "POST" || r.URL.Path != bookPath+":batchUpdate" || json.NewDecoder(r.Body).Decode(&batch) != nil || len(batch.Requests) != 2 {
					t.Errorf("expected one atomic registration batch")
					return
				}
				roster, progress := batch.Requests[0].AppendCells, batch.Requests[1].AppendCells
				if roster == nil || progress == nil || roster.SheetId != tc.sheetID || progress.SheetId != 0 || len(roster.Rows) != 1 || len(progress.Rows) != 1 {
					t.Errorf("wrong sheets: %+v", batch)
					return
				}
				row, a := progress.Rows[0].Values, roster.Rows[0].Values
				if len(row) != 11 || len(a) != tc.uniCol+1 || *row[0].UserEnteredValue.StringValue != p.ID || *a[0].UserEnteredValue.StringValue != p.ID || *a[tc.uniCol].UserEnteredValue.StringValue != p.University {
					t.Errorf("ID or profile mismatch")
					return
				}
				for _, c := range row[1:6] {
					if c.UserEnteredValue == nil || c.UserEnteredValue.FormulaValue == nil || !strings.Contains(*c.UserEnteredValue.FormulaValue, "ROW()") {
						t.Error("missing dynamic lookup")
					}
				}
				if row[6].UserEnteredValue != nil || row[8].UserEnteredValue != nil || row[9].UserEnteredValue != nil || *row[7].UserEnteredValue.StringValue != "LINE" || *row[10].UserEnteredValue.StringValue != p.Notes {
					t.Error("unexpected G:K values")
				}
			}
			if err := l.Register(t.Context(), p); err != nil || b.writes.Load() != 1 {
				t.Fatalf("register: %v, writes: %d", err, b.writes.Load())
			}
		})
	}
}

func TestRejectUnapprovedOrDuplicate(t *testing.T) {
	l, b := fakeBook(t)
	for _, p := range []recruit.Player{
		{ID: "ST-1", Name: "重複", Category: "学生"},
		{ID: "ST-3", Name: "青山　二郎", Category: "学生"},
		{ID: "ST-3", Name: "新規", Category: "学生", Owner: "田中"},
		{ID: "ST-3", Name: "新規", Category: "学生", Progress: "要返信"},
		{ID: "ST-3", Name: "新規", Category: "不明"},
	} {
		if err := l.Register(t.Context(), p); err == nil {
			t.Errorf("unexpected registration: %+v", p)
		}
	}
	for _, field := range []recruit.Field{recruit.Notes, recruit.Registration, recruit.Progress, recruit.Contact} {
		if err := l.Change(t.Context(), "R-0001", field, "手入力", "無効"); !errors.Is(err, recruit.ErrInvalid) {
			t.Errorf("%s: %v", field, err)
		}
	}
	if b.writes.Load() != 0 {
		t.Fatal("should not write")
	}
}
