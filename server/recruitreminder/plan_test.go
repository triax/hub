package recruitreminder

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPlanScheduleJST(t *testing.T) {
	// 年をまたぐ週で UTC の時刻を渡して曜日・日付の取り違えも検出する。
	mon := time.Date(2026, 12, 28, 0, 0, 0, 0, JST)
	for _, tc := range []struct {
		kind   Kind
		hour   int
		weekly bool
	}{
		{Week, 9, true}, {Meal, 12, false}, {Eve, 18, false},
		{Summary, 18, true}, {Follow, 19, false},
	} {
		for d := 0; d < 7; d++ {
			at := mon.AddDate(0, 0, d).Add(time.Duration(tc.hour) * time.Hour).UTC()
			for _, delta := range []time.Duration{-time.Second, 0, 15*time.Minute - time.Second, 15 * time.Minute, time.Hour} {
				want := (!tc.weekly || d == 0) && delta >= 0 && delta < 15*time.Minute
				when := at.Add(delta)
				if Due(when, tc.kind) != want {
					t.Fatalf("%s at %v: want due=%v", tc.kind, when.In(JST), want)
				}
			}
		}
	}
	if Due(mon.Add(18*time.Hour), Kind("other")) {
		t.Fatal("unknown kind enabled")
	}
}

func planIDs(rows []Person) string {
	var result strings.Builder
	for _, r := range rows {
		result.WriteString(r.ID)
	}
	return result.String()
}

func TestPlanSelection(t *testing.T) {
	mon := time.Date(2026, 12, 28, 0, 0, 0, 0, JST)
	date := func(days int) time.Time { return mon.AddDate(0, 0, days) }
	const (
		line     = "連絡中（LINE）"
		mail     = "連絡中（メール）"
		insta    = "連絡中（インスタ）"
		visited  = "練習参加済"
		practice = "練習参加する"
		meal     = "食事をする"
		tbd      = "次アクション未定"
	)
	people := []Person{
		{ID: "B", Name: "日曜", Status: visited, Action: practice, Date: date(6)},
		{ID: "A", Name: "当日", Status: line, Action: practice, Date: mon.UTC()},
		{ID: "C", Name: "前日", Status: insta, Action: meal, Date: date(-1)},
		{ID: "D", Name: "前々日", Status: mail, Action: practice, Date: date(-2)},
		{ID: "E", Name: "次回未定", Status: visited, Action: tbd},
		{ID: "F", Name: "練習日未定", Status: line, Action: practice},
		{ID: "G", Name: "食事日未定", Status: visited, Action: meal},
		{ID: "H", Name: "担当未定", Status: insta, Action: tbd},
		{ID: "I", Name: "来週", Status: line, Action: practice, Date: date(7)},
		{ID: "J", Name: "初回前", Status: "未コンタクト", Action: practice, Date: date(1)},
		{ID: "K", Name: "加入", Status: "入部済", Action: practice, Date: mon},
		{ID: "L", Name: "見送り", Status: "対象外", Action: meal, Date: date(-1)},
		{ID: "M", Name: "翌日", Status: mail, Action: practice, Date: date(1), Owners: []string{"担当甲", "担当乙"}},
		{ID: "N", Name: "翌日食事", Status: visited, Action: meal, Date: date(1), Note: "練習参加する"},
		{ID: "O", Name: "食事当日", Status: visited, Action: meal, Date: mon},
	}
	before := slices.Clone(people)
	for _, tc := range []struct {
		kind Kind
		ids  string
	}{
		{Week, "AMB"}, {Meal, "C"}, {Eve, "M"}, {Follow, "A"},
	} {
		p := Select(mon.UTC(), tc.kind, people)
		if p.Empty() || p.Day != mon || p.Kind != tc.kind || planIDs(p.List) != tc.ids {
			t.Errorf("%s: got %q, want %q", tc.kind, planIDs(p.List), tc.ids)
		}
		if tc.kind == Eve && !p.Empty() && !slices.Equal(p.List[0].Owners, []string{"担当甲", "担当乙"}) {
			t.Error("co-owners lost")
		}
	}
	report := Select(mon.Add(18*time.Hour), Summary, people)
	if report.Empty() || len(report.List) != 0 || report.Counts != [5]int{2, 3, 2, 5, 1} || report.WeekTotal != 3 {
		t.Fatalf("bad report totals: %+v", report)
	}
	for i, want := range []string{"DC", "E", "FG", "H"} {
		if got := planIDs(report.Groups[i]); got != want {
			t.Errorf("group %d: got %q, want %q", i, got, want)
		}
	}
	if !reflect.DeepEqual(before, people) {
		t.Fatal("input mutated")
	}
	// 同じ古い行は次の定例には再掲するが、通常の食事通知を毎日は繰り返さない。
	if !Select(date(1), Meal, people[2:3]).Empty() || planIDs(Select(date(7), Summary, people[2:3]).Groups[0]) != "C" {
		t.Error("unexpected overdue reminder cadence")
	}
}

func TestPlanEmptyMissingAndDuplicate(t *testing.T) {
	mon := time.Date(2027, 1, 4, 9, 0, 0, 0, JST)
	disabled := []Person{
		{Name: "　", Status: "連絡中（LINE）"},
		{Name: "除外", Status: "対象外"},
		{Name: "入部", Status: "入部済"},
		{Name: "未接触", Status: "未コンタクト"},
		{Name: "不明", Status: ""},
	}
	for _, k := range []Kind{Week, Eve, Follow, Meal, Summary, "other"} {
		if !Select(mon, k, nil).Empty() || !Select(mon, k, disabled).Empty() {
			t.Errorf("unexpected notification for %s", k)
		}
	}
	p := Person{ID: "ID-1", Name: "同名", Status: "練習参加済", Action: "練習参加する", Date: mon}
	for _, id := range []string{"ID-1", " ID-1 ", "ID-2", "", ""} {
		r := p
		r.ID = id
		disabled = append(disabled, r)
	}
	if count := len(Select(mon, Follow, disabled).List); count != 4 {
		t.Errorf("unique attendees: %d", count)
	}
	plan := Select(mon, Summary, disabled)
	if plan.Empty() || plan.Counts[3] != 4 || plan.WeekTotal != 4 {
		t.Error("active ledger still needs a summary even with zero follow-ups")
	}
	if !Select(mon, Eve, disabled).Empty() {
		t.Error("today is not tomorrow")
	}
	blank := Select(mon, Summary, []Person{
		{Name: "参加後", Status: " 練習参加済　", Action: " ", Date: mon.AddDate(0, 0, -1)},
		{Name: "連絡中", Status: "連絡中（メール）"},
	})
	if len(blank.Groups[1]) != 1 || len(blank.Groups[3]) != 1 || len(blank.Groups[0])+len(blank.Groups[2]) != 0 {
		t.Error("blank actions must not create dated or undated activity reminders")
	}
}
