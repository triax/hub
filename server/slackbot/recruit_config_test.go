package slackbot

import (
	"testing"

	"github.com/slack-go/slack"
)

func TestRecruitOptIn(t *testing.T) {
	for _, mode := range []string{"", "off", "production", "local-test", "local-trace"} {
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

func TestProductionHubOnlyEnqueues(t *testing.T) {
	settings := map[string]string{
		"HUB_RECRUIT_MODE": "production", "RECRUIT_TEAM_ID": "T01", "RECRUIT_REVIEW_CHANNEL": "C01",
		"SLACK_SIGNING_SECRET": "test-signature", "RECRUIT_QUEUE": "recruit", "CLOUD_TASKS_LOCATION": "example-region",
		"GAE_APPLICATION": "example-app", "GAE_SERVICE": "default", "GOOGLE_CLOUD_PROJECT": "example-project",
	}
	var bot Bot
	get := func(k string) string {
		if k == "RECRUIT_SHEET_ID" || k == "OPENAI_API_KEY" {
			t.Fatalf("Hub looked up worker configuration: %s", k)
		}
		return settings[k]
	}
	if err := bot.ConfigureRecruit(t.Context(), get); err != nil || bot.production == nil || bot.Recruit != nil {
		t.Fatal("valid ingress failed", err)
	}
	q := bot.production.queue.(CloudTasksEnqueuer)
	if q.Service != "recruit" || q.Queue != "recruit" {
		t.Fatal("wrong route")
	}
	for key, value := range map[string]string{"GAE_SERVICE": "dev", "GAE_APPLICATION": "", "RECRUIT_TEAM_ID": "", "RECRUIT_QUEUE": DefaultCloudTasksQueue, "SLACK_SIGNING_SECRET": "", "CLOUD_TASKS_LOCATION": ""} {
		old := settings[key]
		settings[key] = value
		if err := bot.ConfigureRecruit(t.Context(), get); err == nil || bot.production != nil {
			t.Fatalf("unsafe activation with %s", key)
		}
		settings[key] = old
	}
}
