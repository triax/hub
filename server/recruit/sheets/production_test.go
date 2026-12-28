package sheets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/triax/hub/server/recruit"
	"google.golang.org/api/option"
	api "google.golang.org/api/sheets/v4"
)

// Exercise the actual Sheets v4 client without binding a port or contacting Google.
type productionFake struct {
	t             *testing.T
	m, h          *api.Sheet
	reads, writes int
	beforeRead    func(int)
	beforeWrite   func(*api.BatchUpdateSpreadsheetRequest)
}

func testRow(vals ...string) *api.RowData {
	row := &api.RowData{}
	for _, v := range vals {
		row.Values = append(row.Values, textCell(v))
	}
	return row
}
func prodSetup(t *testing.T, rows ...*api.RowData) (*Production, *productionFake) {
	t.Helper()
	sheet := func(id int64, title string, h []string) *api.Sheet {
		return &api.Sheet{Properties: &api.SheetProperties{SheetId: id, Title: title}, Data: []*api.GridData{{RowData: []*api.RowData{testRow(h...)}}}}
	}
	f := &productionFake{t: t, m: sheet(0, master, headers[0]), h: sheet(7, history, historyHeader)}
	f.m.Data[0].RowData = append(f.m.Data[0].RowData, rows...)
	svc, err := api.NewService(t.Context(), option.WithoutAuthentication(), option.WithHTTPClient(&http.Client{Transport: f}), option.WithEndpoint("https://mock.invalid/"))
	if err != nil {
		t.Fatal(err)
	}
	return NewProduction(svc, "example"), f
}

func (f *productionFake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "mock.invalid" {
		f.t.Fatal("nonlocal connection")
	}
	var data []byte
	switch r.Method {
	case http.MethodGet:
		f.reads++
		if refs := r.URL.Query()["ranges"]; len(refs) == 0 || refs[0] != "進捗管理台帳!A1:K" || len(refs) > 1 && refs[1] != "リクルート活動履歴!A1:I" {
			f.t.Errorf("unexpected range, do not truncate or access the rosters: %v", refs)
		}
		if fields := r.URL.Query().Get("fields"); !strings.Contains(fields, "effectiveValue") || !strings.Contains(fields, "tables(tableId,range)") {
			f.t.Errorf("missing formula results or native table metadata: %s", fields)
		}
		if f.beforeRead != nil {
			f.beforeRead(f.reads)
		}
		sheets := []*api.Sheet{f.m}
		if len(r.URL.Query()["ranges"]) == 2 {
			sheets = append(sheets, f.h)
		}
		data, _ = json.Marshal(&api.Spreadsheet{Sheets: sheets})
	case http.MethodPost:
		if !strings.HasSuffix(r.URL.Path, ":batchUpdate") {
			f.t.Fatalf("unexpected endpoint %s", r.URL)
		}
		f.writes++
		var batch api.BatchUpdateSpreadsheetRequest
		if err := json.NewDecoder(r.Body).Decode(&batch); err != nil {
			f.t.Fatal(err)
		}
		if f.beforeWrite != nil {
			f.beforeWrite(&batch)
		}
		for _, op := range batch.Requests {
			target := func(id int64) *api.GridData {
				switch id {
				case 0:
					return f.m.Data[0]
				case 7:
					return f.h.Data[0]
				default:
					f.t.Fatal("wrong sheet")
					return nil
				}
			}
			if a := op.AppendCells; a != nil {
				if a.Fields != "userEnteredValue,textFormatRuns,note" {
					f.t.Error("incorrect append fields")
				}
				g := target(a.SheetId)
				g.RowData = append(g.RowData, a.Rows...)
				continue
			}
			if op.UpdateCells == nil {
				f.t.Fatal("unexpected write")
			}
			u := op.UpdateCells
			row := target(u.Start.SheetId).RowData[u.Start.RowIndex]
			for len(row.Values) <= int(u.Start.ColumnIndex) {
				row.Values = append(row.Values, &api.CellData{})
			}
			c := row.Values[u.Start.ColumnIndex]
			x := u.Rows[0].Values[0]
			switch u.Fields {
			case "note":
				c.Note = x.Note
			case "userEnteredValue":
				c.UserEnteredValue = x.UserEnteredValue
			case "userEnteredValue,textFormatRuns":
				c.UserEnteredValue = x.UserEnteredValue
				c.TextFormatRuns = x.TextFormatRuns
			default:
				f.t.Fatalf("unexpected update mask %s", u.Fields)
			}
		}
		data = []byte("{}")
	default:
		f.t.Fatal("unexpected request")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header), Request: r}, nil
}
func exampleReport() (recruit.Source, recruit.Report) {
	s := recruit.Source{TS: "1700000100.000001", ThreadTS: "1700000000.000001", User: "UDEMO", Channel: "CDEMO", URL: "https://example.slack.com/archives/CDEMO/p1700000100000001", Text: "架空 甲さんが来週の練習に参加"}
	a := recruit.Report{Name: "架空 甲", Family: "架空", Given: "甲", Full: true, University: "架空大", Kind: "練習参加予定", Practice: "来週", Quote: s.Text, Inviter: "紹介者", Position: "QB"}
	return s, a
}
func fakeCandidate(id, name, university string) *api.RowData {
	return testRow(id, name, "学生", "", university, "QB", "可", "LINE", "要返信", "担当例", "手入力 🏈")
}
func TestProductionNewAndReplay(t *testing.T) {
	p, f := prodSetup(t)
	s, a := exampleReport()
	out, err := p.Save(t.Context(), s, a, "")
	if err != nil || !out.Added || out.Profile.Name != a.Name || !strings.HasPrefix(out.Profile.ID, "RC-") || out.ActivityID == "" {
		t.Fatal(out, err)
	}
	if f.writes != 1 || len(f.h.Data[0].RowData) != 2 || len(f.m.Data[0].RowData) != 2 {
		t.Fatal("atomic append")
	}
	m, h := f.m.Data[0].RowData[1], f.h.Data[0].RowData[1]
	for _, i := range []int{2, 6, 7, 8, 9} {
		if valueAt(m, i) != "" {
			t.Fatalf("unexpected value in %d", i)
		}
	}
	if valueAt(h, 6) != s.User || valueAt(h, 7) != a.Quote || valueAt(h, 4) != a.Kind || valueAt(h, 3) != a.Inviter || valueAt(h, 5) != "来週" {
		t.Fatal("evidence mismatch")
	}
	links := cellLinks(at(h, 8))
	if len(links) != 2 || links[0] != s.URL+"?thread_ts="+s.ThreadTS+"&cid="+s.Channel || !strings.HasSuffix(links[1], "p1700000000000001") {
		t.Fatal(links)
	}
	if !strings.Contains(valueAt(m, 10), links[0]) || !strings.Contains(valueAt(m, 10), links[1]) {
		t.Fatal("missing source link")
	}
	out2, err := p.Save(t.Context(), s, a, "")
	if err != nil || !out2.Added || out2.ActivityID != out.ActivityID || out2.Profile != out.Profile || f.writes != 1 {
		t.Fatal(out2, err)
	}
}
func TestProductionLinksAfterNormalization(t *testing.T) {
	for _, mode := range []string{"hyperlink", "format"} {
		t.Run(mode, func(t *testing.T) {
			p, f := prodSetup(t)
			s, a := exampleReport()
			s.ThreadTS = ""
			a.Name = unknownPlayer
			a.Full = false
			f.beforeRead = func(_ int) {
				if len(f.h.Data[0].RowData) < 2 {
					return
				}
				c := at(f.h.Data[0].RowData[1], 8)
				c.TextFormatRuns = nil
				if mode == "hyperlink" {
					c.Hyperlink = s.URL
				} else {
					c.UserEnteredFormat = &api.CellFormat{TextFormat: &api.TextFormat{Link: &api.Link{Uri: s.URL}}}
				}
			}
			for range 2 {
				out, err := p.Save(t.Context(), s, a, "")
				if err != nil || out.Profile.ID != "" || out.Added {
					t.Fatal(out, err)
				}
			}
			if f.writes != 1 || len(f.m.Data[0].RowData) != 1 {
				t.Fatal("duplicate or unidentified registration")
			}
		})
	}
}
func TestProductionChoiceUpdatesHistoryInPlace(t *testing.T) {
	p, f := prodSetup(t, fakeCandidate("RC-D1", "架空 甲", "架空大学"), fakeCandidate("RC-D2", "架空 乙", "別大学"))
	s, a := exampleReport()
	a.Name = "架空"
	a.University = ""
	a.Full = false
	out, err := p.Save(t.Context(), s, a, "")
	if err != nil || len(out.Candidates) != 2 || out.Profile.ID != "" {
		t.Fatal(out, err)
	}
	h := f.h.Data[0].RowData[1]
	links := cellLinks(at(h, 8))
	if _, err = p.Save(t.Context(), s, a, "MISSING"); !errors.Is(err, recruit.ErrConflict) {
		t.Fatal(err)
	}
	picked, err := p.Save(t.Context(), s, a, "RC-D2")
	if err != nil || picked.Profile.ID != "RC-D2" || picked.ActivityID != out.ActivityID || picked.Added {
		t.Fatal(picked, err)
	}
	if valueAt(h, 1) != "架空 乙" || valueAt(h, 7) != s.Text || !reflect.DeepEqual(links, cellLinks(at(h, 8))) || len(f.h.Data[0].RowData) != 2 {
		t.Fatal("history row changed unexpectedly")
	}
	if valueAt(f.m.Data[0].RowData[1], 10) != "手入力 🏈" || !strings.HasPrefix(picked.Profile.Notes, "手入力 🏈\n") {
		t.Fatal("overwrote existing notes")
	}
	if _, err = p.Save(t.Context(), s, a, "RC-D1"); !errors.Is(err, recruit.ErrConflict) {
		t.Fatal("stale choice accepted")
	}
	if _, err = p.Save(t.Context(), s, a, ""); err != nil || f.writes != 2 {
		t.Fatal(err)
	}
}
func TestProductionCardSurnamesAndNumbers(t *testing.T) {
	p, f := prodSetup(t, fakeCandidate("RC-A", "架空 甲", "架空大学"))
	s, a := exampleReport()
	a.Name = "架空"
	a.Batch = true
	a.Full = false
	a.Kind = "名刺配布済み"
	for _, n := range []string{"１", "2", "1"} {
		a.Quote = "#" + n + " QB 架空"
		out, err := p.Save(t.Context(), s, a, "")
		if err != nil || out.Profile.ID != "" || len(out.Candidates) != 0 {
			t.Fatal(out, err)
		}
	}
	if f.writes != 2 || len(f.h.Data[0].RowData) != 3 || len(f.m.Data[0].RowData) != 2 {
		t.Fatal("card deduplication")
	}
}
func TestProductionJoinAndManualEdit(t *testing.T) {
	for _, i := range []int{-1, 1, 2, 3, 4, 8, 9} {
		p, f := prodSetup(t, fakeCandidate("RC-EX", "架空 甲", "架空大学"))
		row := f.m.Data[0].RowData[1]
		before := readProfile(row)
		if i >= 0 {
			row.Values[i] = textCell("事前の変更")
		}
		err := p.ApproveJoin(t.Context(), before)
		if i >= 0 {
			if !errors.Is(err, recruit.ErrConflict) || f.writes != 0 {
				t.Fatalf("ignored manual change to %d: %v", i, err)
			}
		} else {
			if err != nil || valueAt(row, 8) != "入部済み" || valueAt(row, 9) != before.Owner || valueAt(row, 10) != before.Notes {
				t.Fatal(err)
			}
			if err = p.ApproveJoin(t.Context(), before); err != nil || f.writes != 1 {
				t.Fatal("join replay")
			}
		}
	}
}
func TestProductionFailClosed(t *testing.T) {
	for _, mode := range []string{"edit", "sort", "formula", "header", "master-header", "url"} {
		t.Run(mode, func(t *testing.T) {
			original := fakeCandidate("RC-A", "架空 甲", "架空大学")
			p, f := prodSetup(t, original, fakeCandidate("RC-B", "架空 乙", "別大学"))
			s, a := exampleReport()
			switch mode {
			case "edit":
				f.beforeRead = func(i int) {
					if i == 2 {
						original.Values[10] = textCell("先に変更")
					}
				}
			case "sort":
				f.beforeRead = func(i int) {
					if i == 2 {
						rows := f.m.Data[0].RowData
						rows[1], rows[2] = rows[2], rows[1]
					}
				}
			case "formula":
				v := "=1"
				original.Values[10] = formulaCell(v)
			case "header":
				f.h.Data[0].RowData[0].Values[4] = textCell("別の列")
			case "master-header":
				f.m.Data[0].RowData[0].Values[10] = textCell("別の列")
			case "url":
				s.URL = "https://example.org/"
			}
			if _, err := p.Save(t.Context(), s, a, ""); err == nil || f.writes != 0 {
				t.Fatalf("%v, writes %d", err, f.writes)
			}
		})
	}
}

func TestProductionUnsafeIdentityOnlyWritesHistory(t *testing.T) {
	for _, mode := range []string{"duplicate", "case-duplicate", "missing-name", "formula-error", "same-name", "surname", "unresolved", "bad-id"} {
		t.Run(mode, func(t *testing.T) {
			s, a := exampleReport()
			one := fakeCandidate("RC-A", a.Name, "架空大学")
			other := fakeCandidate("RC-B", "別人 乙", "別大学")
			switch mode {
			case "duplicate":
				other.Values[0] = textCell("RC-A")
			case "case-duplicate":
				other.Values[0] = textCell("rc-a")
			case "missing-name":
				other.Values[1] = textCell("")
			case "formula-error":
				other.Values[1] = formulaCell("=NA()")
				other.Values[1].EffectiveValue = &api.ExtendedValue{ErrorValue: &api.ErrorValue{Type: "N_A"}}
			case "same-name":
				other = fakeCandidate("", "架空　甲", "別大学")
			case "surname":
				other = fakeCandidate("", "架空 乙", "別大学")
				a.Name, a.Full = "架空", false
			case "unresolved":
				one.Values[2] = textCell("要照合")
			case "bad-id":
				one.Values[0] = textCell("不正な ID")
			}
			p, f := prodSetup(t, one, other)
			before, _ := json.Marshal(f.m)
			if _, err := p.List(t.Context()); !errors.Is(err, recruit.ErrConflict) {
				t.Fatalf("incomplete roster presented as complete: %v", err)
			}
			for range 2 {
				got, err := p.Save(t.Context(), s, a, "")
				if err != nil || got.ActivityID == "" || got.Added || got.Profile.ID != "" || len(got.Candidates) != 0 {
					t.Fatalf("unexpected attribution: %+v %v", got, err)
				}
			}
			h := f.h.Data[0].RowData
			if len(h) != 2 || valueAt(h[1], 7) != a.Quote || len(cellLinks(at(h[1], 8))) != 2 || len(strings.Fields(at(h[1], 8).Note)) != 2 {
				t.Fatal("must retain a single unassigned report with source and thread links")
			}
			if _, err := p.Save(t.Context(), s, a, "RC-A"); !errors.Is(err, recruit.ErrConflict) {
				t.Fatalf("stale choice was accepted: %v", err)
			}
			if mode != "bad-id" && mode != "surname" {
				if err := p.ApproveJoin(t.Context(), readProfile(one)); !errors.Is(err, recruit.ErrConflict) {
					t.Fatalf("unsafe promotion: %v", err)
				}
			}
			after, _ := json.Marshal(f.m)
			if !bytes.Equal(before, after) || f.writes != 1 {
				t.Fatal("unsafe master write or repeated history")
			}
		})
	}
}

func TestProductionMixedBatchWithUnrelatedInvalidRows(t *testing.T) {
	s, a := exampleReport()
	missing, fresh := a, a
	missing.Name, missing.Family, missing.Given = "別人 乙", "別人", "乙"
	fresh.Name, fresh.Family, fresh.Given = "新規 丙", "新規", "丙"
	missing.Quote, fresh.Quote = missing.Name+"が参加", fresh.Name+"が参加"
	s.Text += "\n" + missing.Quote + "\n" + fresh.Quote
	good := fakeCandidate("RC-A", a.Name, "架空大学")
	bad := fakeCandidate("RC-B", missing.Name, "架空大")
	bad.Values[2] = textCell("ID重複")
	p, f := prodSetup(t, bad, good)
	before, _ := json.Marshal(bad)
	input := []recruit.Report{missing, a, fresh}
	for range 2 {
		out, err := p.SaveBatch(t.Context(), s, input)
		if err != nil || len(out) != len(input) || out[0].Profile.ID != "" || out[1].Profile.ID != "RC-A" || out[2].Profile.ID != "" || out[2].Added {
			t.Fatalf("unexpected attribution: %+v %v", out, err)
		}
	}
	after, _ := json.Marshal(bad)
	if !bytes.Equal(before, after) || f.writes != 1 || len(f.h.Data[0].RowData) != 4 || len(f.m.Data[0].RowData) != 3 || !hasOriginalNote(valueAt(good, 10), s.URL) {
		t.Fatal("did not isolate broken row, prevent new registrations and preserve all history")
	}
	// After repair, replay fills the existing history entry without duplicating it.
	bad.Values[2] = textCell("学生")
	got, err := p.SaveBatch(t.Context(), s, input)
	if err != nil || len(got) != 3 || got[0].Profile.ID != "RC-B" || !got[2].Added || len(f.h.Data[0].RowData) != 4 || len(f.m.Data[0].RowData) != 4 {
		t.Fatalf("failed to recover after repair: %+v %v", got, err)
	}
}

// Count requests and inspect the wire shape against native ProgressMaster
// columns; this is an HTTP contract test, not a live spreadsheet mutation.
func TestProductionNativeBatchAndReplay(t *testing.T) {
	for _, size := range []int{843, 1012} {
		t.Run(fmt.Sprintf("%d人", size), func(t *testing.T) {
			p, f := prodSetup(t)
			m := f.m.Data[0]
			for i := range size {
				r := fakeCandidate(fmt.Sprintf("R-%04d", i+1), fmt.Sprintf("仮想%04d", i), "架空大学")
				for col := 1; col < 6; col++ {
					old := r.Values[col].UserEnteredValue
					r.Values[col] = formulaCell("=INDEX(A:A,ROW())")
					r.Values[col].EffectiveValue = old
				}
				m.RowData = append(m.RowData, r)
			}
			table := &api.Table{Name: "ProgressMaster", TableId: "test-table", Range: &api.GridRange{EndColumnIndex: 11, EndRowIndex: int64(size + 1)}}
			for i := range 11 {
				prop := &api.TableColumnProperties{ColumnIndex: int64(i), ColumnName: headers[0][i]}
				if i >= 6 && i <= 8 {
					prop.ColumnType = "DROPDOWN"
				}
				table.ColumnProperties = append(table.ColumnProperties, prop)
			}
			f.m.Tables = []*api.Table{table}
			blocked := m.RowData[size]
			old, _ := json.Marshal(blocked.Values[:10])
			f.beforeWrite = func(batch *api.BatchUpdateSpreadsheetRequest) {
				if len(batch.Requests) != 3 {
					t.Fatalf("expected one update + two appends, got %d", len(batch.Requests))
				}
				first := batch.Requests[0].UpdateCells
				if first == nil || first.Start.ColumnIndex != 10 || first.Start.RowIndex != int64(size) || first.Fields != "userEnteredValue,textFormatRuns" {
					t.Fatal("master update moved")
				}
				appends := map[int64]*api.AppendCellsRequest{}
				for _, req := range batch.Requests[1:] {
					if req.AppendCells == nil {
						t.Fatal("expected append")
					}
					appends[req.AppendCells.SheetId] = req.AppendCells
				}
				if appends[0].TableId != table.TableId || len(appends[0].Rows) != 9 || len(appends[7].Rows) != 10 {
					t.Fatal("native table ID or deduplication mismatch")
				}
				for _, row := range appends[0].Rows {
					for _, j := range []int{6, 7, 8, 9} {
						if at(row, j).UserEnteredValue != nil || at(row, j).DataValidation != nil {
							t.Fatalf("column %d must be untouched", j)
						}
					}
				}
			}
			s, a := exampleReport()
			a.Name = valueAt(blocked, 1)
			a.Family = "仮想"
			a.Given = strings.TrimPrefix(a.Name, "仮想")
			a.Quote = a.Name + "が参加"
			s.Text = a.Quote
			input := []recruit.Report{a}
			for _, label := range []string{"甲", "乙", "丙", "丁", "戊", "己", "庚", "辛", "壬"} {
				r := a
				r.Name = "仮例 " + label
				r.Family = "仮例"
				r.Given = label
				r.Quote = r.Name + "が参加"
				input = append(input, r)
				s.Text += "\n" + r.Quote
			}
			input = append(input, input[0], input[4])
			out, err := p.SaveBatch(t.Context(), s, input)
			if err != nil || len(out) != len(input) {
				t.Fatal(len(out), err)
			}
			if f.reads > 3 || f.writes != 1 {
				t.Fatalf("N+1 API calls: reads=%d writes=%d", f.reads, f.writes)
			}
			t.Logf("10 unique reports + 2 repeats, %d existing rows: %d reads, %d writes", size, f.reads, f.writes)
			after, _ := json.Marshal(blocked.Values[:10])
			if !bytes.Equal(old, after) {
				t.Fatal("modified original data or removed profile formulas")
			}
			for i, item := range out {
				if item.Profile.Name != input[i].Name || item.Added != (i != 0 && i != 10) {
					t.Fatalf("result %d out of order or incorrect Added flag: %+v", i, item)
				}
			}
			if out[0].ActivityID != out[10].ActivityID || out[4].ActivityID != out[11].ActivityID {
				t.Fatal("duplicate id")
			}
			beforeReads := f.reads
			again, err := p.SaveBatch(t.Context(), s, input)
			if err != nil || !reflect.DeepEqual(out, again) || f.writes != 1 || f.reads-beforeReads != 1 {
				t.Fatalf("replay changed results or repeated work: reads=%d writes=%d err=%v", f.reads, f.writes, err)
			}
		})
	}
}

func TestProductionSortOrManualEditCancelsWholeBatch(t *testing.T) {
	row := fakeCandidate("R-X", "架空 甲", "架空大学")
	p, f := prodSetup(t, row)
	s, a := exampleReport()
	other := a
	other.Name = "仮想 乙"
	other.Family = "仮想"
	other.Given = "乙"
	s.Text += "\n" + other.Name
	f.beforeRead = func(n int) {
		if n == 2 {
			row.Values[10] = textCell("途中で手書き")
		}
	}
	if _, err := p.SaveBatch(t.Context(), s, []recruit.Report{other, a}); !errors.Is(err, recruit.ErrConflict) || f.writes != 0 {
		t.Fatalf("should not partially write batch: %v", err)
	}
}

func TestProductionRootAndReplyHaveDifferentKeys(t *testing.T) {
	p, f := prodSetup(t, fakeCandidate("R-1", "架空 甲", "架空大学"))
	s, a := exampleReport()
	first, err := p.Save(t.Context(), s, a, "")
	if err != nil {
		t.Fatal(err)
	}
	root := s
	root.TS = s.ThreadTS
	root.ThreadTS = ""
	root.URL = cellLinks(at(f.h.Data[0].RowData[1], 8))[1]
	second, err := p.Save(t.Context(), root, a, "")
	if err != nil || first.ActivityID == second.ActivityID || len(f.h.Data[0].RowData) != 3 || strings.Count(second.Profile.Notes, root.URL) != 2 {
		t.Fatal(err, second)
	}
}
