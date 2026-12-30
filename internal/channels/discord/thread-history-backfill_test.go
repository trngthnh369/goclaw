package discord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/config"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

func TestDiscordThreadBackfillPrependsPriorMessages(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		wantLimit: "25",
		historyJSON: `[
			{"id":"m2","channel_id":"thread-1","content":"second prior","author":{"id":"user-2","username":"Bob"}},
			{"id":"m1","channel_id":"thread-1","content":"first prior","author":{"id":"user-1","username":"Alice"}}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "current request"))

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"[Discord thread messages before this mention - for context]",
		"Alice: first prior",
		"Bob: second prior",
		"current request",
	)
}

func TestDiscordThreadBackfillIncludesPriorAttachments(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		wantLimit: "25",
		historyJSON: `[
			{"id":"m1","channel_id":"thread-1","content":"see attached","author":{"id":"user-1","username":"Alice"},"attachments":[
				{"id":"att-1","filename":"diagram.png","content_type":"image/png","size":4,"url":"__SERVER__/cdn/diagram.png"},
				{"id":"att-2","filename":"brief.pdf","content_type":"application/pdf","size":5,"url":"__SERVER__/cdn/brief.pdf"}
			]}
		]`,
		media: map[string]string{
			"/cdn/diagram.png": "png!",
			"/cdn/brief.pdf":   "%PDF-",
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "use earlier attachments"))

	msg := consumeThreadBackfillInbound(t, mb)
	if len(msg.Media) != 2 {
		t.Fatalf("media count = %d, want 2: %#v", len(msg.Media), msg.Media)
	}
	assertContainsInOrder(t, msg.Content,
		"see attached",
		"<media:image",
		"<media:document name=\"brief.pdf\">",
		"use earlier attachments",
	)
	want := map[string]string{
		"diagram.png": "image/png",
		"brief.pdf":   "application/pdf",
	}
	for _, file := range msg.Media {
		if got, ok := want[file.Filename]; !ok || got != file.MimeType {
			t.Fatalf("unexpected media file: %#v", file)
		}
	}
}

func TestDiscordThreadBackfillFallsBackWhenHistoryUnavailable(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		wantLimit:     "25",
		historyStatus: http.StatusForbidden,
		historyJSON:   `{"message":"Missing Access"}`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "current only"))

	msg := consumeThreadBackfillInbound(t, mb)
	if !strings.Contains(msg.Content, "current only") {
		t.Fatalf("content = %q, want current message", msg.Content)
	}
	if strings.Contains(msg.Content, "Discord thread messages before") {
		t.Fatalf("unexpected backfill context after history error: %q", msg.Content)
	}
}

func TestDiscordChannelBackfillPrependsRecentMessagesForRegularChannel(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"ops-alerts","topic":"Production incidents and deploys","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m2","channel_id":"thread-1","content":"any idea why?","author":{"id":"user-2","username":"Bob"}},
			{"id":"m1","channel_id":"thread-1","content":"API latency spiked to 4s","author":{"id":"user-1","username":"Alice"}}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "check this"))

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"[Recent Discord channel messages - for context]",
		"[Channel topic: Production incidents and deploys]",
		"Alice: API latency spiked to 4s",
		"Bob: any idea why?",
		"check this",
	)
	if got := msg.Metadata[tools.MetaChatTitle]; got != "ops-alerts" {
		t.Fatalf("MetaChatTitle = %q, want ops-alerts", got)
	}
}

func TestDiscordChannelBackfillIncludesBotWebhookEmbedsAndForwards(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"alerts","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m2","channel_id":"thread-1","content":"","author":{"id":"user-1","username":"Alice"},"message_snapshots":[
				{"message":{"content":"Customer reported checkout 500","attachments":[{"id":"att-1","filename":"screen.png","size":10}]}}
			]},
			{"id":"m1","channel_id":"thread-1","content":"","author":{"id":"webhook-1","username":"Sentry","bot":true},"embeds":[
				{"title":"PaymentTimeoutError","description":"Gateway timed out after 30s","fields":[{"name":"Service","value":"billing"}]}
			]}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "why did this happen?"))

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"Sentry [bot]: [Embed: PaymentTimeoutError]",
		"Gateway timed out after 30s",
		"Service: billing",
		"Alice: [Forwarded message]",
		"Customer reported checkout 500",
		"[attachment: screen.png]",
		"why did this happen?",
	)
}

func TestDiscordChannelBackfillSkipsReDownloadingAttachmentsBeforeLastBotReply(t *testing.T) {
	var oldHits, newHits int
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"debug","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m3","channel_id":"thread-1","content":"new screenshot","author":{"id":"user-2","username":"Bob"},"attachments":[
				{"id":"att-new","filename":"new.png","content_type":"image/png","size":4,"url":"__SERVER__/cdn/new.png"}
			]},
			{"id":"m2","channel_id":"thread-1","content":"Previous analysis done.","author":{"id":"bot-1","username":"GoClaw","bot":true}},
			{"id":"m1","channel_id":"thread-1","content":"old log","author":{"id":"user-1","username":"Alice"},"attachments":[
				{"id":"att-old","filename":"old.log","content_type":"text/plain","size":4,"url":"__SERVER__/cdn/old.log"}
			]}
		]`,
		media: map[string]string{
			"/cdn/old.log": "old!",
			"/cdn/new.png": "new!",
		},
		onMediaHit: func(path string) {
			switch path {
			case "/cdn/old.log":
				oldHits++
			case "/cdn/new.png":
				newHits++
			}
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "compare this"))

	msg := consumeThreadBackfillInbound(t, mb)
	if oldHits != 0 {
		t.Fatalf("old attachment download hits = %d, want 0", oldHits)
	}
	if newHits != 1 {
		t.Fatalf("new attachment download hits = %d, want 1", newHits)
	}
	if len(msg.Media) != 1 || msg.Media[0].Filename != "new.png" {
		t.Fatalf("unexpected media files: %#v", msg.Media)
	}
	assertContainsInOrder(t, msg.Content,
		"Alice: old log [attachment: old.log]",
		"You (bot): Previous analysis done.",
		"Bob: new screenshot",
		"<media:image",
		"compare this",
	)
}

func TestDiscordChannelBackfillMergesPendingSummaryAndOlderEntriesWithoutDuplicates(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"general","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m2","channel_id":"thread-1","content":"overlapping message","author":{"id":"user-1","username":"Alice"}}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.GroupHistory().Record("thread-1", channels.HistoryEntry{
		Sender: "[summary]",
		Body:   "Earlier summary about staging deploy.",
	}, 20)
	ch.GroupHistory().Record("thread-1", channels.HistoryEntry{
		Sender:    "OlderUser",
		Body:      "older context outside REST window",
		MessageID: "m0",
	}, 20)
	ch.GroupHistory().Record("thread-1", channels.HistoryEntry{
		Sender:    "Alice",
		Body:      "overlapping message",
		MessageID: "m2",
	}, 20)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "what next?"))

	msg := consumeThreadBackfillInbound(t, mb)
	if got := strings.Count(msg.Content, "overlapping message"); got != 1 {
		t.Fatalf("overlapping message count = %d, want 1:\n%s", got, msg.Content)
	}
	assertContainsInOrder(t, msg.Content,
		"[Earlier pending messages - for context]",
		"[summary]: Earlier summary about staging deploy.",
		"OlderUser: older context outside REST window",
		"[Recent Discord channel messages - for context]",
		"Alice: overlapping message",
		"what next?",
	)
}

func TestDiscordThreadBackfillResolvesStarterMessage(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		wantLimit: "25",
		historyJSON: `[
			{"id":"m2","channel_id":"thread-1","content":"follow-up question","author":{"id":"user-2","username":"Bob"}},
			{"id":"starter-stub","channel_id":"thread-1","type":21,"content":"","message_reference":{"channel_id":"parent-1","message_id":"orig-1"}}
		]`,
		singleMessages: map[string]string{
			"/channels/parent-1/messages/orig-1": `{"id":"orig-1","channel_id":"parent-1","content":"Deploy v2.4 failed in eu-west","author":{"id":"user-1","username":"Alice"},"attachments":[{"id":"att-1","filename":"deploy.log","size":10}]}`,
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "please check"))

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"[Discord thread messages before this mention - for context]",
		"[Thread starter] Alice: Deploy v2.4 failed in eu-west [attachment: deploy.log]",
		"Bob: follow-up question",
		"please check",
	)
}

func TestDiscordChannelBackfillRunsWhenRequireMentionDisabled(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"chat","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m1","channel_id":"thread-1","content":"The invoice PDF has wrong VAT","author":{"id":"user-1","username":"Alice"}}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)
	ch.SetRequireMention(false)

	ch.handleMessage(ch.session, &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        "current-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "how do we fix that?",
		Author:    &discordgo.User{ID: "user-2", Username: "Bob"},
		Timestamp: time.Now(),
	}})

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"[Recent Discord channel messages - for context]",
		"Alice: The invoice PDF has wrong VAT",
		"how do we fix that?",
	)
}

func TestDiscordGroupRecordsOtherBotMessagesWithoutTriggeringReply(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        "bot-msg-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "Build failed on main",
		Author:    &discordgo.User{ID: "ci-bot", Username: "GitHubCI", Bot: true},
		Embeds: []*discordgo.MessageEmbed{
			{Title: "Workflow Error", Description: "unit tests exited 1"},
		},
		Timestamp: time.Now(),
	}})

	select {
	case msg := <-func() <-chan bus.InboundMessage {
		out := make(chan bus.InboundMessage, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			if m, ok := mb.ConsumeInbound(ctx); ok {
				out <- m
			}
			close(out)
		}()
		return out
	}():
		if msg.Content != "" {
			t.Fatalf("bot message should not trigger inbound publish, got: %#v", msg)
		}
	}

	entries := ch.GroupHistory().GetEntries("thread-1")
	if len(entries) != 1 {
		t.Fatalf("pending history len = %d, want 1", len(entries))
	}
	if entries[0].Sender != "GitHubCI [bot]" {
		t.Fatalf("entry sender = %q, want GitHubCI [bot]", entries[0].Sender)
	}
	if !strings.Contains(entries[0].Body, "Build failed on main") || !strings.Contains(entries[0].Body, "[Embed: Workflow Error]") {
		t.Fatalf("unexpected bot history body: %q", entries[0].Body)
	}
}

func TestDiscordReplyFetchesMissingReferencedMessage(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"support","type":0}`,
		wantLimit:   "20",
		historyJSON: `[]`,
		singleMessages: map[string]string{
			"/channels/thread-1/messages/ref-1": `{"id":"ref-1","channel_id":"thread-1","content":"","author":{"id":"webhook-1","username":"AlertBot","bot":true},"embeds":[{"title":"DB CPU 98%","description":"Primary instance saturated"}]}`,
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        "current-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "<@bot-1> summarize this",
		Author:    &discordgo.User{ID: "current-user", Username: "Current"},
		Mentions:  []*discordgo.User{{ID: "bot-1"}},
		MessageReference: &discordgo.MessageReference{
			Type:      discordgo.MessageReferenceTypeDefault,
			ChannelID: "thread-1",
			MessageID: "ref-1",
		},
		Timestamp: time.Now(),
	}})

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"[Replying to AlertBot]",
		"[Embed: DB CPU 98%]",
		"Primary instance saturated",
		"[/Replying]",
		"summarize this",
	)
}

func TestDiscordMentionOnlyPromptGetsFallbackText(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","name":"general","type":0}`,
		wantLimit:   "20",
		historyJSON: `[
			{"id":"m1","channel_id":"thread-1","content":"Should we rollback?","author":{"id":"user-1","username":"Alice"}}
		]`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        "current-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "<@!bot-1>",
		Author:    &discordgo.User{ID: "current-user", Username: "Current"},
		Mentions:  []*discordgo.User{{ID: "bot-1"}},
		Timestamp: time.Now(),
	}})

	msg := consumeThreadBackfillInbound(t, mb)
	assertContainsInOrder(t, msg.Content,
		"Alice: Should we rollback?",
		"[mentioned you without additional text — see recent channel context above]",
	)
}

func TestDiscordThreadBackfillDoesNotDuplicatePendingThreadHistory(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		wantLimit: "25",
		historyJSON: `[
			{"id":"prior-1","channel_id":"thread-1","content":"same prior context","author":{"id":"user-1","username":"Alice"},"attachments":[
				{"id":"att-1","filename":"diagram.png","content_type":"image/png","size":4,"url":"__SERVER__/cdn/diagram.png"}
			]}
		]`,
		media: map[string]string{
			"/cdn/diagram.png": "png!",
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        "prior-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "same prior context",
		Author:    &discordgo.User{ID: "user-1", Username: "Alice"},
		Attachments: []*discordgo.MessageAttachment{{
			ID:          "att-1",
			Filename:    "diagram.png",
			ContentType: "image/png",
			Size:        4,
			URL:         server.URL + "/cdn/diagram.png",
		}},
		Timestamp: time.Now(),
	}})
	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "current request"))

	msg := consumeThreadBackfillInbound(t, mb)
	if got := strings.Count(msg.Content, "same prior context"); got != 1 {
		t.Fatalf("prior context count = %d, want 1:\n%s", got, msg.Content)
	}
	if got := len(msg.Media); got != 1 {
		t.Fatalf("media count = %d, want 1: %#v", got, msg.Media)
	}
}

func TestDiscordReplyMetadataBindsReviewedContentAndMedia(t *testing.T) {
	const mediaBody = "png!"
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","type":0}`,
		media: map[string]string{
			"/cdn/review.png": mediaBody,
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	msg := mentionedThreadMessage("approval-1", "duyệt")
	msg.ReferencedMessage = &discordgo.Message{
		ID:        "review-msg-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "Reviewed article",
		Author:    &discordgo.User{ID: "bot-1", Username: "GoClaw", Bot: true},
		Attachments: []*discordgo.MessageAttachment{{
			ID:          "att-1",
			Filename:    "review.png",
			ContentType: "image/png",
			Size:        len(mediaBody),
			URL:         server.URL + "/cdn/review.png",
		}},
	}
	ch.handleMessage(ch.session, msg)

	inbound := consumeThreadBackfillInbound(t, mb)
	if got := inbound.Metadata["current_message"]; got != "duyệt" {
		t.Fatalf("current_message = %q, want duyệt", got)
	}
	if got := inbound.Metadata["reply_to_message_id"]; got != "review-msg-1" {
		t.Fatalf("reply_to_message_id = %q, want review-msg-1", got)
	}
	if got := inbound.Metadata["reply_to_content"]; got != "Reviewed article" {
		t.Fatalf("reply_to_content = %q, want reviewed article", got)
	}
	if got := inbound.Metadata["reply_to_author_id"]; got != "bot-1" {
		t.Fatalf("reply_to_author_id = %q, want bot-1", got)
	}
	if got := inbound.Metadata["channel_bot_user_id"]; got != "bot-1" {
		t.Fatalf("channel_bot_user_id = %q, want bot-1", got)
	}
	if got := inbound.Metadata["approval_sender_allowed"]; got != "true" {
		t.Fatalf("approval_sender_allowed = %q, want true", got)
	}
	if got := inbound.Metadata["reply_to_media_complete"]; got != "true" {
		t.Fatalf("reply_to_media_complete = %q, want true", got)
	}
	if got := inbound.Metadata["reply_to_media_count"]; got != "1" {
		t.Fatalf("reply_to_media_count = %q, want 1", got)
	}
	digest := sha256.Sum256([]byte(mediaBody))
	wantMedia := "review.png=" + hex.EncodeToString(digest[:])
	if got := inbound.Metadata["reply_to_media"]; got != wantMedia {
		t.Fatalf("reply_to_media = %q, want %q", got, wantMedia)
	}
}

func TestDiscordReplyMetadataFailsClosedWhenAttachmentDownloadFails(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","type":0}`,
		media:       map[string]string{},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	msg := mentionedThreadMessage("approval-1", "duyệt")
	msg.ReferencedMessage = &discordgo.Message{
		ID:        "review-msg-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "Reviewed article",
		Author:    &discordgo.User{ID: "bot-1", Username: "GoClaw", Bot: true},
		Attachments: []*discordgo.MessageAttachment{{
			ID:          "att-1",
			Filename:    "missing.png",
			ContentType: "image/png",
			Size:        4,
			URL:         server.URL + "/cdn/missing.png",
		}},
	}
	ch.handleMessage(ch.session, msg)

	inbound := consumeThreadBackfillInbound(t, mb)
	if got := inbound.Metadata["reply_to_media_count"]; got != "1" {
		t.Fatalf("reply_to_media_count = %q, want 1", got)
	}
	if got := inbound.Metadata["reply_to_media_complete"]; got != "false" {
		t.Fatalf("reply_to_media_complete = %q, want false", got)
	}
	if got := inbound.Metadata["reply_to_media"]; got != "" {
		t.Fatalf("reply_to_media = %q, want empty", got)
	}
}

// A message_reference pointing at a bot message in a different channel must not
// produce approval evidence — otherwise an allowlisted approver could "duyệt"
// bot-authored content that was never posted in the review channel.
func TestDiscordCrossChannelReplyWithholdsApprovalEvidence(t *testing.T) {
	const mediaBody = "png!"
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","type":0}`,
		media: map[string]string{
			"/cdn/review.png": mediaBody,
		},
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	msg := mentionedThreadMessage("approval-1", "duyệt")
	msg.ReferencedMessage = &discordgo.Message{
		ID:        "review-msg-1",
		ChannelID: "other-channel-9", // elsewhere, not the channel the reply landed in
		GuildID:   "guild-1",
		Content:   "Reviewed article",
		Author:    &discordgo.User{ID: "bot-1", Username: "GoClaw", Bot: true},
		Attachments: []*discordgo.MessageAttachment{{
			ID:          "att-1",
			Filename:    "review.png",
			ContentType: "image/png",
			Size:        len(mediaBody),
			URL:         server.URL + "/cdn/review.png",
		}},
	}
	ch.handleMessage(ch.session, msg)

	inbound := consumeThreadBackfillInbound(t, mb)
	for _, key := range []string{
		"reply_to_message_id",
		"reply_to_content",
		"reply_to_author_id",
		"reply_to_media",
	} {
		if got := inbound.Metadata[key]; got != "" {
			t.Fatalf("metadata[%q] = %q, want empty for cross-channel reply", key, got)
		}
	}
	if got := inbound.Metadata["reply_to_media_complete"]; got != "false" {
		t.Fatalf("reply_to_media_complete = %q, want false", got)
	}
	if got := inbound.Metadata["reply_to_media_count"]; got != "0" {
		t.Fatalf("reply_to_media_count = %q, want 0", got)
	}
}

// Chat access must not confer publish authority: a sender present in AllowFrom
// but absent from ApprovalAllowFrom may talk to the bot yet never approve a
// public fanpage post.
func TestDiscordChatAllowlistDoesNotGrantApprovalAuthority(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","type":0}`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)
	ch.config.ApprovalAllowFrom = nil // chat-allowlisted only

	msg := mentionedThreadMessage("approval-1", "duyệt")
	msg.ReferencedMessage = &discordgo.Message{
		ID:        "review-msg-1",
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "Reviewed article",
		Author:    &discordgo.User{ID: "bot-1", Username: "GoClaw", Bot: true},
	}
	ch.handleMessage(ch.session, msg)

	inbound := consumeThreadBackfillInbound(t, mb)
	if got := inbound.Metadata["approval_sender_allowed"]; got != "false" {
		t.Fatalf("approval_sender_allowed = %q, want false for chat-only allowlist", got)
	}
	// The reply itself is still delivered normally — only publish authority is withheld.
	if got := inbound.Metadata["reply_to_message_id"]; got != "review-msg-1" {
		t.Fatalf("reply_to_message_id = %q, want review-msg-1", got)
	}
}

func TestDiscordNonReplyMetadataLeavesApprovalFieldsEmpty(t *testing.T) {
	server := newDiscordThreadBackfillServer(t, discordThreadBackfillFixture{
		channelJSON: `{"id":"thread-1","guild_id":"guild-1","type":0}`,
	})
	defer server.Close()
	ch, mb := newThreadBackfillTestChannel(t, server)

	ch.handleMessage(ch.session, mentionedThreadMessage("current-1", "regular request"))
	inbound := consumeThreadBackfillInbound(t, mb)
	for _, key := range []string{"reply_to_message_id", "reply_to_content", "reply_to_media"} {
		if got := inbound.Metadata[key]; got != "" {
			t.Fatalf("metadata[%q] = %q, want empty", key, got)
		}
	}
}

type discordThreadBackfillFixture struct {
	channelJSON    string
	historyStatus  int
	historyJSON    string
	wantBefore     string
	wantLimit      string
	singleMessages map[string]string
	media          map[string]string
	onMediaHit     func(path string)
}

func newDiscordThreadBackfillServer(t *testing.T, fixture discordThreadBackfillFixture) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(nil)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/channels/thread-1":
			body := fixture.channelJSON
			if body == "" {
				body = `{"id":"thread-1","guild_id":"guild-1","type":11,"parent_id":"parent-1"}`
			}
			_, _ = fmt.Fprint(w, body)
		case r.Method == http.MethodGet && fixture.singleMessages != nil && fixture.singleMessages[r.URL.Path] != "":
			_, _ = fmt.Fprint(w, fixture.singleMessages[r.URL.Path])
		case r.Method == http.MethodGet && r.URL.Path == "/channels/thread-1/messages":
			gotBefore := r.URL.Query().Get("before")
			if fixture.wantBefore != "" && gotBefore != fixture.wantBefore {
				t.Fatalf("before query = %q, want %s", gotBefore, fixture.wantBefore)
			}
			if gotBefore == "" {
				t.Fatal("before query must not be empty")
			}
			if fixture.wantLimit != "" {
				if got := r.URL.Query().Get("limit"); got != fixture.wantLimit {
					t.Fatalf("limit query = %q, want %s", got, fixture.wantLimit)
				}
			}
			status := fixture.historyStatus
			if status == 0 {
				status = http.StatusOK
			}
			w.WriteHeader(status)
			rawHistory := fixture.historyJSON
			if rawHistory == "" {
				rawHistory = "[]"
			}
			body := strings.ReplaceAll(rawHistory, "__SERVER__", server.URL)
			_, _ = fmt.Fprint(w, body)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/thread-1/typing":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/channels/thread-1/messages":
			_, _ = fmt.Fprint(w, `{"id":"placeholder-1","channel_id":"thread-1","content":"Thinking..."}`)
		case r.Method == http.MethodGet && fixture.media != nil:
			if body, ok := fixture.media[r.URL.Path]; ok {
				if fixture.onMediaHit != nil {
					fixture.onMediaHit(r.URL.Path)
				}
				if strings.HasSuffix(r.URL.Path, ".png") {
					w.Header().Set("Content-Type", "image/png")
				}
				_, _ = fmt.Fprint(w, body)
				return
			}
			http.NotFound(w, r)
		default:
			t.Fatalf("unexpected Discord test request: %s %s", r.Method, r.URL.String())
		}
	})
	server.Config.Handler = handler
	return server
}

func newThreadBackfillTestChannel(t *testing.T, server *httptest.Server) (*Channel, *bus.MessageBus) {
	t.Helper()
	prevEndpointChannels := discordgo.EndpointChannels
	discordgo.EndpointChannels = server.URL + "/channels/"
	t.Cleanup(func() {
		discordgo.EndpointChannels = prevEndpointChannels
	})

	session, err := discordgo.New("Bot test-token")
	if err != nil {
		t.Fatalf("discordgo.New() error = %v", err)
	}
	session.Client = server.Client()

	mb := bus.New()
	ch := &Channel{
		BaseChannel: channels.NewBaseChannel(channels.TypeDiscord, mb, nil),
		session:     session,
		botUserID:   "bot-1",
		config: config.DiscordConfig{
			GroupPolicy:       "open",
			AllowFrom:         config.FlexibleStringSlice{"current-user"},
			ApprovalAllowFrom: config.FlexibleStringSlice{"current-user"},
			MediaMaxBytes:     8 * 1024 * 1024,
		},
	}
	ch.SetRequireMention(true)
	ch.SetGroupHistory(channels.MakeHistory(channels.TypeDiscord, nil, ch.TenantID()))
	ch.SetHistoryLimit(channels.DefaultGroupHistoryLimit)
	ch.SetRunning(true)
	return ch, mb
}

func mentionedThreadMessage(id, content string) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID:        id,
		ChannelID: "thread-1",
		GuildID:   "guild-1",
		Content:   "<@bot-1> " + content,
		Author:    &discordgo.User{ID: "current-user", Username: "Current"},
		Mentions:  []*discordgo.User{{ID: "bot-1"}},
		Timestamp: time.Now(),
	}}
}

func consumeThreadBackfillInbound(t *testing.T, mb *bus.MessageBus) bus.InboundMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	msg, ok := mb.ConsumeInbound(ctx)
	if !ok {
		t.Fatal("timed out waiting for inbound message")
	}
	return msg
}

func assertContainsInOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	offset := 0
	for _, part := range parts {
		idx := strings.Index(text[offset:], part)
		if idx < 0 {
			t.Fatalf("content missing %q after offset %d:\n%s", part, offset, text)
		}
		offset += idx + len(part)
	}
}
