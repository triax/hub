package slackbot

import (
	"github.com/slack-go/slack"
	"testing"
)

func TestRecruitOptIn(t *testing.T) {
	for _, mode := range []string{"", "off", "production", "local-test"} {
		t.Run("mode_"+mode, func(t *testing.T) {
			var bot Bot
			err := bot.ConfigureRecruit(t.Context(), func(k string) string {
				if k == "HUB_RECRUIT_MODE" {
					return mode
				}
				if mode == "" || mode == "off" {
					t.Fatal("credential lookup while disabled")
				}
				if k == "GAE_APPLICATION" {
					return "production"
				}
				return ""
			})
			if (err == nil) != (mode == "" || mode == "off") || bot.Recruit != nil {
				t.Fatal("unexpected activation", err)
			}
		})
	}
}
func TestRecruitInvalidConfig(t *testing.T) {
	for _, ch := range []string{"", "C1,C2", "C3,C3", "C3,D4", "C3,C4,C5,C6,C7"} {
		bot := Bot{ChatGPT: &fakeChatGPT{}, VerificationToken: "test", SlackAPI: slack.New("dummy")}
		env := map[string]string{"HUB_RECRUIT_MODE": "local-test", "RECRUIT_CHANNEL_IDS": ch, "RECRUIT_TEAM_ID": "T1", "RECRUIT_REVIEW_CHANNEL": "C3", "SLACK_SIGNING_SECRET": "dummy", "RECRUIT_LEAD_ID": "U2", "RECRUIT_TEST_SHEET_ID": "example-document-id", "SLACK_BOT_USER_OAUTH_TOKEN": "dummy"}
		if err := bot.ConfigureRecruit(t.Context(), func(k string) string { return env[k] }); err == nil || bot.Recruit != nil {
			t.Fatal("invalid channels", ch)
		}
	}
}
