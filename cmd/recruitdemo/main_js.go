//go:build js && wasm

// The browser demo links the same Go decision engine as Hub. No network adapters.
package main

import (
	"context"
	"encoding/json"
	"github.com/triax/hub/server/recruit"
	"strings"
	"syscall/js"
)

type fixture []recruit.Fact

func (f fixture) ExtractRecruit(context.Context, recruit.Source) ([]recruit.Fact, error) {
	return f, nil
}

type view struct {
	Scenario string            `json:"scenario"`
	Post     string            `json:"post"`
	Channel  string            `json:"channel"`
	History  []string          `json:"history"`
	Players  []recruit.Player  `json:"players"`
	Requests []recruit.Request `json:"requests"`
	Error    string            `json:"error"`
}
type session struct {
	view
	engine *recruit.Engine
	ledger *recruit.Memory
}
type input struct{ Action, ID, Scenario, Value string }

const lead = "リクルート責任者"

func (d *session) start(ctx context.Context, id string) (recruit.Result, error) {
	source := recruit.Source{Team: "TDEMO", Channel: "CDEMO", TS: "1798765200.000001", User: "UDEMO", URL: "https://demo.slack.com/archives/CDEMO/p1798765200000001"}
	d.view = view{Scenario: id, Channel: "recruit"}
	p := recruit.Player{ID: "R-001", Name: "鈴木 陸", Category: "学生", University: "青葉大学", Progress: "返信待ち", Owner: "田中"}
	players := []recruit.Player{p}
	f := recruit.Fact{Name: "鈴木", University: "青葉大", Progress: "練習参加予定", Owner: "山田", Current: true, Contact: "LINE"}
	source.Text = "青葉大の鈴木さんからLINEで返信があり、1月17日の練習参加が決まりました。今後の主担当は田中さんから山田さんに交代です。"
	switch id {
	case "both":
	case "same":
		players[0].Contact = "LINE"
		players[0].Progress = f.Progress
		players[0].Owner = f.Owner
	case "ambiguous":
		other := recruit.Player{ID: "R-002", Name: "鈴木 翼", Category: "学生", University: "港大学", Owner: "山田", Progress: "要返信"}
		players = append(players, other)
		f.University = ""
		f.Owner = ""
		source.Text = "鈴木さんからLINEで返事がきて、1月17日の練習に参加することが決まりました。"
	case "new":
		f = recruit.Fact{Name: "高橋 航", FullName: true, University: "桜丘大学", Category: "学生", New: true, Contact: "インスタ公式", Current: true, Progress: "要返信", Owner: "田中"}
		source.Text = "未登録の学生、桜丘大学の高橋 航さんからインスタ公式に練習見学の質問が来ました。要返信です。主担当は田中さんでお願いします。"
	case "thread":
		source.ThreadTS = "1798765100.000001"
		source.Parent = "青葉大の鈴木さん、今日の練習には来られましたか？"
		source.Text = "はい、本日の練習に参加しました。"
		source.URL += "?thread_ts=" + source.ThreadTS + "&cid=CDEMO"
		f = recruit.Fact{Name: "鈴木", University: "青葉大", Progress: "練習参加済み"}
		d.Channel = "recruit_talk"
	case "unrelated":
		source.Text = "部室に忘れ物がありました。次の練習に持っていきます。"
	default:
		return recruit.Result{}, recruit.ErrInvalid
	}
	f.Quote = source.Text
	facts := fixture{f}
	if id == "unrelated" {
		facts = nil
	}
	d.Post = source.Text
	if source.Parent != "" {
		d.Post = "親投稿　" + source.Parent + "\n返信　" + source.Text
	}
	d.ledger = recruit.NewMemory(players...)
	d.engine = recruit.NewEngine(d.ledger, facts, lead, map[string]string{"田中": "主担当・田中", "山田": "主担当・山田"})
	return d.engine.Receive(ctx, source)
}
func (d *session) act(ctx context.Context, in input) (recruit.Result, error) {
	if in.Action == "reset" {
		return d.start(ctx, in.Scenario)
	}
	if d.engine == nil {
		return recruit.Result{}, recruit.ErrInvalid
	}
	q, exists := d.engine.Pending(in.ID)
	if !exists {
		return recruit.Result{}, recruit.ErrExpired
	}
	if in.Action == "manual" {
		var after string
		switch q.Field {
		case recruit.Progress:
			after = "入部済み"
		case recruit.Owner:
			after = "中村"
		default:
			return recruit.Result{}, recruit.ErrInvalid
		}
		if err := d.ledger.Change(ctx, q.Player.ID, q.Field, q.Before, after); err != nil {
			return recruit.Result{}, err
		}
		return recruit.Result{History: []string{"担当者が台帳に「" + after + "」と直接入力しました。承認を押すと、最新の値を再確認します"}}, nil
	}
	if in.Action == "decide" {
		return d.engine.Decide(ctx, in.ID, q.Actor, in.Value)
	}
	return recruit.Result{}, recruit.ErrInvalid
}
func (d *session) call(this js.Value, args []js.Value) any {
	var in input
	if len(args) != 1 || json.Unmarshal([]byte(args[0].String()), &in) != nil {
		return "{}"
	}
	ctx := context.Background()
	r, err := d.act(ctx, in)
	d.Error = ""
	if err != nil {
		d.Error = err.Error()
	}
	d.History = append(d.History, r.History...)
	all := append(d.Requests, r.Requests...)
	d.Requests = nil
	for _, q := range all {
		if _, ok := d.engine.Pending(q.ID); ok {
			d.Requests = append(d.Requests, q)
		}
	}
	if d.ledger != nil {
		d.Players, _ = d.ledger.List(ctx)
	}
	for i := range d.Players {
		notes := strings.ReplaceAll(d.Players[i].Notes, "Slack CDEMO / UDEMO", "Slack #"+d.Channel+" / 部員")
		if j := strings.Index(notes, "https://demo.slack.com/"); j >= 0 {
			notes = notes[:j] + "元発言（デモ）"
		}
		d.Players[i].Notes = notes
	}
	b, _ := json.Marshal(d.view)
	return string(b)
}
func main() {
	d := new(session)
	js.Global().Set("triaxRecruit", js.FuncOf(d.call))
	js.Global().Call("dispatchEvent", js.Global().Get("Event").New("recruitReady"))
	select {}
}
