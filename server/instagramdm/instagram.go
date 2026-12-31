package instagramdm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Instagram は統合ログインで認可した1アカウントの読み取り専用クライアント。
type Instagram struct {
	Token, AccountID, Username string
	HTTP                       *http.Client
}

type Conversation struct {
	ID, PeerID, Username, OwnID string
	Updated                     int64
}

type Message struct {
	ID, Text string
	At       int64
	Outgoing bool
}

var (
	// ErrWindowFull の場合は取得できた20件も返す。それより古い新着の有無は判定できない。
	ErrWindowFull = errors.New("instagram message window full")
	errIGRead     = errors.New("instagram read failed")
	errIGData     = errors.New("invalid instagram response")
	errIGScope    = errors.New("instagram account or participants do not match")
	igAccountID   = regexp.MustCompile(`^[0-9]{1,32}$`)
	igUsername    = regexp.MustCompile(`^[a-zA-Z0-9._]{1,30}$`)
	igToken       = regexp.MustCompile(`^[a-zA-Z0-9._~+/=-]+$`)
	igOpaque      = regexp.MustCompile(`^[a-zA-Z0-9._:$+=~-]+$`)
)

func safeIGID(id string) bool {
	return len(id) <= 4096 && id != "." && id != ".." && id != "me" && igOpaque.MatchString(id)
}

type igRead uint8

const (
	igAssigned igRead = iota
	igConversations
	igHeaders
	igMessage
)

// get はURL、HTTPメソッド、フィールドや追加ヘッダーを呼び出し側に指定させない。
// Metaの paging.next には認証情報が入ることもあるためURLとして一切使用しない。
func (g Instagram) get(ctx context.Context, kind igRead, arg string, dst any) error {
	if !igAccountID.MatchString(g.AccountID) || !igUsername.MatchString(g.Username) ||
		len(g.Token) > 6000 || !igToken.MatchString(g.Token) {
		return errIGScope
	}
	var path string
	q := url.Values{}
	switch kind {
	case igAssigned:
		if arg != "" {
			return errIGScope
		}
		path = "me/assigned_instagram_accounts"
		q.Set("fields", "id,username")
		q.Set("limit", "2")
	case igConversations:
		path = g.AccountID + "/conversations"
		q.Set("fields", "id,participants,updated_time")
		q.Set("platform", "instagram")
		q.Set("limit", "25")
		if arg != "" {
			if len(arg) > 8192 || !igToken.MatchString(arg) {
				return errIGData
			}
			q.Set("after", arg)
		}
	case igHeaders, igMessage:
		if !safeIGID(arg) {
			return errIGData
		}
		path = url.PathEscape(arg)
		if kind == igHeaders {
			q.Set("fields", "messages.limit(20){id,created_time}")
		} else {
			q.Set("fields", "id,created_time,from,to,message")
		}
	default:
		return errIGScope
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://graph.facebook.com/v27.0/"+path+"?"+q.Encode(), nil)
	if err != nil {
		return errIGRead
	}
	req.Header.Set("Authorization", "Bearer "+g.Token)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if g.HTTP != nil {
		client.Transport, client.Timeout = g.HTTP.Transport, g.HTTP.Timeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return errIGRead
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errIGRead
	}
	const maxSize = 1 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil || len(body) > maxSize || !utf8.Valid(body) {
		return errIGRead
	}
	var envelope struct{ Error json.RawMessage }
	if json.Unmarshal(body, &envelope) != nil || len(envelope.Error) > 0 || json.Unmarshal(body, dst) != nil {
		return errIGData
	}
	return nil
}

type igPerson struct{ ID, Username string }

type igPage struct {
	Next    string
	Cursors struct{ After string }
}

type igPeople struct {
	Data   []igPerson
	Paging igPage
}

// Verify は認可範囲が想定する1アカウントだけかを、会話を読む前に確認する。
func (g Instagram) Verify(ctx context.Context) error {
	var accounts igPeople
	if err := g.get(ctx, igAssigned, "", &accounts); err != nil {
		return err
	}
	if len(accounts.Data) != 1 || accounts.Paging.Next != "" || accounts.Data[0].ID != g.AccountID ||
		!strings.EqualFold(accounts.Data[0].Username, g.Username) {
		return errIGScope
	}
	return nil
}

type igTime int64

func (t *igTime) UnmarshalJSON(raw []byte) error {
	s := string(raw)
	if strings.HasPrefix(s, `"`) && json.Unmarshal(raw, &s) != nil {
		return errIGData
	}
	if seconds, err := strconv.ParseInt(s, 10, 64); err == nil && seconds > 0 && seconds <= 253402300799 {
		*t = igTime(seconds)
		return nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05-0700"} {
		if v, err := time.Parse(layout, s); err == nil && v.Unix() > 0 {
			*t = igTime(v.Unix())
			return nil
		}
	}
	return errIGData
}

type igConversation struct {
	ID           string
	Participants igPeople
	Updated      igTime `json:"updated_time"`
}

func (g Instagram) conversation(row igConversation) (Conversation, error) {
	a, b := row.Participants.Data[0], row.Participants.Data[1]
	if b.ID == g.AccountID || strings.EqualFold(b.Username, g.Username) {
		a, b = b, a
	}
	// プロアカウントのIDと会話内のIDが異なる場合だけ公式ユーザー名で補う。
	if !safeIGID(a.ID) || !safeIGID(b.ID) || a.ID == b.ID ||
		(a.ID != g.AccountID && !strings.EqualFold(a.Username, g.Username)) ||
		(a.Username != "" && !strings.EqualFold(a.Username, g.Username)) ||
		b.ID == g.AccountID || strings.EqualFold(b.Username, g.Username) || !igUsername.MatchString(b.Username) {
		return Conversation{}, errIGScope
	}
	return Conversation{ID: row.ID, OwnID: a.ID, PeerID: b.ID, Username: b.Username, Updated: int64(row.Updated)}, nil
}

// Recent は更新の新しい順に会話の参加者と時刻だけを取得する。上限超過や
// 同一カーソルの繰り返しを、取得完了として処理しない。
func (g Instagram) Recent(ctx context.Context, since int64) ([]Conversation, error) {
	var result []Conversation
	var after string
	seen := map[string]bool{}
	cursors := map[string]bool{}
	for range 10 {
		var page struct {
			Data   []igConversation
			Paging igPage
		}
		if err := g.get(ctx, igConversations, after, &page); err != nil {
			return nil, err
		}
		if page.Data == nil || len(page.Data) > 25 {
			return nil, errIGData
		}
		old := false
		for _, row := range page.Data {
			if !safeIGID(row.ID) || row.Updated <= 0 {
				return nil, errIGData
			}
			if int64(row.Updated) < since {
				old = true
				continue
			}
			if row.Participants.Data == nil {
				return nil, errIGData
			}
			if len(row.Participants.Data) != 2 || row.Participants.Paging.Next != "" || seen[row.ID] {
				continue
			}
			c, err := g.conversation(row)
			if err != nil {
				return nil, err
			}
			seen[row.ID] = true
			result = append(result, c)
		}
		if old || page.Paging.Next == "" {
			return result, nil
		}
		after = page.Paging.Cursors.After
		if after == "" || cursors[after] {
			return nil, errIGData
		}
		cursors[after] = true
	}
	return nil, errIGData
}

type igHeader struct {
	ID      string
	Created igTime `json:"created_time"`
}

func (g Instagram) detail(ctx context.Context, c Conversation, h igHeader) (Message, error) {
	var item struct {
		igHeader
		From    igPerson
		To      igPeople
		Message string
	}
	if err := g.get(ctx, igMessage, h.ID, &item); err != nil {
		return Message{}, err
	}
	if item.igHeader != h || len(item.To.Data) != 1 || item.To.Paging.Next != "" {
		return Message{}, errIGData
	}
	from, to := item.From.ID, item.To.Data[0].ID
	own := func(id string) bool { return id == c.OwnID || id == g.AccountID }
	out := own(from) && to == c.PeerID
	if !out && !(from == c.PeerID && own(to)) {
		return Message{}, errIGScope
	}
	if strings.TrimSpace(item.Message) == "" {
		item.Message = "（本文なし。添付などはInstagramで確認してください）"
	}
	return Message{ID: h.ID, At: int64(h.Created), Text: item.Message, Outgoing: out}, nil
}

// Messages は新着の直前4件を含めて古い順で返す。start（本番開始時刻）より
// 前のDMは履歴としても本文を取得しない。新着がなければ本文取得は不要。
func (g Instagram) Messages(ctx context.Context, c Conversation, since, start int64) ([]Message, error) {
	if start <= 0 || !safeIGID(c.PeerID) || !safeIGID(c.OwnID) || c.OwnID == c.PeerID || c.PeerID == g.AccountID {
		return nil, errIGScope
	}
	var page struct {
		ID       string
		Messages struct{ Data []igHeader }
	}
	if err := g.get(ctx, igHeaders, c.ID, &page); err != nil {
		return nil, err
	}
	rows := page.Messages.Data
	if (page.ID != "" && page.ID != c.ID) || rows == nil || len(rows) > 20 {
		return nil, errIGData
	}
	seen := map[string]bool{}
	n, newCount := 0, 0
	for i, h := range rows {
		if h.Created <= 0 || !safeIGID(h.ID) || seen[h.ID] || (i > 0 && h.Created > rows[i-1].Created) {
			return nil, errIGData
		}
		seen[h.ID] = true
		if int64(h.Created) < start {
			continue
		}
		n++
		if int64(h.Created) >= since {
			newCount++
		}
	}
	if newCount == 0 {
		return nil, nil
	}
	n = min(n, newCount+4)
	result := make([]Message, 0, n)
	for i := n - 1; i >= 0; i-- {
		m, err := g.detail(ctx, c, rows[i])
		if err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	if newCount == 20 {
		return result, ErrWindowFull
	}
	return result, nil
}
