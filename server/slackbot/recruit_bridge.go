package slackbot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/triax/hub/server/recruit"
)

// この版は単一プロセスの試験用。投稿TSと申請IDの対応も、承認待ちデータと同じくメモリに置く。
type RecruitBridge struct {
	engine               *recruit.Engine
	client               *slack.Client
	team, review, secret string
	channels             map[string]bool
	posted               sync.Map // review message timestamp -> request ID
}

const recruitActionPrefix = "recruit:"

var recruitUserID = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

func NewRecruitBridge(engine *recruit.Engine, client *slack.Client, team, review, signingSecret string, channels []string) (*RecruitBridge, error) {
	if engine == nil || client == nil || strings.TrimSpace(signingSecret) == "" || team == "" || len(channels) == 0 || len(channels) > 4 {
		return nil, recruit.ErrInvalid
	}
	b := &RecruitBridge{engine: engine, client: client, team: team, review: review, secret: signingSecret, channels: map[string]bool{}}
	for _, ch := range channels {
		if ch == "" || (ch[0] != 'C' && ch[0] != 'G') || b.channels[ch] {
			return nil, recruit.ErrInvalid
		}
		b.channels[ch] = true
	}
	if !b.channels[review] {
		return nil, recruit.ErrInvalid
	}
	return b, nil
}

// Slack SDK で時刻と署名を検証する。既存ハンドラにも同一の本文を渡す。
func (b *RecruitBridge) verify(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	v, err := slack.NewSecretsVerifier(r.Header, b.secret)
	if err != nil {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if err != nil || len(raw) > 1<<20 {
		return false
	}
	_, err = v.Write(raw)
	return err == nil && v.Ensure() == nil
}

func (b *RecruitBridge) start(run func(context.Context) error) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		defer func() {
			if recover() != nil {
				log.Print("[recruit] 処理を中断しました")
			}
		}()
		// 生のエラーには本文、リクエストURLや権限情報が含まれうる。
		err := run(ctx)
		switch {
		case errors.Is(err, recruit.ErrDenied):
			log.Print("[recruit] 宛先・閲覧権限・操作権限を確認できないため依頼または操作を停止しました")
		case errors.Is(err, recruit.ErrExpired):
			log.Print("[recruit] 期限切れまたは対応済みの確認です")
		case errors.Is(err, errRecruitFacts):
			log.Print("[recruit] AIの返答を元の報告で検証できませんでした")
		case err != nil:
			log.Print("[recruit] 取得または反映に失敗しました。台帳と確認チャンネルを確認してください")
		}
	}()
}

func (b *RecruitBridge) monitors(p Payload) bool {
	ch, _ := p.Event["channel"].(string)
	return b.channels[ch]
}

func (b *RecruitBridge) receive(ctx context.Context, p Payload) error {
	str := func(k string) string { v, _ := p.Event[k].(string); return v }
	if p.Type != slackevents.CallbackEvent || p.TeamID != b.team || p.IsExtSharedChannel || !b.monitors(p) || str("type") != "message" {
		return nil
	}
	switch str("subtype") {
	case "", "thread_broadcast", "file_share":
	default:
		return nil
	}
	if str("bot_id") != "" || p.Event["bot_profile"] != nil || str("app_id") != "" || str("workflow_id") != "" || p.Event["edited"] != nil || str("channel_type") == "im" || str("channel_type") == "mpim" {
		return nil
	}
	s := recruit.Source{Team: p.TeamID, Channel: str("channel"), User: str("user"), TS: str("ts"), ThreadTS: str("thread_ts"), Text: str("text")}
	if !recruitUserID.MatchString(s.User) || s.User == "USLACKBOT" || s.TS == "" || strings.TrimSpace(s.Text) == "" {
		return nil
	}
	if s.ThreadTS != "" && s.ThreadTS != s.TS {
		if s.Channel == b.review {
			if id, ok := b.posted.Load(s.ThreadTS); ok {
				q, exists := b.engine.Pending(id.(string))
				if !exists || q.Field != recruit.Clarify || q.Actor != s.User || !b.visible(ctx, q) {
					return nil
				}
				link, err := b.client.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: s.Channel, Ts: s.TS})
				if err != nil {
					return err
				}
				s.URL = link
				if !recruitLink(s) {
					return recruit.ErrInvalid
				}
				out, err := b.engine.Answer(ctx, q.ID, s)
				return b.finished(ctx, s.ThreadTS, q, out, err)
			}
		}
		h, err := b.client.GetConversationHistoryContext(ctx, &slack.GetConversationHistoryParameters{
			ChannelID: s.Channel, Oldest: s.ThreadTS, Latest: s.ThreadTS, Inclusive: true, Limit: 1,
		})
		if err != nil {
			return err
		}
		if h == nil || len(h.Messages) != 1 || h.Messages[0].Timestamp != s.ThreadTS || h.Messages[0].BotID != "" || h.Messages[0].SubType == "bot_message" || strings.TrimSpace(h.Messages[0].Text) == "" {
			return nil
		}
		s.Parent = h.Messages[0].Text
	}
	link, err := b.client.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: s.Channel, Ts: s.TS})
	if err != nil {
		return err
	}
	s.URL = link
	if !recruitLink(s) {
		return recruit.ErrInvalid
	}
	info, err := b.client.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: s.Channel})
	if err != nil || info == nil || info.ID != s.Channel || info.IsExtShared {
		return recruit.ErrDenied
	}
	s.ChannelName = info.Name
	out, err := b.engine.Receive(ctx, s)
	if err != nil {
		return err
	}
	return b.deliver(ctx, out)
}

func recruitLink(s recruit.Source) bool {
	u, err := url.Parse(s.URL)
	return err == nil && u.Scheme == "https" && u.User == nil && strings.HasSuffix(u.Hostname(), ".slack.com") && !strings.ContainsAny(s.URL, "<>|\n\r") && u.Path == "/archives/"+s.Channel+"/p"+strings.ReplaceAll(s.TS, ".", "")
}

// private の確認先を明示的に限定し、元のチャンネルを読めない人がいれば掲載しない。
func (b *RecruitBridge) visible(ctx context.Context, q recruit.Request) bool {
	if q.Source.Team != b.team || !b.channels[q.Source.Channel] || !recruitUserID.MatchString(q.Actor) || !recruitLink(q.Source) {
		return false
	}
	info, err := b.client.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: b.review})
	if err != nil || info == nil || !info.IsPrivate || info.IsExtShared {
		return false
	}
	members := func(ch string) map[string]bool {
		all := map[string]bool{}
		cursor := ""
		for {
			ids, next, err := b.client.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{ChannelID: ch, Cursor: cursor, Limit: 200})
			if err != nil {
				return nil
			}
			for _, id := range ids {
				all[id] = true
			}
			if next == "" {
				return all
			}
			if next == cursor {
				return nil
			}
			cursor = next
		}
	}
	reviewers := members(b.review)
	if !reviewers[q.Actor] {
		return false
	}
	if q.Source.Channel == b.review {
		return true
	}
	allowed := members(q.Source.Channel)
	for user := range reviewers {
		if !allowed[user] {
			return false
		}
	}
	return true
}

func isRecruitAction(p slack.InteractionCallback) bool {
	for _, a := range p.ActionCallback.BlockActions {
		if a != nil && (strings.HasPrefix(a.ActionID, recruitActionPrefix) || strings.HasPrefix(a.BlockID, recruitActionPrefix)) {
			return true
		}
	}
	return false
}

func (b *RecruitBridge) decide(ctx context.Context, p slack.InteractionCallback) error {
	if p.Type != slack.InteractionTypeBlockActions || p.Team.ID != b.team || p.Channel.ID != b.review || len(p.ActionCallback.BlockActions) != 1 {
		return recruit.ErrDenied
	}
	ts := p.Container.MessageTs
	id, ok := b.posted.Load(ts)
	if !ok {
		return recruit.ErrExpired
	}
	q, ok := b.engine.Pending(id.(string))
	if !ok {
		return recruit.ErrExpired
	}
	a := p.ActionCallback.BlockActions[0]
	if q.Actor != p.User.ID || a == nil || a.Type != "button" || a.BlockID != recruitActionPrefix+q.ID {
		return recruit.ErrDenied
	}
	for i, opt := range q.Options {
		if a.ActionID == recruitActionPrefix+strconv.Itoa(i) && a.Value == opt.Value && b.visible(ctx, q) {
			out, err := b.engine.Decide(ctx, q.ID, q.Actor, opt.Value)
			return b.finished(ctx, ts, q, out, err)
		}
	}
	return recruit.ErrDenied
}

func (b *RecruitBridge) finished(ctx context.Context, ts string, q recruit.Request, out recruit.Result, err error) error {
	if err != nil {
		return err
	}
	if _, pending := b.engine.Pending(q.ID); !pending {
		b.posted.Delete(ts)
		const done = "この確認は完了しました。"
		result := done
		if len(out.History) > 0 {
			result = strings.Join(out.History, "\n")
		}
		_, _, _, err = b.client.UpdateMessageContext(ctx, b.review, ts, slack.MsgOptionText(done, true), slack.MsgOptionBlocks(recruitPlain(q.Title+"\n"+result), recruitReference(q)), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
	}
	if nextErr := b.deliver(ctx, out); nextErr != nil {
		return nextErr
	}
	return err
}

func recruitPlain(text string) slack.Block {
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.PlainTextType, truncateRunes(text, 3000), false, false), nil, nil)
}

func recruitReference(q recruit.Request) slack.Block {
	// mrkdwn には検査済みの Slack ID とパーマリンク以外を補間しない。
	md := "<@" + q.Actor + ">　<" + q.Source.URL + "|元の発言を開く>"
	if q.Source.ClarificationURL != "" {
		md += "　<" + q.Source.ClarificationURL + "|確認の返信>"
	}
	return slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, md, false, false), nil, nil)
}

func (b *RecruitBridge) deliver(ctx context.Context, out recruit.Result) error {
	var failure error
	for _, q := range out.Requests {
		if !b.visible(ctx, q) {
			failure = recruit.ErrDenied
			continue
		}
		title := q.Title
		if q.Before != "" || q.After != "" {
			before := q.Before
			if before == "" {
				before = "未記入"
			}
			title += "\n" + before + " → " + q.After
		}
		if q.Fact.Quote != "" {
			title += "\n報告の抜粋　" + q.Fact.Quote
		}
		if q.Field == recruit.Clarify {
			title += "\nこのメッセージのスレッドに回答してください。"
		}
		blocks := []slack.Block{recruitReference(q), recruitPlain(title)}
		buttons := []slack.BlockElement{}
		for i, o := range q.Options {
			buttons = append(buttons, slack.NewButtonBlockElement(recruitActionPrefix+strconv.Itoa(i), o.Value, slack.NewTextBlockObject(slack.PlainTextType, truncateRunes(o.Label, 75), false, false)))
		}
		if len(buttons) > 0 {
			blocks = append(blocks, slack.NewActionBlock(recruitActionPrefix+q.ID, buttons...))
		}
		ch, ts, err := b.client.PostMessageContext(ctx, b.review, slack.MsgOptionText("リクルートの確認依頼", true), slack.MsgOptionBlocks(blocks...), slack.MsgOptionDisableLinkUnfurl(), slack.MsgOptionDisableMediaUnfurl())
		if err != nil || ch != b.review || ts == "" {
			failure = recruit.ErrInvalid
			continue
		}
		id := q.ID
		b.posted.Store(ts, id)
		// エンジンの有効期限に合わせて、応答のなかった申請の参照も破棄する。
		time.AfterFunc(7*24*time.Hour, func() { b.posted.CompareAndDelete(ts, id) })
	}
	return failure
}
