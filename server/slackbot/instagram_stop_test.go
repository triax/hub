package slackbot

import (
	"testing"

	"github.com/slack-go/slack"
)

// Slack から app_mention と message の両方が届きうる。
// 通常のメンション応答と翻訳は明示的な停止指示だけを除外する。
func TestInstagramStopDispatch(t *testing.T) {
	const (
		ch   = "C00000001"
		id   = "U00000001"
		root = "1800000000.000001"
		stop = "<@U00000001> リマインド停止"
	)
	cases := []struct {
		name, configuredChannel, configuredBot, channel, thread, text string
		ignore                                                        bool
	}{
		{"stop", ch, id, ch, root, stop, true},
		{"alternate spelling", ch, id, ch, root, "<@U00000001> この件は返信不要です！", true},
		{"channel not configured", "", id, ch, root, stop, false},
		{"empty channel", "", id, "", root, stop, false},
		{"bot not configured", ch, "", ch, root, stop, false},
		{"different channel", ch, id, "C00000002", root, stop, false},
		{"different bot", ch, "U00000002", ch, root, stop, false},
		{"top level", ch, id, ch, "", stop, false},
		{"question", ch, id, ch, root, stop + "でいい？", false},
		{"mention in quote", ch, id, ch, root, "引用 " + stop, false},
		{"ordinary text", ch, id, ch, root, "<@U00000001> こんにちは", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("INSTAGRAM_DM_STOP_CHANNEL", tc.configuredChannel)
			t.Setenv("INSTAGRAM_DM_STOP_BOT", tc.configuredBot)
			for _, kind := range []string{"app_mention", "message"} {
				api := newFakeSlackAPI()
				api.channelInfo = &slack.Channel{GroupConversation: slack.GroupConversation{
					Conversation: slack.Conversation{ID: tc.channel}, Name: "team",
				}}
				api.conversations = []slack.Channel{{GroupConversation: slack.GroupConversation{
					Conversation: slack.Conversation{ID: "C00000003"}, Name: "team_fr",
				}}}
				gpt := &fakeChatGPT{reply: "test"}
				bot := Bot{SlackAPI: api, ChatGPT: gpt}
				p := mentionPayload(tc.text, tc.channel, "1800000000.000002", tc.thread)
				p.Event["type"] = kind
				if kind == "app_mention" {
					bot.onMention(p)
				} else {
					bot.onMessage(p)
				}
				want := 1
				if tc.ignore {
					want = 0
				}
				if len(gpt.requests) != want || len(api.posted) != want {
					t.Fatalf("%s: AI requests=%d, posts=%d, want %d each", kind, len(gpt.requests), len(api.posted), want)
				}
			}
		})
	}
}
