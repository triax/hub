package slackbot

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/triax/hub/server/recruit"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

// In-memory transport validates actual SDK requests and emulates atomic
// batches. A simulated lost response can occur after the change was applied.
type testStateSheets struct {
	doc                   sheets.Spreadsheet
	reads, writes, lostAt int
	quotaAt, rejections   int
	failRead              bool
}

func setupStateSheets(t *testing.T) (*prodStore, *testStateSheets) {
	t.Helper()
	const id = 72
	f := &testStateSheets{doc: sheets.Spreadsheet{Sheets: []*sheets.Sheet{{
		Properties:      &sheets.SheetProperties{Title: storeTitle, SheetId: id, Hidden: true, GridProperties: &sheets.GridProperties{RowCount: 256, ColumnCount: 6}},
		ProtectedRanges: []*sheets.ProtectedRange{{Range: &sheets.GridRange{SheetId: id}, RequestingUserCanEdit: true}},
		Data:            []*sheets.GridData{{RowData: []*sheets.RowData{storeRow(storeMagic)}}},
	}}}}
	svc, err := sheets.NewService(t.Context(), option.WithHTTPClient(&http.Client{Transport: f}))
	if err != nil {
		t.Fatal(err)
	}
	return newProdStore(svc, "fake-book", prodKey("T01", "C01", "fake-book")), f
}

func (f *testStateSheets) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(status int, data any) (*http.Response, error) {
		body, e := json.Marshal(data)
		if e != nil {
			return nil, e
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}, nil
	}
	if r.Method == "GET" && r.URL.Path == "/v4/spreadsheets/fake-book" && r.URL.Query().Get("ranges") == "'Bot管理用'!A1:F256" && r.URL.Query().Get("fields") == storeFields {
		f.reads++
		if f.failRead {
			return reply(403, map[string]string{"error": "private"})
		}
		return reply(200, f.doc)
	}
	if r.Method != "POST" || r.URL.Path != "/v4/spreadsheets/fake-book:batchUpdate" {
		return nil, fmt.Errorf("unexpected API request")
	}
	var req sheets.BatchUpdateSpreadsheetRequest
	if e := json.NewDecoder(r.Body).Decode(&req); e != nil {
		return nil, e
	}
	f.writes++
	if f.writes >= f.quotaAt && f.rejections > 0 {
		f.rejections--
		return reply(http.StatusTooManyRequests, map[string]any{"error": map[string]any{"code": 429, "message": "private"}})
	}
	// Apply to a private copy so invalid requests have no effects.
	raw, _ := json.Marshal(f.doc)
	var doc sheets.Spreadsheet
	if e := json.Unmarshal(raw, &doc); e != nil {
		return nil, e
	}
	for _, q := range req.Requests {
		switch {
		case q.AddNamedRange != nil:
			n := q.AddNamedRange.NamedRange
			for _, old := range doc.NamedRanges {
				if old.Name == n.Name || old.NamedRangeId == n.NamedRangeId {
					return reply(400, "duplicate guard")
				}
			}
			doc.NamedRanges = append(doc.NamedRanges, n)
		case q.DeleteNamedRange != nil:
			found := false
			for i, n := range doc.NamedRanges {
				if n.NamedRangeId == q.DeleteNamedRange.NamedRangeId {
					doc.NamedRanges = append(doc.NamedRanges[:i], doc.NamedRanges[i+1:]...)
					found = true
					break
				}
			}
			if !found {
				return reply(400, "stale guard")
			}
		case q.UpdateCells != nil:
			a := q.UpdateCells
			g := a.Range
			if g.SheetId != 72 || a.Fields != "userEnteredValue" ||
				!((g.StartRowIndex == 0 && g.EndRowIndex == 1 && g.StartColumnIndex == 1 && g.EndColumnIndex == 6) ||
					(g.StartRowIndex == 1 && g.EndRowIndex == 256 && g.StartColumnIndex == 0 && g.EndColumnIndex == 1)) {
				return reply(400, "wrong range")
			}
			rows := doc.Sheets[0].Data[0].RowData
			if g.StartRowIndex == 0 {
				rows[0].Values = append(rows[0].Values[:1], a.Rows[0].Values...)
			} else {
				doc.Sheets[0].Data[0].RowData = append(rows[:1], a.Rows...)
			}
		default:
			return reply(400, "unsupported mutation")
		}
	}
	f.doc = doc
	if f.lostAt == f.writes {
		return nil, errors.New("lost response containing private details")
	}
	return reply(200, struct{}{})
}

func TestProdStoreRestartAndRetry(t *testing.T) {
	ctx := t.Context()
	db, srv := setupStateSheets(t)
	f := newProdProcess()
	f.ambiguous()
	run := func(job prodJob) error {
		next := newProdStore(db.svc, db.book, db.key)
		next.now = func() time.Time { return f.now }
		return next.locked(ctx, func(s *prodState, save func() error) error { return f.run.process(ctx, s, job, f.now, save) })
	}
	f.askErr = errors.New("offline")
	if err := run(f.source); !errors.Is(err, f.askErr) {
		t.Fatal(err)
	}
	f.askErr = nil
	if err := run(f.source); err != nil {
		t.Fatal(err)
	}
	if err := run(f.source); err != nil {
		t.Fatal(err)
	}
	if len(f.asks) != 1 || len(f.samples) != 1 || len(f.parents) != 1 {
		t.Fatal("retry repeated extraction, saving, or asking")
	}
	reply := f.source
	reply.TS = "1798848002.001000"
	reply.Thread = f.source.TS
	reply.Text = "青空大学です"
	if err := run(reply); err != nil {
		t.Fatal(err)
	}
	if len(f.choices) != 1 || f.choices[0] != "ST-A" {
		t.Fatal("lost pending review")
	}
	reply.TS = "1798848003.001000"
	reply.Text = "この子は来週も練習参加です"
	f.results = []recruit.RecordResult{{ActivityID: "test-b", Profile: recruit.Profile{ID: "ST-A", Name: "架空 一郎"}}}
	if err := run(reply); err != nil {
		t.Fatal(err)
	}
	if len(f.parents) != 2 || f.parents[1] != "架空 一郎" {
		t.Fatal("lost thread")
	}
	f.now = f.now.AddDate(0, 0, 1) // The first post was exactly at 09:00 JST.
	db.now = func() time.Time { return f.now }
	for i := 0; i < 2; i++ {
		if err := db.locked(ctx, func(s *prodState, save func() error) error { return f.run.daily(ctx, s, f.now, save) }); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.digests) != 1 || f.digests[0].Activities != 2 || f.digests[0].Practice != 1 || f.digests[0].Pending != 0 {
		t.Fatalf("bad summary %#v", f.digests)
	}
	if srv.reads != 7 || len(srv.doc.NamedRanges) != 2 {
		t.Fatal("unexpected API calls or marker leak")
	}
}

func TestProdStoreCASAndLeaseExpiry(t *testing.T) {
	ctx := t.Context()
	db, _ := setupStateSheets(t)
	now := time.Now()
	db.now = func() time.Time { return now }
	initial, err := db.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	initial.state.prepare(now)
	update := func(s *prodState, _ func() error) error { s.Delivered = "winner"; return nil }
	never := func(*prodState, func() error) error { t.Fatal("unexpected access"); return nil }
	if err = db.locked(ctx, func(s *prodState, save func() error) error {
		if e := db.locked(ctx, never); !errors.Is(e, errProdBusy) {
			t.Fatalf("lease: %v", e)
		}
		s.Delivered = "partial"
		if e := save(); e != nil {
			t.Fatal(e)
		}
		// After expiry a second writer takes over. Even a stale client with a
		// slow clock must not be able to overwrite the new generation.
		stale, err := db.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		now = now.Add(6 * time.Minute)
		if err = db.locked(ctx, update); err != nil {
			t.Fatal(err)
		}
		if err = db.write(ctx, stale, 0); !errors.Is(err, errProdStoreWrite) {
			t.Errorf("stale commit: %v", err)
		}
		if err = db.write(ctx, initial, 0); !errors.Is(err, errProdStoreWrite) {
			t.Errorf("stale init: %v", err)
		}
		return nil
	}); !errors.Is(err, errProdBusy) {
		t.Errorf("lease not fenced %v", err)
	}
	snap, err := db.read(ctx)
	if err != nil || snap.state.Delivered != "winner" || snap.until != 0 {
		t.Fatal("lost winning write")
	}
}

func TestProdStoreRateLimitedAfterSlack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		db, srv := setupStateSheets(t)
		srv.quotaAt, srv.rejections = 2, 6
		sent := 0
		err := db.locked(t.Context(), func(s *prodState, save func() error) error {
			sent++
			s.Delivered = "sent"
			return save()
		})
		snap, readErr := db.read(t.Context())
		if err != nil || readErr != nil || sent != 1 || srv.writes != 9 || snap.until != 0 || snap.state.Delivered != "sent" {
			t.Fatalf("retry did not preserve checkpoint: err=%v read=%v sent=%d writes=%d", err, readErr, sent, srv.writes)
		}
	})
}

func TestProdStoreTimeoutAfterCheckpoint(t *testing.T) {
	db, srv := setupStateSheets(t)
	ctx := t.Context()
	now := time.Now()
	db.now = func() time.Time { return now }
	srv.lostAt = 2
	err := db.locked(ctx, func(s *prodState, save func() error) error {
		s.Delivered = "saved"
		err := save()
		s.Delivered = "do not persist"
		return err
	})
	if !errors.Is(err, errProdStoreWrite) || srv.writes != 2 || strings.Contains(err.Error(), "private") {
		t.Fatal("unsafe retry after uncertain save")
	}
	now = now.Add(6 * time.Minute)
	if err := db.locked(ctx, func(s *prodState, _ func() error) error {
		if s.Delivered != "saved" {
			t.Fatal("checkpoint missing after uncertain response")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestProdStoreFailClosed(t *testing.T) {
	for name, mutate := range map[string]func(*testStateSheets){
		"unhidden":    func(f *testStateSheets) { f.doc.Sheets[0].Properties.Hidden = false },
		"unprotected": func(f *testStateSheets) { f.doc.Sheets[0].ProtectedRanges = nil },
		"wrong sheet": func(f *testStateSheets) { f.doc.Sheets[0].Properties.Title = "進捗管理台帳" },
		"missing":     func(f *testStateSheets) { f.doc.Sheets = nil },
		"warning":     func(f *testStateSheets) { f.doc.Sheets[0].ProtectedRanges[0].WarningOnly = true },
		"partially editable": func(f *testStateSheets) {
			f.doc.Sheets[0].ProtectedRanges[0].UnprotectedRanges = []*sheets.GridRange{{SheetId: 72}}
		},
		"reader":         func(f *testStateSheets) { f.doc.Sheets[0].ProtectedRanges[0].RequestingUserCanEdit = false },
		"wrong key":      func(f *testStateSheets) { f.doc.Sheets[0].Data[0].RowData[0].Values[1] = storeRow("wrong").Values[0] },
		"missing marker": func(f *testStateSheets) { f.doc.NamedRanges = f.doc.NamedRanges[:1] },
		"cleared":        func(f *testStateSheets) { f.doc.Sheets[0].Data[0].RowData = []*sheets.RowData{storeRow(storeMagic)} },
		"corrupt":        func(f *testStateSheets) { f.doc.Sheets[0].Data[0].RowData[1] = storeRow("private") },
		"formula": func(f *testStateSheets) {
			x := "=1"
			f.doc.Sheets[0].Data[0].RowData[1].Values[0].UserEnteredValue = &sheets.ExtendedValue{FormulaValue: &x}
		},
		"read denied": func(f *testStateSheets) { f.failRead = true },
	} {
		t.Run(name, func(t *testing.T) {
			db, srv := setupStateSheets(t)
			if err := db.locked(t.Context(), func(*prodState, func() error) error { return nil }); err != nil {
				t.Fatal(err)
			}
			mutate(srv)
			writes := srv.writes
			if err := db.locked(t.Context(), func(*prodState, func() error) error { t.Fatal("started work"); return nil }); err == nil || srv.writes != writes || strings.Contains(err.Error(), "private") {
				t.Fatal("store was not rejected cleanly")
			}
		})
	}
}

func TestProdStoreChunkingAndPruning(t *testing.T) {
	db, srv := setupStateSheets(t)
	now := time.Now()
	db.now = func() time.Time { return now }
	err := db.locked(t.Context(), func(s *prodState, _ func() error) error {
		for i := 0; i < 2000; i++ {
			s.Done[prodKey(fmt.Sprint(i))] = now.Unix()
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	rows := srv.doc.Sheets[0].Data[0].RowData
	if len(rows) < 3 {
		t.Fatal("payload not split")
	}
	for _, r := range rows[1:] {
		if len(*r.Values[0].UserEnteredValue.StringValue) > storeChunk {
			t.Fatal("cell exceeds chunk limit")
		}
	}
	snap, err := db.read(t.Context())
	if err != nil || len(snap.state.Done) != 2000 {
		t.Fatal("bad multi-cell round trip")
	}
	now = now.AddDate(0, 0, 9)
	err = db.locked(t.Context(), func(s *prodState, _ func() error) error {
		if len(s.Done) != 0 {
			t.Fatal("expired rows retained")
		}
		return nil
	})
	if err != nil || len(srv.doc.Sheets[0].Data[0].RowData) != 2 {
		t.Fatal("stale chunks retained")
	}
	if _, err := packState(&prodState{Delivered: strings.Repeat("x", storeJSONLimit+1)}); !errors.Is(err, recruit.ErrInvalid) {
		t.Fatal("oversized state accepted")
	}
}
