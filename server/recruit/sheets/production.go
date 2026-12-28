package sheets

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/triax/hub/server/recruit"
	api "google.golang.org/api/sheets/v4"
)

// Production uses the native v4 ledger as the identity source. B:F may be
// calculated from the two rosters or literal for newly introduced players.
// No roster, computed identity or manually maintained contact is ever updated.
type Production struct {
	svc *api.Service
	id  string
	mu  sync.Mutex
}

func NewProduction(svc *api.Service, id string) *Production {
	return &Production{svc: svc, id: strings.TrimSpace(id)}
}

type grid struct {
	id    int64
	table string
	rows  []*api.RowData
}
type currentBook struct {
	master, history grid
	players         []recruit.Profile
	byID            map[string]int
	unsafeNames     []string
}

// An unreadable name could be anybody. Otherwise protect both an incomplete
// surname and any longer name it might refer to, even if other fields differ.
func (b *currentBook) unsafeIdentity(name string) bool {
	n := compactText(name)
	for _, other := range b.unsafeNames {
		if strings.HasPrefix(other, n) || strings.HasPrefix(n, other) {
			return true
		}
	}
	return false
}

// Count all IDs before indexing: a bad second occurrence must invalidate the
// first as well. Do not expose a partial candidate list or attach a bad row to
// another player just because only one of the remaining names matches.
func (b *currentBook) indexProfiles() {
	count := make(map[string]int)
	for _, row := range b.master.rows[1:] {
		count[compactText(valueAt(row, 0))]++
	}
	for i, row := range b.master.rows[1:] {
		v := readProfile(row)
		broken := false
		for col := 0; col <= 4; col++ {
			c := at(row, col)
			if c.EffectiveValue != nil && c.EffectiveValue.ErrorValue != nil {
				broken = true
			}
		}
		// Blank formula results are normal below the last populated row.
		if v.ID == "" && v.Name == "" && !broken && at(row, 0).UserEnteredValue == nil {
			continue
		}
		category := strings.TrimSpace(v.Category)
		if broken || !idPattern.MatchString(v.ID) || calculated(at(row, 0)) || count[compactText(v.ID)] != 1 ||
			strings.TrimSpace(v.Name) == "" || category == "ID重複" || category == "要照合" {
			b.unsafeNames = append(b.unsafeNames, compactText(v.Name))
			continue
		}
		b.byID[v.ID] = i + 1
		b.players = append(b.players, v)
	}
}

func at(row *api.RowData, i int) *api.CellData {
	if row == nil || i >= len(row.Values) || row.Values[i] == nil {
		return &api.CellData{}
	}
	return row.Values[i]
}
func valueAt(row *api.RowData, i int) string {
	c := at(row, i)
	if c.EffectiveValue != nil && c.EffectiveValue.StringValue != nil {
		return *c.EffectiveValue.StringValue
	}
	if c.UserEnteredValue != nil && c.UserEnteredValue.StringValue != nil {
		return *c.UserEnteredValue.StringValue
	}
	return ""
}
func calculated(c *api.CellData) bool {
	return c.UserEnteredValue != nil && c.UserEnteredValue.FormulaValue != nil
}
func readProfile(row *api.RowData) recruit.Profile {
	return recruit.Profile{ID: valueAt(row, 0), Name: valueAt(row, 1), Category: valueAt(row, 2), Team: valueAt(row, 3), University: valueAt(row, 4), Contact: valueAt(row, 7), Progress: valueAt(row, 8), Owner: valueAt(row, 9), Notes: valueAt(row, 10)}
}
func (b *currentBook) player(id string) recruit.Profile {
	if i, ok := b.byID[id]; ok {
		return readProfile(b.master.rows[i])
	}
	return recruit.Profile{}
}

func readGrid(sheet *api.Sheet, header []string) (grid, error) {
	if sheet == nil || sheet.Properties == nil || len(sheet.Data) != 1 || sheet.Data[0] == nil || len(sheet.Data[0].RowData) == 0 || sheet.Data[0].StartRow != 0 || sheet.Data[0].StartColumn != 0 {
		return grid{}, recruit.ErrInvalid
	}
	g := grid{id: sheet.Properties.SheetId, rows: sheet.Data[0].RowData}
	for i, h := range header {
		if valueAt(g.rows[0], i) != h || calculated(at(g.rows[0], i)) {
			return grid{}, recruit.ErrInvalid
		}
	}
	for _, t := range sheet.Tables {
		if t != nil && t.Range != nil && t.Range.StartRowIndex == 0 && t.Range.StartColumnIndex == 0 && t.Range.EndColumnIndex == int64(len(header)) {
			g.table = t.TableId
		}
	}
	return g, nil
}

const prodFields = "sheets(properties(sheetId,title),tables(tableId,range),data(startRow,startColumn,rowData(values(userEnteredValue,effectiveValue,hyperlink,note,userEnteredFormat(textFormat(link)),textFormatRuns,chipRuns))))"

func (p *Production) snapshot(ctx context.Context, withHistory bool) (*currentBook, error) {
	if p.svc == nil || p.id == "" {
		return nil, recruit.ErrInvalid
	}
	refs := []string{master + "!A1:K"}
	if withHistory {
		refs = append(refs, history+"!A1:I")
	}
	data, err := p.svc.Spreadsheets.Get(p.id).Ranges(refs...).Fields(prodFields).Context(ctx).Do()
	if err != nil {
		return nil, errors.New("台帳を読み込めませんでした")
	}
	b := &currentBook{byID: map[string]int{}}
	for _, sheet := range data.Sheets {
		if sheet == nil || sheet.Properties == nil {
			continue
		}
		switch sheet.Properties.Title {
		case master:
			b.master, err = readGrid(sheet, headers[0])
		case history:
			if withHistory {
				b.history, err = readGrid(sheet, historyHeader)
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if len(b.master.rows) == 0 || withHistory && (len(b.history.rows) == 0 || b.history.id == b.master.id) {
		return nil, recruit.ErrInvalid
	}
	b.indexProfiles()
	return b, nil
}

func (p *Production) List(ctx context.Context) ([]recruit.Profile, error) {
	b, err := p.snapshot(ctx, false)
	if err != nil {
		return nil, err
	}
	// A caller asking for the entire roster must not receive a partial one.
	if len(b.unsafeNames) != 0 {
		return nil, recruit.ErrConflict
	}
	return b.players, nil
}

func (p *Production) write(ctx context.Context, reqs []*api.Request) error {
	if len(reqs) == 0 {
		return nil
	}
	_, err := p.svc.Spreadsheets.BatchUpdate(p.id, &api.BatchUpdateSpreadsheetRequest{Requests: reqs}).Context(ctx).Do()
	if err != nil {
		return errors.New("台帳の更新結果を確認できません。再読込してください")
	}
	return nil
}
func (g grid) append(cells []*api.CellData) *api.Request {
	req := appendRow(g.id, cells...)
	req.AppendCells.Fields = "userEnteredValue,textFormatRuns,note"
	req.AppendCells.TableId = g.table
	return req
}
func (g grid) update(row, col int, c *api.CellData, fields string) *api.Request {
	return &api.Request{UpdateCells: &api.UpdateCellsRequest{
		Start: &api.GridCoordinate{SheetId: g.id, RowIndex: int64(row), ColumnIndex: int64(col), ForceSendFields: []string{"SheetId"}},
		Rows:  []*api.RowData{{Values: []*api.CellData{c}}}, Fields: fields,
	}}
}

// The marker travels with the row on sort. Old pilot rows without markers are
// keyed by the ORIGINAL message link, never the link to its thread parent.
func (g grid) lookup(e evidence) (row int, selected string, err error) {
	for i, r := range g.rows {
		if i == 0 {
			continue
		}
		c := at(r, 8)
		links := cellLinks(c)
		if len(links) == 0 {
			if strings.Contains(c.Note, historyMarker+e.id) {
				return 0, "", recruit.ErrConflict
			}
			continue
		}
		key := reportKey(normalizeURL(links[0]), valueAt(r, 1), valueAt(r, 2), valueAt(r, 4), valueAt(r, 7))
		var chosen string
		for _, line := range strings.Split(c.Note, "\n") {
			if !strings.HasPrefix(line, historyMarker) {
				continue
			}
			fields := strings.Fields(strings.TrimPrefix(line, historyMarker))
			if len(fields) > 0 {
				key = fields[0]
			}
			if len(fields) > 1 {
				chosen = fields[1]
			}
		}
		if key != e.id {
			continue
		}
		if row != 0 || normalizeURL(links[0]) != e.base || e.parent != "" && (len(links) < 2 || normalizeURL(links[1]) != e.parent) {
			return 0, "", recruit.ErrConflict
		}
		row, selected = i, chosen
	}
	return row, selected, nil
}

func productionMatch(b *currentBook, s recruit.Source, a recruit.Report, choose string, e evidence) (recruit.RecordResult, error) {
	result := recruit.RecordResult{ActivityID: e.id}
	if choose == "" && b.unsafeIdentity(a.Name) {
		return result, nil // Preserve the original report in history only.
	}
	hits, unique := candidatesFor(b.players, a)
	if choose != "" {
		for _, h := range hits {
			if h.ID == choose {
				result.Profile = h
				return result, nil
			}
		}
		return recruit.RecordResult{}, recruit.ErrConflict
	}
	if unique {
		result.Profile = hits[0]
		return result, nil
	}
	if len(hits) > 0 {
		result.Candidates = hits
		return result, nil
	}
	// With any quarantined row the master is incomplete. Do not create new
	// identities until the roster has been repaired.
	if len(b.unsafeNames) != 0 || !completeReport(s, a) {
		return result, nil
	}
	for _, h := range b.players {
		if sameName(h.Name, a.Name) {
			return result, nil
		}
	}
	result.Profile = recruit.Profile{ID: e.playerID(), Name: a.Name, Team: a.Team, University: a.University}
	if _, exists := b.byID[result.Profile.ID]; exists {
		return recruit.RecordResult{}, recruit.ErrConflict
	}
	result.Added = true
	return result, nil
}

func updateMarker(old string, e evidence, id string) string {
	var out []string
	for _, line := range strings.Split(old, "\n") {
		if line != "" && !strings.HasPrefix(line, historyMarker) {
			out = append(out, line)
		}
	}
	return strings.Join(append(out, strings.TrimSpace(historyMarker+e.id+" "+id)), "\n")
}

func (e evidence) playerID() string { return "RC-" + e.id[:16] }

func planEntry(b *currentBook, s recruit.Source, a recruit.Report, chooseID string, e evidence, ambiguousFullName bool) (recruit.RecordResult, []*api.Request, error) {
	var none recruit.RecordResult
	row, selected, err := b.history.lookup(e)
	if err != nil {
		return none, nil, err
	}
	if chooseID != "" && (row == 0 || b.unsafeIdentity(a.Name)) {
		return none, nil, recruit.ErrConflict
	}
	if selected != "" {
		v := b.player(selected)
		// A previously selected ID is not evidence for a different player if
		// someone has changed the row in the meantime.
		resolved, checkErr := productionMatch(b, s, a, selected, e)
		if checkErr != nil || resolved.Profile.ID != selected || v.ID == "" || chooseID != "" && selected != chooseID {
			return none, nil, recruit.ErrConflict
		}
		return recruit.RecordResult{Profile: v, ActivityID: e.id, Added: v.ID == e.playerID()}, nil, nil
	}
	result, err := productionMatch(b, s, a, chooseID, e)
	if err != nil {
		return none, nil, err
	}
	if result.Added && ambiguousFullName {
		// Two roster entries with the same name but different identifying
		// details must not be collapsed into an invented master profile.
		result = recruit.RecordResult{ActivityID: e.id}
	}
	profile := result.Profile
	var reqs []*api.Request
	if row == 0 {
		reqs = append(reqs, b.history.append(e.historyCells(a, s.User, profile.ID)))
	} else if profile.ID != "" {
		old := b.history.rows[row]
		if compactText(valueAt(old, 1)) != compactText(a.Name) || calculated(at(old, 1)) || calculated(at(old, 8)) {
			return none, nil, recruit.ErrConflict
		}
		if chooseID != "" && valueAt(old, 1) != profile.Name {
			reqs = append(reqs, b.history.update(row, 1, textCell(profile.Name), "userEnteredValue"))
		}
		reqs = append(reqs, b.history.update(row, 8, &api.CellData{Note: updateMarker(at(old, 8).Note, e, profile.ID)}, "note"))
	}

	if profile.ID != "" {
		i := b.byID[profile.ID]
		cellK := &api.CellData{}
		if !result.Added {
			cellK = at(b.master.rows[i], 10)
		}
		if !hasOriginalNote(profile.Notes, e.base) {
			notes, err := e.notes(cellK, profile.Notes, s, a)
			if err != nil {
				return none, nil, err
			}
			if result.Added {
				reqs = append(reqs, b.master.append([]*api.CellData{textCell(profile.ID), textCell(profile.Name), textCell(""), textCell(profile.Team), textCell(profile.University), textCell(a.Position), textCell(""), textCell(""), textCell(""), textCell(""), notes}))
			} else {
				reqs = append(reqs, b.master.update(i, 10, notes, "userEnteredValue,textFormatRuns"))
			}
		}
	}

	return result, reqs, nil
}

// A plan contains only changes to specific cells and appends. Running the plan
// again immediately before the write detects moved rows or intervening edits.
type productionPlan struct {
	results  []recruit.RecordResult
	requests []*api.Request
}

func planReports(b *currentBook, s recruit.Source, reports []recruit.Report, links []evidence, chooseID string) (productionPlan, error) {
	var plan productionPlan
	first := make(map[string]int)
	chosen := make(map[string]int)
	uniqueName := make(map[string]string)
	for i, a := range reports {
		key := compactText(a.Name)
		if id, ok := uniqueName[key]; ok && id != links[i].id {
			uniqueName[key] = ""
		} else if !ok {
			uniqueName[key] = links[i].id
		}
	}
	// Sheets table appends can move rows. Perform all positional updates
	// first and then append each table's rows together, in source order.
	var appends []*api.Request
	for i, a := range reports {
		e := links[i]
		if prev, ok := first[e.id]; ok {
			plan.results = append(plan.results, plan.results[prev])
			continue
		}
		first[e.id] = i
		result, requests, err := planEntry(b, s, a, chooseID, e, uniqueName[compactText(a.Name)] == "")
		if err != nil {
			return productionPlan{}, err
		}
		if id := result.Profile.ID; id != "" {
			if prev, ok := chosen[id]; ok {
				plan.results = append(plan.results, plan.results[prev])
				continue
			}
			chosen[id] = i
		}
		plan.results = append(plan.results, result)
		for _, r := range requests {
			if r.AppendCells == nil {
				plan.requests = append(plan.requests, r)
				continue
			}
			merged := false
			for _, target := range appends {
				if target.AppendCells.SheetId == r.AppendCells.SheetId && target.AppendCells.TableId == r.AppendCells.TableId {
					target.AppendCells.Rows = append(target.AppendCells.Rows, r.AppendCells.Rows...)
					merged = true
					break
				}
			}
			if !merged {
				appends = append(appends, r)
			}
		}
	}
	plan.requests = append(plan.requests, appends...)
	return plan, nil
}

func (p *Production) Save(ctx context.Context, s recruit.Source, a recruit.Report, chooseID string) (recruit.RecordResult, error) {
	results, err := p.save(ctx, s, []recruit.Report{a}, chooseID)
	if err != nil {
		return recruit.RecordResult{}, err
	}
	return results[0], nil
}

// SaveBatch keeps input order, including duplicate mentions. It reads at most
// three snapshots per Slack post and sends at most one atomic mutation, even
// for a roster of many players. On replay Added records whether THIS source
// originally created the player, so a retried digest does not lose the count.
func (p *Production) SaveBatch(ctx context.Context, s recruit.Source, reports []recruit.Report) ([]recruit.RecordResult, error) {
	return p.save(ctx, s, reports, "")
}

// Calls are serialized here per instance; workers must serialize writes across
// instances too. Sheets cannot conditionally reject edits in the final HTTP gap.
func (p *Production) save(ctx context.Context, s recruit.Source, input []recruit.Report, choice string) ([]recruit.RecordResult, error) {
	if len(input) == 0 {
		return []recruit.RecordResult{}, nil
	}
	reports := append([]recruit.Report(nil), input...)
	links := make([]evidence, len(reports))
	for i, a := range reports {
		if strings.TrimSpace(a.Name) == "" {
			a.Name = unknownPlayer
			reports[i] = a
		}
		e, err := linksFor(s, a)
		if err != nil {
			return nil, err
		}
		links[i] = e
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	load := func() (productionPlan, error) {
		b, err := p.snapshot(ctx, true)
		if err != nil {
			return productionPlan{}, err
		}
		return planReports(b, s, reports, links, choice)
	}
	plan, err := load()
	if err != nil {
		return nil, err
	}
	if len(plan.requests) == 0 {
		return plan.results, nil
	}
	fresh, err := load()
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(fresh, plan) {
		return nil, recruit.ErrConflict
	}
	if err = p.write(ctx, plan.requests); err != nil {
		return nil, err
	}
	after, err := p.snapshot(ctx, true)
	if err != nil {
		return nil, err
	}
	for i, result := range plan.results {
		e := links[i]
		e.id = result.ActivityID
		r, chosen, err := after.history.lookup(e)
		profile := result.Profile
		if err != nil || r == 0 || chosen != profile.ID {
			return nil, fmt.Errorf("履歴の保存を確認できません: %w", recruit.ErrConflict)
		}
		if profile.ID != "" {
			current := after.player(profile.ID)
			if current.Name != profile.Name || !hasOriginalNote(current.Notes, e.base) {
				return nil, recruit.ErrConflict
			}
			plan.results[i].Profile = current
		}
	}
	return plan.results, nil
}

// ApproveJoin is invoked by the caller only for definitive join evidence.
// It has no path for changing the owner or any other progress status.
func (p *Production) ApproveJoin(ctx context.Context, before recruit.Profile) error {
	if !idPattern.MatchString(before.ID) || before.Name == "" {
		return recruit.ErrInvalid
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	b, err := p.snapshot(ctx, false)
	if err != nil {
		return err
	}
	current := b.player(before.ID)
	if b.unsafeIdentity(before.Name) || current.ID == "" || current.Name != before.Name || current.Team != before.Team || current.University != before.University || current.Category != before.Category {
		return recruit.ErrConflict
	}
	if current.Progress == "入部済み" {
		return nil
	}
	i := b.byID[before.ID]
	status := at(b.master.rows[i], 8)
	if current.Progress != before.Progress || current.Owner != before.Owner || status.UserEnteredValue != nil && status.UserEnteredValue.StringValue == nil {
		return recruit.ErrConflict
	}
	if err = p.write(ctx, []*api.Request{b.master.update(i, 8, textCell("入部済み"), "userEnteredValue")}); err != nil {
		return err
	}
	after, err := p.snapshot(ctx, false)
	if err != nil {
		return err
	}
	v := after.player(before.ID)
	if v.Name != current.Name || v.Owner != current.Owner || v.Progress != "入部済み" || v.Team != current.Team || v.University != current.University || v.Category != current.Category {
		return recruit.ErrConflict
	}
	return nil
}
