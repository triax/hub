// Package recruit implements the review policy independently of Slack, GPT and Sheets.
package recruit

import (
	"context"
	"errors"
)

type Field string

const (
	Contact      Field = "contact"
	Progress     Field = "progress"
	Owner        Field = "owner"
	Notes        Field = "notes"
	Identity     Field = "identity"
	Registration Field = "registration"
	Clarify      Field = "clarify"
)

var (
	ErrConflict = errors.New("台帳が更新されたため手入力を優先しました")
	ErrInvalid  = errors.New("形式を確認してください")
	ErrDenied   = errors.New("この操作は担当者のみ実行できます")
	ErrExpired  = errors.New("処理済み、または期限切れです")
)

type Player struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Team       string `json:"team"`
	University string `json:"university"`
	Contact    string `json:"contact"`
	Progress   string `json:"progress"`
	Owner      string `json:"owner"`
	Notes      string `json:"notes"`
}
type Ledger interface {
	List(context.Context) ([]Player, error)
	Change(ctx context.Context, id string, field Field, before, after string) error
	Register(context.Context, Player) error
}
type Source struct {
	Team, Channel, TS, ThreadTS, User, Text, URL, Parent, Clarification string
	ChannelName, ClarificationURL                                       string
}
type Fact struct {
	// The invitation adapter populates this only after checking the evidence.
	Invitation Invitation `json:"-"`
	Name       string     `json:"name"`
	University string     `json:"university"`
	Team       string     `json:"team"`
	Category   string     `json:"category"`
	Contact    string     `json:"contact"`
	Progress   string     `json:"progress"`
	Owner      string     `json:"owner"`
	Summary    string     `json:"summary"`
	Quote      string     `json:"quote"`
	Question   string     `json:"question"`
	FullName   bool       `json:"full_name"`
	Current    bool       `json:"current"`
	New        bool       `json:"new"`
}
type Option struct {
	Label string `json:"label"`
	Value string `json:"value"`
}
type Request struct {
	ID      string   `json:"id"`
	Field   Field    `json:"field"`
	Title   string   `json:"title"`
	Before  string   `json:"before"`
	After   string   `json:"after"`
	Actor   string   `json:"actor"`
	Options []Option `json:"options"`
	Player  Player   `json:"-"`
	Source  Source   `json:"-"`
	Fact    Fact     `json:"-"`
}
type Result struct {
	History  []string  `json:"history"`
	Requests []Request `json:"requests"`
}
type Extractor interface {
	ExtractRecruit(context.Context, Source) ([]Fact, error)
}
