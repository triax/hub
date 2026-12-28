package slackbot

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/triax/hub/server/recruit"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/sheets/v4"
)

// The worker owns only B1:F1 and A2:A256 on this pre-provisioned sheet.
// A1 is a literal, never a formula. Hidden/protected sheets are not secrets:
// the encoded state uses compression and a corruption check, not encryption.
const (
	storeTitle        = "Bot管理用"
	storeMagic        = "TRIAX_RECRUIT_STATE_V1"
	storeInitName     = "TRIAX_RECRUIT_INIT"
	storeInitID       = "TriaxRecruitInitV1"
	storeVersionName  = "TRIAX_RECRUIT_VERSION"
	storeChunk        = 32000
	storeEncodedLimit = 1500000 // stay under Sheets' recommended 2 MB per request
	storeJSONLimit    = 4 << 20
	storeRows         = 256
	storeColumns      = 6
	storeLease        = 5 * time.Minute // longer than the worker request deadline
	storeFields       = "namedRanges(namedRangeId,name,range),sheets(properties(sheetId,title,hidden,gridProperties(rowCount,columnCount)),protectedRanges(range,warningOnly,unprotectedRanges,requestingUserCanEdit,editors(domainUsersCanEdit)),data(startRow,startColumn,rowData(values(userEnteredValue))))"
)

var (
	errProdBusy       = errors.New("recruit coordinator busy")
	errProdStoreRead  = errors.New("cannot read recruit coordinator")
	errProdStoreWrite = errors.New("cannot commit recruit coordinator")
)

type prodStore struct {
	svc       *sheets.Service
	book, key string
	now       func() time.Time
}

func newProdStore(svc *sheets.Service, spreadsheetID, key string) *prodStore {
	return &prodStore{svc: svc, book: spreadsheetID, key: key, now: time.Now}
}

type storeSnapshot struct {
	sheet   int64
	version string
	until   int64
	state   prodState
}

func packState(state *prodState) (string, error) {
	raw, err := json.Marshal(state)
	if err != nil || len(raw) > storeJSONLimit {
		return "", recruit.ErrInvalid
	}
	var b bytes.Buffer
	zip := gzip.NewWriter(&b)
	if _, err = zip.Write(raw); err != nil {
		return "", recruit.ErrInvalid
	}
	if zip.Close() != nil || base64.RawStdEncoding.EncodedLen(b.Len()) > storeEncodedLimit {
		return "", recruit.ErrInvalid
	}
	return base64.RawStdEncoding.EncodeToString(b.Bytes()), nil
}

func unpackState(payload string, state *prodState) error {
	if len(payload) == 0 || len(payload) > storeEncodedLimit {
		return recruit.ErrInvalid
	}
	raw, err := base64.RawStdEncoding.Strict().DecodeString(payload)
	if err != nil {
		return recruit.ErrInvalid
	}
	zip, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return recruit.ErrInvalid
	}
	msg, err := io.ReadAll(io.LimitReader(zip, storeJSONLimit+1))
	if zip.Close() != nil || err != nil || len(msg) > storeJSONLimit || json.Unmarshal(msg, state) != nil ||
		state.Done == nil || state.Threads == nil || state.Pending == nil || state.Counts == nil {
		return recruit.ErrInvalid
	}
	return nil
}

func protectedStoreTab(tab *sheets.Sheet) bool {
	if tab == nil || tab.Properties == nil || !tab.Properties.Hidden || tab.Properties.Title != storeTitle {
		return false
	}
	props := tab.Properties.GridProperties
	if props == nil || props.RowCount != storeRows || props.ColumnCount != storeColumns {
		return false
	}
	for _, p := range tab.ProtectedRanges {
		if p == nil || p.WarningOnly || !p.RequestingUserCanEdit || len(p.UnprotectedRanges) != 0 ||
			(p.Editors != nil && p.Editors.DomainUsersCanEdit) {
			continue
		}
		r := p.Range
		if r != nil && r.SheetId == tab.Properties.SheetId && r.StartColumnIndex == 0 && r.StartRowIndex == 0 &&
			(r.EndColumnIndex == 0 || r.EndColumnIndex == storeColumns) && (r.EndRowIndex == 0 || r.EndRowIndex == storeRows) {
			return true
		}
	}
	return false
}

// A fixed initialization marker blocks a stale first-write request even after
// the active version has already rotated. The other range always points at C1.
func validStoreMarkers(ranges []*sheets.NamedRange, sheet int64, version string) bool {
	seen := map[string]bool{}
	for _, n := range ranges {
		if n == nil {
			return false
		}
		col := int64(0)
		switch n.Name {
		case storeInitName:
			if n.NamedRangeId != storeInitID {
				return false
			}
		case storeVersionName:
			col = 2
			if !strings.HasPrefix(n.NamedRangeId, "v") || n.NamedRangeId != version {
				return false
			}
		default:
			if n.NamedRangeId == storeInitID || version != "" && n.NamedRangeId == version {
				return false
			}
			continue
		}
		r := n.Range
		if seen[n.Name] || r == nil || r.SheetId != sheet || r.StartRowIndex != 0 || r.EndRowIndex != 1 || r.StartColumnIndex != col || r.EndColumnIndex != col+1 {
			return false
		}
		seen[n.Name] = true
	}
	if version == "" {
		return len(seen) == 0
	}
	return len(seen) == 2
}

func (db *prodStore) read(ctx context.Context) (*storeSnapshot, error) {
	if db.svc == nil || db.book == "" || db.key == "" {
		return nil, recruit.ErrInvalid
	}
	book, err := db.svc.Spreadsheets.Get(db.book).Ranges("'" + storeTitle + "'!A1:F256").Fields(storeFields).Context(ctx).Do()
	if err != nil {
		return nil, errProdStoreRead
	}
	if len(book.Sheets) != 1 || !protectedStoreTab(book.Sheets[0]) {
		return nil, recruit.ErrInvalid
	}
	tab := book.Sheets[0]
	if len(tab.Data) != 1 || tab.Data[0] == nil || tab.Data[0].StartRow != 0 || tab.Data[0].StartColumn != 0 || len(tab.Data[0].RowData) > storeRows {
		return nil, recruit.ErrInvalid
	}
	var cells [storeRows][storeColumns]string
	for y, row := range tab.Data[0].RowData {
		if row == nil {
			continue
		}
		if len(row.Values) > storeColumns {
			return nil, recruit.ErrInvalid
		}
		for x, c := range row.Values {
			if c == nil || c.UserEnteredValue == nil {
				continue
			}
			v := c.UserEnteredValue
			if v.StringValue == nil || v.FormulaValue != nil || *v.StringValue == "" || len(*v.StringValue) > storeChunk || (y > 0 && x != 0) {
				return nil, recruit.ErrInvalid
			}
			cells[y][x] = *v.StringValue
		}
	}
	h := cells[0]
	snap := &storeSnapshot{sheet: tab.Properties.SheetId, version: h[2]}
	if h[0] != storeMagic || !validStoreMarkers(book.NamedRanges, snap.sheet, snap.version) {
		return nil, recruit.ErrInvalid
	}
	if snap.version == "" {
		// Only exactly the empty, provisioned sheet is a valid first run.
		if h != [storeColumns]string{storeMagic} {
			return nil, recruit.ErrInvalid
		}
		for _, row := range cells[1:] {
			if row[0] != "" {
				return nil, recruit.ErrInvalid
			}
		}
		return snap, nil
	}
	snap.until, err = strconv.ParseInt(h[3], 10, 64)
	if h[1] != db.key || err != nil || snap.until < 0 {
		return nil, recruit.ErrInvalid
	}
	count, err := strconv.Atoi(h[4])
	if err != nil || count < 1 || count > (storeEncodedLimit+storeChunk-1)/storeChunk {
		return nil, recruit.ErrInvalid
	}
	var data strings.Builder
	for i := 1; i < storeRows; i++ {
		if (i <= count) != (cells[i][0] != "") {
			return nil, recruit.ErrInvalid
		}
		data.WriteString(cells[i][0])
	}
	if prodKey(h[1], h[2], h[3], h[4], data.String()) != h[5] || unpackState(data.String(), &snap.state) != nil {
		return nil, recruit.ErrInvalid
	}
	return snap, nil
}

func storeRow(values ...string) *sheets.RowData {
	row := &sheets.RowData{}
	for _, v := range values {
		row.Values = append(row.Values, &sheets.CellData{UserEnteredValue: &sheets.ExtendedValue{StringValue: &v}})
	}
	return row
}

func storeMarker(sheet, col int64, name, id string) *sheets.Request {
	r := &sheets.GridRange{SheetId: sheet, StartColumnIndex: col, EndColumnIndex: col + 1, EndRowIndex: 1, ForceSendFields: []string{"SheetId"}}
	return &sheets.Request{AddNamedRange: &sheets.AddNamedRangeRequest{NamedRange: &sheets.NamedRange{Name: name, NamedRangeId: id, Range: r}}}
}

// Every mutation consumes the previous range ID, including checkpoints and
// release. All operations in spreadsheets.batchUpdate are validated together.
// A stale writer cannot delete the new owner's version by name or clear its data.
func (db *prodStore) write(ctx context.Context, snap *storeSnapshot, until int64) error {
	payload, err := packState(&snap.state)
	if err != nil {
		return err
	}
	next := "v" + strings.ReplaceAll(uuid.NewString(), "-", "")
	exp := strconv.FormatInt(until, 10)
	count := strconv.Itoa((len(payload) + storeChunk - 1) / storeChunk)
	head := storeRow(db.key, next, exp, count, prodKey(db.key, next, exp, count, payload))
	var rows []*sheets.RowData
	for len(payload) > 0 {
		n := min(len(payload), storeChunk)
		rows = append(rows, storeRow(payload[:n]))
		payload = payload[n:]
	}
	var guard *sheets.Request
	if snap.version == "" {
		guard = storeMarker(snap.sheet, 0, storeInitName, storeInitID)
	} else {
		guard = &sheets.Request{DeleteNamedRange: &sheets.DeleteNamedRangeRequest{NamedRangeId: snap.version}}
	}
	update := func(r *sheets.GridRange, rows ...*sheets.RowData) *sheets.Request {
		r.SheetId = snap.sheet
		r.ForceSendFields = []string{"SheetId"}
		return &sheets.Request{UpdateCells: &sheets.UpdateCellsRequest{Range: r, Rows: rows, Fields: "userEnteredValue"}}
	}
	req := &sheets.BatchUpdateSpreadsheetRequest{Requests: []*sheets.Request{
		guard, storeMarker(snap.sheet, 2, storeVersionName, next),
		update(&sheets.GridRange{StartColumnIndex: 1, EndColumnIndex: storeColumns, EndRowIndex: 1}, head),
		// A bounded range clears spare chunks when expired data shrinks.
		update(&sheets.GridRange{StartRowIndex: 1, EndRowIndex: storeRows, EndColumnIndex: 1}, rows...),
	}}
	// A quota rejection did not apply the batch. Keep the in-memory Slack
	// result and retry just this checkpoint, never the external side effect.
	// On unknown delivery, timeout or conflict, only a fresh read is safe.
	for attempt := 0; ; attempt++ {
		if _, err = db.svc.Spreadsheets.BatchUpdate(db.book, req).Context(ctx).Do(); err == nil {
			break
		}
		var apiErr *googleapi.Error
		if !errors.As(err, &apiErr) || apiErr.Code != http.StatusTooManyRequests || attempt >= 6 {
			return errProdStoreWrite
		}
		select {
		case <-ctx.Done():
			return errProdStoreWrite
		case <-time.After(time.Second << attempt):
		}
		if db.now().Unix() >= max(snap.until, until) {
			return errProdBusy
		}
	}
	snap.version = next
	snap.until = until
	return nil
}

func (db *prodStore) locked(ctx context.Context, fn func(*prodState, func() error) error) error {
	snap, err := db.read(ctx)
	if err != nil {
		return err
	}
	now := db.now()
	if now.Unix() < snap.until {
		return errProdBusy
	}
	snap.state.prepare(now)
	if err = db.write(ctx, snap, now.Add(storeLease).Unix()); err != nil {
		return err
	}
	var failed error
	commit := func(until int64) error {
		if failed != nil {
			return failed
		}
		if db.now().Unix() >= snap.until {
			return errProdBusy
		}
		failed = db.write(ctx, snap, until)
		return failed
	}
	err = fn(&snap.state, func() error { return commit(snap.until) })
	if saveErr := commit(0); saveErr != nil {
		return saveErr
	}
	return err
}
