package discord

import (
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

func TestExtractDiscordMessageContent_Mentions(t *testing.T) {
	msg := &discordgo.Message{
		Content: "Hey <@user-1> and <@!user-2>, cc <@bot-1> <@!bot-1>",
		Mentions: []*discordgo.User{
			{ID: "user-1", Username: "alice", GlobalName: "Alice"},
			{ID: "user-2", Username: "bob"},
			{ID: "bot-1", Username: "GoClaw"},
		},
	}

	gotKeepBot := extractDiscordMessageContent(msg, "bot-1")
	wantKeepBot := "Hey @Alice and @bob, cc <@bot-1> <@!bot-1>"
	if gotKeepBot != wantKeepBot {
		t.Fatalf("extractDiscordMessageContent(keepBot) = %q, want %q", gotKeepBot, wantKeepBot)
	}

	gotReplaceAll := extractDiscordMessageContent(msg, "")
	wantReplaceAll := "Hey @Alice and @bob, cc @GoClaw @GoClaw"
	if gotReplaceAll != wantReplaceAll {
		t.Fatalf("extractDiscordMessageContent(replaceAll) = %q, want %q", gotReplaceAll, wantReplaceAll)
	}
}

func TestExtractDiscordMessageContent_EmbedsAndTruncation(t *testing.T) {
	msg := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{
				Author:      &discordgo.MessageEmbedAuthor{Name: "Sentry"},
				Title:       "500 Internal Server Error",
				Description: "Null pointer in checkout handler",
				Fields: []*discordgo.MessageEmbedField{
					{Name: "Env", Value: "production"},
					{Name: "OnlyName"},
					{Value: "OnlyValue"},
				},
				Footer: &discordgo.MessageEmbedFooter{Text: "issue-42"},
			},
		},
	}

	got := extractDiscordMessageContent(msg, "")
	for _, part := range []string{
		"[Embed: 500 Internal Server Error]",
		"Sentry",
		"Null pointer in checkout handler",
		"Env: production",
		"OnlyName",
		"OnlyValue",
		"issue-42",
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("embed content missing %q:\n%s", part, got)
		}
	}

	longEmbed := &discordgo.Message{
		Embeds: []*discordgo.MessageEmbed{
			{
				Title:       "Huge",
				Description: strings.Repeat("a", 1200),
			},
		},
	}
	gotLong := extractDiscordMessageContent(longEmbed, "")
	if len(gotLong) > discordEmbedMaxChars+3 {
		t.Fatalf("long embed not truncated: len=%d, max=%d", len(gotLong), discordEmbedMaxChars)
	}
}

func TestExtractDiscordMessageContent_ForwardedSnapshots(t *testing.T) {
	msg := &discordgo.Message{
		Content: "Check this out",
		MessageSnapshots: []discordgo.MessageSnapshot{
			{
				Message: &discordgo.Message{
					Content: "Original alert for <@user-9>",
					Mentions: []*discordgo.User{
						{ID: "user-9", Username: "oncall"},
					},
					Embeds: []*discordgo.MessageEmbed{
						{Title: "Deploy Failed", Description: "Exit code 1"},
					},
					Attachments: []*discordgo.MessageAttachment{
						{Filename: "trace.log"},
					},
				},
			},
		},
	}

	got := extractDiscordMessageContent(msg, "")
	for _, part := range []string{
		"Check this out",
		"[Forwarded message]",
		"Original alert for @oncall",
		"[Embed: Deploy Failed]",
		"Exit code 1",
		"[attachment: trace.log]",
		"[/Forwarded message]",
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("forwarded snapshot content missing %q:\n%s", part, got)
		}
	}
}

func TestStripBotMention(t *testing.T) {
	tests := []struct {
		name    string
		content string
		botID   string
		want    string
	}{
		{"standard mention", "<@bot-1> help me", "bot-1", "help me"},
		{"nickname mention", "<@!bot-1> help me", "bot-1", "help me"},
		{"both mentions", "<@bot-1> check <@!bot-1>", "bot-1", "check"},
		{"only mention", "<@!bot-1>   ", "bot-1", ""},
		{"empty botID", "<@bot-1> hi", "", "<@bot-1> hi"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripBotMention(tt.content, tt.botID); got != tt.want {
				t.Fatalf("stripBotMention(%q, %q) = %q, want %q", tt.content, tt.botID, got, tt.want)
			}
		})
	}
}

func TestExtractDiscordMessageContent_NilMessage(t *testing.T) {
	if got := extractDiscordMessageContent(nil, "bot-1"); got != "" {
		t.Fatalf("extractDiscordMessageContent(nil) = %q, want empty", got)
	}
}
