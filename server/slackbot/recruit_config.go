package slackbot

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/slack-go/slack"
	"github.com/triax/hub/server/recruit"
	ledger "github.com/triax/hub/server/recruit/sheets"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

// ConfigureRecruit wires the signed production ingress or an isolated local pilot.
// In the default mode, only the feature flag is read.
func (bot *Bot) ConfigureRecruit(ctx context.Context, getenv func(string) string) error {
	bot.Recruit = nil
	bot.production = nil
	mode := getenv("HUB_RECRUIT_MODE")
	if mode == "production" {
		var err error
		bot.production, err = newProdIngress(getenv)
		return err
	}
	if mode == "" || mode == "off" {
		return nil
	}
	// Do not enable this in an autoscaled deployment with process-local approvals.
	if (mode != "local-test" && mode != "local-trace") || getenv("GAE_APPLICATION") != "" {
		return errors.New("リクルート機能は単一プロセスでのローカル試験専用です")
	}
	team, review := getenv("RECRUIT_TEAM_ID"), getenv("RECRUIT_REVIEW_CHANNEL")
	lead, document := getenv("RECRUIT_LEAD_ID"), getenv("RECRUIT_TEST_SHEET_ID")
	secret := getenv("SLACK_SIGNING_SECRET")
	client, ok := bot.SlackAPI.(*slack.Client)
	if !ok || client == nil || bot.ChatGPT == nil || bot.VerificationToken == "" || getenv("SLACK_BOT_USER_OAUTH_TOKEN") == "" || strings.TrimSpace(secret) == "" ||
		!regexp.MustCompile("^T[A-Z0-9]+$").MatchString(team) || !recruitUserID.MatchString(lead) ||
		!regexp.MustCompile("^[a-zA-Z0-9_-]{10,}$").MatchString(document) {
		return recruit.ErrInvalid
	}
	channels := strings.Split(getenv("RECRUIT_CHANNEL_IDS"), ",")
	allowed := map[string]bool{}
	channelID := regexp.MustCompile("^[CG][A-Z0-9]+$")
	for i, id := range channels {
		id = strings.TrimSpace(id)
		if !channelID.MatchString(id) || allowed[id] || i >= 4 {
			return recruit.ErrInvalid
		}
		allowed[id] = true
		channels[i] = id
	}
	if !allowed[review] {
		return recruit.ErrInvalid
	}
	owners := map[string]string{}
	if s := getenv("RECRUIT_OWNER_IDS"); s != "" {
		if json.Unmarshal([]byte(s), &owners) != nil {
			return recruit.ErrInvalid
		}
		for name, id := range owners {
			if strings.TrimSpace(name) == "" || !recruitUserID.MatchString(id) {
				return recruit.ErrInvalid
			}
		}
	}
	svc, err := sheets.NewService(ctx, option.WithScopes(sheets.SpreadsheetsScope))
	if err != nil {
		return errors.New("テスト用台帳の認証を確認してください")
	}
	var extractor recruit.Extractor = *bot
	if mode == "local-trace" {
		extractor = invitationReader{bot: *bot, members: owners}
	}
	engine := recruit.NewEngine(ledger.New(svc, document), extractor, lead, owners)
	bridge, err := NewRecruitBridge(engine, client, team, review, secret, channels)
	if err != nil {
		return err
	}
	bot.Recruit = bridge
	return nil
}
