package recruitreminder

import (
	"slices"
	"strings"
	"time"
)

const (
	planPractice = "練習参加する"
	planMeal     = "食事をする"
)

// Due は定刻から15分間だけジョブを受け付ける。遅れた分の補完送信は行わない。
// 同じ時間帯の重複実行は、送信側で日付と通知種別ごとに防ぐ。
func Due(now time.Time, kind Kind) bool {
	t := now.In(JST)
	if t.Minute() >= 15 {
		return false
	}
	switch kind {
	case Week:
		return t.Weekday() == time.Monday && t.Hour() == 9
	case Meal:
		return t.Hour() == 12
	case Eve:
		return t.Hour() == 18
	case Follow:
		return t.Hour() == 19
	case Summary:
		return t.Weekday() == time.Monday && t.Hour() == 18
	default:
		return false
	}
}

func planDate(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	y, m, d := t.In(JST).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, JST)
}

// Select は指定日の通知対象を台帳だけから選ぶ。送信時刻の制限は Due で行う。
func Select(now time.Time, kind Kind, people []Person) Plan {
	day := planDate(now)
	p := Plan{Kind: kind, Day: day}
	monday := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
	nextMonday := monday.AddDate(0, 0, 7)
	yesterday, tomorrow := day.AddDate(0, 0, -1), day.AddDate(0, 0, 1)
	statuses := []string{"連絡中（インスタ）", "連絡中（LINE）", "連絡中（メール）", "練習参加済", "入部済"}

	seen := make(map[string]bool)
	for _, c := range people {
		c.Name = strings.TrimSpace(c.Name)
		c.ID = strings.TrimSpace(c.ID)
		if c.Name == "" || seen[c.ID] {
			continue
		}
		// 候補IDが空でも同姓同名の別人をまとめない。IDありなら先頭行を採用する。
		if c.ID != "" {
			seen[c.ID] = true
		}
		c.Status = strings.TrimSpace(c.Status)
		i := slices.Index(statuses, c.Status)
		if i < 0 {
			continue
		}
		p.Counts[i]++
		if c.Status == "入部済" {
			continue
		}
		c.Action = strings.TrimSpace(c.Action)
		c.Date = planDate(c.Date)
		inWeek := c.Action == planPractice && !c.Date.Before(monday) && c.Date.Before(nextMonday)
		if inWeek {
			p.WeekTotal++
		}
		switch {
		case kind == Week && inWeek,
			kind == Meal && c.Action == planMeal && c.Date.Equal(yesterday),
			kind == Eve && c.Action == planPractice && c.Date.Equal(tomorrow),
			kind == Follow && c.Action == planPractice && c.Date.Equal(day):
			p.List = append(p.List, c)
		case kind == Summary:
			p.planGroup(c)
		}
	}
	byDate := func(a, b Person) int { return a.Date.Compare(b.Date) }
	slices.SortStableFunc(p.List, byDate)
	slices.SortStableFunc(p.Groups[0], byDate)
	return p
}

func (p *Plan) planGroup(c Person) {
	switch c.Action {
	case planPractice, planMeal:
		switch {
		case c.Date.IsZero():
			p.Groups[2] = append(p.Groups[2], c)
		case c.Date.Before(p.Day):
			// 昼に食事の確認を送っていても、台帳が未更新なら定例で再確認する。
			p.Groups[0] = append(p.Groups[0], c)
		}
	case "", "次アクション未定":
		if c.Status == "練習参加済" {
			p.Groups[1] = append(p.Groups[1], c)
		} else {
			p.Groups[3] = append(p.Groups[3], c)
		}
	}
}

func (p Plan) Empty() bool {
	if p.Kind == Summary {
		// 個別の確認事項がゼロでも、連絡中・練習参加済がいれば集計を共有する。
		return p.Counts[0]+p.Counts[1]+p.Counts[2]+p.Counts[3] == 0
	}
	return len(p.List) == 0
}
