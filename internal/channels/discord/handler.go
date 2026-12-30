package discord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/nextlevelbuilder/goclaw/internal/audio"
	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/channels/media"
	"github.com/nextlevelbuilder/goclaw/internal/channels/typing"
	"github.com/nextlevelbuilder/goclaw/internal/store"
	"github.com/nextlevelbuilder/goclaw/internal/tools"
)

// handleMessage processes incoming Discord messages.
func (c *Channel) handleMessage(_ *discordgo.Session, m *discordgo.MessageCreate) {
	ctx := context.Background()
	ctx = store.WithTenantID(ctx, c.TenantID())
	// Ignore bot's own messages
	if m.Author == nil || m.Author.ID == c.botUserID {
		return
	}

	// Record other bots/webhooks into pending group history (read-only), then skip reply.
	if m.Author.Bot {
		c.recordBotMessageToHistory(ctx, m)
		return
	}

	senderID := m.Author.ID
	senderName := resolveDisplayName(m)

	channelID := m.ChannelID
	isDM := m.GuildID == ""

	// DM/Group policy check
	peerKind := "group"
	if isDM {
		peerKind = "direct"
	}

	// Pre-compute mention flag for groups so policy gating can suppress
	// pairing replies when the bot was not addressed.
	mentioned := false
	if !isDM {
		for _, u := range m.Mentions {
			if u.ID == c.botUserID {
				mentioned = true
				break
			}
		}
		if !mentioned && m.ReferencedMessage != nil &&
			m.ReferencedMessage.Author != nil &&
			m.ReferencedMessage.Author.ID == c.botUserID {
			mentioned = true
		}
	}

	// A bare "duyệt" is not addressed to the bot under require_mention, so it
	// has to be bound before the mention gate below records it as history.
	if !isDM {
		draft, handled := c.resolveImplicitApproval(m)
		if handled {
			return
		}
		if draft != nil {
			m.ReferencedMessage = draft
			mentioned = true
		}
	}

	if isDM {
		if !c.checkDMPolicy(ctx, senderID, channelID) {
			return
		}
	} else {
		if !c.checkGroupPolicy(ctx, senderID, channelID, mentioned) {
			slog.Debug("discord group message rejected by policy",
				"user_id", senderID,
				"username", senderName,
			)
			return
		}
	}

	// Handle bot commands (writer management, etc.) before further processing.
	if c.tryHandleCommand(m) {
		return
	}

	// Build content including resolved mentions, embeds, and forwarded snapshots.
	content := extractDiscordMessageContent(m.Message, c.botUserID)
	currentContent := strings.TrimSpace(m.Content)
	replyToMessageID := ""
	replyToContent := ""
	replyToMedia := ""
	replyToMediaCount := 0
	replyToMediaComplete := false
	replyToAuthorID := ""

	// Resolve reply target: use gateway payload when available, otherwise fetch via REST.
	refMsg := m.ReferencedMessage
	if refMsg == nil && m.MessageReference != nil &&
		m.MessageReference.Type == discordgo.MessageReferenceTypeDefault &&
		m.MessageReference.MessageID != "" && c.session != nil {
		refChannelID := m.MessageReference.ChannelID
		if refChannelID == "" {
			refChannelID = m.ChannelID
		}
		fetchCtx, cancel := context.WithTimeout(ctx, discordChannelLookupTO)
		fetched, fetchErr := c.session.ChannelMessage(refChannelID, m.MessageReference.MessageID, discordgo.WithContext(fetchCtx))
		cancel()
		if fetchErr != nil {
			slog.Debug("discord: referenced message lookup failed",
				"channel_id", refChannelID, "message_id", m.MessageReference.MessageID, "error", fetchErr)
		} else {
			refMsg = fetched
		}
	}

	// Approval provenance is only trustworthy when the quoted message lives in
	// the same channel as the reply. Channel IDs are globally unique snowflakes,
	// so this also pins the guild. Without it a cross-channel message_reference
	// would let an allowlisted approver "duyệt" bot-authored content that was
	// never posted in the review channel. Reply context for the LLM is still
	// built either way — only the approval-evidence fields are withheld.
	replySameChannel := refMsg != nil && refMsg.ChannelID == m.ChannelID

	// Build reply context if replying to another message.
	if refMsg != nil {
		if replySameChannel {
			replyToMessageID = refMsg.ID
			replyToContent = refMsg.Content
			replyToMediaCount = len(refMsg.Attachments)
			replyToMediaComplete = replyToMediaCount == 0
		} else {
			slog.Warn("security.discord_cross_channel_reply",
				"reply_channel_id", m.ChannelID,
				"referenced_channel_id", refMsg.ChannelID,
			)
		}
		if replySameChannel && refMsg.Author != nil {
			replyToAuthorID = refMsg.Author.ID
		}
		author := discordHistoryAuthorName(refMsg)
		body := channels.Truncate(extractDiscordMessageContent(refMsg, ""), 500)
		if body == "" && len(refMsg.Attachments) > 0 {
			body = formatAttachmentNotes(refMsg.Attachments)
		}
		if body != "" {
			replyCtx := fmt.Sprintf("[Replying to %s]\n%s\n[/Replying]", author, body)
			if content != "" {
				content = replyCtx + "\n\n" + content
			} else {
				content = replyCtx
			}
		}
	}

	// Resolve media attachments (download files, classify types)
	maxBytes := c.config.MediaMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMediaMaxBytes
	}
	mediaList := resolveMedia(m.Attachments, maxBytes)

	// Download media from replied-to message and merge (reply first, current second).
	if refMsg != nil && len(refMsg.Attachments) > 0 {
		replyMedia := resolveMedia(refMsg.Attachments, maxBytes)
		if replySameChannel {
			mediaDigests := make([]string, 0, len(replyMedia))
			replyToMediaComplete = len(replyMedia) == replyToMediaCount
			for i := range replyMedia {
				if digest, err := hashDiscordMediaFile(replyMedia[i].FilePath); err == nil {
					mediaDigests = append(mediaDigests, replyMedia[i].FileName+"="+digest)
				} else {
					replyToMediaComplete = false
					slog.Warn("discord: failed to hash replied media", "file", replyMedia[i].FileName, "error", err)
				}
			}
			if len(mediaDigests) != replyToMediaCount {
				replyToMediaComplete = false
			}
			replyToMedia = strings.Join(mediaDigests, "\n")
		}
		for i := range replyMedia {
			replyMedia[i].FromReply = true
		}
		mediaList = append(replyMedia, mediaList...)
	}

	// Process media: STT, document extraction, build tags
	var mediaFiles []bus.MediaFile
	if len(mediaList) > 0 {
		preserveApprovedReplyBytes := replySameChannel &&
			replyToAuthorID == c.botUserID &&
			c.isExplicitApprovalSender(senderID)
		var extraContent string
		for i := range mediaList {
			mi := &mediaList[i]

			switch mi.Type {
			case media.TypeAudio, media.TypeVoice:
				var transcript string
				var sttErr error
				if c.audioMgr != nil {
					sttCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					res, err := c.audioMgr.Transcribe(sttCtx, audio.STTInput{FilePath: mi.FilePath, MimeType: "audio/ogg"}, audio.STTOptions{})
					cancel()
					if err == nil && res != nil {
						transcript = res.Text
					} else {
						sttErr = err
					}
				}
				if sttErr != nil {
					slog.Warn("discord: STT transcription failed",
						"type", mi.Type, "error", sttErr,
					)
				} else {
					mi.Transcript = transcript
				}

			case media.TypeDocument:
				if mi.FileName != "" && mi.FilePath != "" {
					docContent, err := media.ExtractDocumentContent(mi.FilePath, mi.FileName)
					if err != nil {
						slog.Warn("discord: document extraction failed", "file", mi.FileName, "error", err)
					} else if docContent != "" {
						extraContent += "\n\n" + docContent
					}
				}
			}

			if mi.FilePath != "" {
				mediaFiles = append(mediaFiles, bus.MediaFile{
					Path:          mi.FilePath,
					MimeType:      mi.ContentType,
					Filename:      mi.FileName,
					PreserveBytes: mi.FromReply && preserveApprovedReplyBytes,
				})
			}
		}

		// Build media tags AFTER processing so transcript fields are populated.
		mediaTags := media.BuildMediaTags(mediaList)
		if mediaTags != "" {
			if content != "" {
				content = mediaTags + "\n\n" + content
			} else {
				content = mediaTags
			}
		}

		if extraContent != "" {
			content += extraContent
		}
	}

	if content == "" {
		content = "[empty message]"
	}

	// Mention gating: in groups, only respond when bot is @mentioned (default true).
	// When not mentioned, record message to pending history for later context.
	// `mentioned` was pre-computed above for policy gating.
	if peerKind == "group" && c.RequireMention() {
		if !mentioned {
			// Collect media file paths for group history context.
			var mediaPaths []string
			for _, mf := range mediaFiles {
				if mf.Path != "" {
					mediaPaths = append(mediaPaths, mf.Path)
				}
			}
			c.GroupHistory().Record(channelID, channels.HistoryEntry{
				Sender:    senderName,
				SenderID:  senderID,
				Body:      content,
				Media:     mediaPaths,
				Timestamp: m.Timestamp,
				MessageID: m.ID,
			}, c.HistoryLimit())

			// Collect contact even when bot is not mentioned (cache prevents DB spam).
			if cc := c.ContactCollector(); cc != nil {
				cc.EnsureContact(ctx, c.Type(), c.Name(), senderID, senderID, senderName, m.Author.Username, "group", "user", "", "")
			}

			slog.Debug("discord group message recorded (no mention)",
				"channel_id", channelID,
				"user_id", senderID,
				"username", senderName,
			)
			return
		}
	}

	slog.Debug("discord message received",
		"sender_id", senderID,
		"channel_id", channelID,
		"is_dm", isDM,
		"preview", channels.Truncate(content, 50),
	)

	// Send typing indicator with keepalive + TTL safety net.
	// Discord typing expires after 10s, so keepalive every 9s.
	// TTL auto-stops after 60s to prevent stuck indicators.
	typingCtrl := typing.New(typing.Options{
		MaxDuration:       60 * time.Second,
		KeepaliveInterval: 9 * time.Second,
		StartFn: func() error {
			return c.session.ChannelTyping(channelID)
		},
	})
	// Stop previous typing controller for this channel (if any)
	if prev, ok := c.typingCtrls.Load(channelID); ok {
		prev.(*typing.Controller).Stop()
	}
	c.typingCtrls.Store(channelID, typingCtrl)
	typingCtrl.Start()

	// Send placeholder "Thinking..." message.
	// Key by inbound message ID (not channel ID) to avoid race conditions
	// when multiple messages arrive in the same channel concurrently.
	placeholder, err := c.session.ChannelMessageSend(channelID, "Thinking...")
	if err == nil {
		c.placeholders.Store(m.ID, placeholder.ID)
	}

	// Strip bot @mention from content — it's just the trigger, not meaningful.
	content = stripBotMention(content, c.botUserID)
	currentContent = stripBotMention(currentContent, c.botUserID)
	if content == "" {
		if peerKind == "group" {
			content = "[mentioned you without additional text — see recent channel context above]"
		} else {
			content = "[empty message]"
		}
	}

	backfill := channelBackfillResult{}
	if peerKind == "group" && c.HistoryLimit() > 0 {
		backfill = c.backfillChannelHistory(ctx, m, maxBytes)
		if len(backfill.Media) > 0 {
			mediaFiles = append(backfill.Media, mediaFiles...)
		}
	}

	// Build final content with group context.
	finalContent := content
	if peerKind == "group" {
		annotated := fmt.Sprintf("[From: %s (<@%s>)]\n%s", senderName, senderID, content)
		if backfill.Succeeded {
			var parts []string
			if gh := c.GroupHistory(); gh != nil {
				if older := buildUnseenPendingContext(gh.GetEntries(channelID), backfill.SeenIDs); older != "" {
					parts = append(parts, older)
				}
			}
			if backfill.Context != "" {
				parts = append(parts, backfill.Context)
			}
			parts = append(parts, annotated)
			finalContent = strings.Join(parts, "\n\n")
		} else if c.HistoryLimit() > 0 {
			finalContent = c.GroupHistory().BuildContext(channelID, annotated, c.HistoryLimit())
			// Collect media from pending history entries (sent before this message).
			// Original filename not retained by CollectMedia; use disk basename so
			// persistMedia's sanitizer gets a meaningful stem instead of UUID fallback.
			histMediaPaths := c.GroupHistory().CollectMedia(channelID)
			for _, p := range histMediaPaths {
				mediaFiles = append(mediaFiles, bus.MediaFile{Path: p, Filename: filepath.Base(p)})
			}
		} else {
			finalContent = annotated
		}
	}

	metadata := map[string]string{
		"message_id":              m.ID,
		"current_message":         currentContent,
		"reply_to_message_id":     replyToMessageID,
		"reply_to_content":        replyToContent,
		"reply_to_media":          replyToMedia,
		"reply_to_media_count":    strconv.Itoa(replyToMediaCount),
		"reply_to_media_complete": strconv.FormatBool(replyToMediaComplete),
		"reply_to_author_id":      replyToAuthorID,
		"channel_bot_user_id":     c.botUserID,
		"approval_sender_allowed": strconv.FormatBool(c.isExplicitApprovalSender(senderID)),
		"approval_publish_target": c.approvalPublishTarget(channelID),
		"user_id":                 senderID,
		"username":                m.Author.Username,
		"display_name":            channels.SanitizeDisplayName(senderName),
		"guild_id":                m.GuildID,
		"channel_id":              channelID,
		"is_dm":                   fmt.Sprintf("%t", isDM),
		"placeholder_key":         m.ID, // keyed by inbound message ID for placeholder lookup
	}
	if !isDM {
		title := ""
		if backfill.Channel != nil && backfill.Channel.Name != "" {
			title = channels.SanitizeDisplayName(backfill.Channel.Name)
		}
		if title == "" {
			title = c.resolveCachedChannelTitle(channelID)
		}
		if title != "" {
			metadata[tools.MetaChatTitle] = title
		}
	}

	// Voice agent routing
	targetAgentID := c.AgentID()
	if c.config.VoiceAgentID != "" {
		for _, mi := range mediaList {
			if mi.Type == media.TypeAudio || mi.Type == media.TypeVoice {
				targetAgentID = c.config.VoiceAgentID
				slog.Debug("discord: routing voice inbound to speaking agent",
					"agent_id", targetAgentID, "media_type", mi.Type,
				)
				break
			}
		}
	}

	// Collect contact for processed messages (DM + group-mentioned).
	if cc := c.ContactCollector(); cc != nil {
		cc.EnsureContact(ctx, c.Type(), c.Name(), senderID, senderID, senderName, m.Author.Username, peerKind, "user", "", "")
	}

	// Publish directly to bus (to preserve MediaFile MIME types)
	c.Bus().PublishInbound(bus.InboundMessage{
		Channel:  c.Name(),
		SenderID: senderID,
		ChatID:   channelID,
		Content:  finalContent,
		Media:    mediaFiles,
		PeerKind: peerKind,
		UserID:   senderID,
		AgentID:  targetAgentID,
		TenantID: c.TenantID(),
		Metadata: metadata,
	})

	// Clear pending history after sending to agent.
	if peerKind == "group" {
		c.GroupHistory().Clear(channelID)
	}
}

// approvalPublishTarget returns the publish target this instance binds to a
// chat: "reels" for a configured Reels review channel, "" otherwise. It comes
// from the channel instance config, never from the model, so the message tool
// can tell which destination an approval in this chat may reach.
func (c *Channel) approvalPublishTarget(chatID string) string {
	if c.isReelsReviewChat(chatID) {
		return "reels"
	}
	return ""
}

// ErrorNoticeLocale returns the locale of the notice posted when a run fails,
// or "" when this instance keeps failures silent (the default).
func (c *Channel) ErrorNoticeLocale() string {
	return channels.ResolveErrorNoticeLocale(c.config.ErrorNotice)
}

// IsReelsReviewChat reports whether this instance lists chatID as a Reels
// review chat (the only place a master-mode Reels draft may be sent).
func (c *Channel) IsReelsReviewChat(chatID string) bool { return c.isReelsReviewChat(chatID) }

func (c *Channel) isReelsReviewChat(chatID string) bool {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return false
	}
	for _, id := range c.config.ReelsReviewChatIDs {
		if strings.TrimSpace(id) == chatID {
			return true
		}
	}
	return false
}

// isExplicitApprovalSender reports whether the sender may approve irreversible
// outward-facing actions (public fanpage publishing). It reads the dedicated
// approval_allow_from list, never the general allow_from chat allowlist —
// being able to talk to the bot must not confer publish authority. An empty
// list denies everyone, so the capability is opt-in per deployment.
func (c *Channel) isExplicitApprovalSender(senderID string) bool {
	senderID = strings.TrimSpace(senderID)
	if senderID == "" {
		return false
	}
	for _, allowed := range c.config.ApprovalAllowFrom {
		if strings.TrimSpace(allowed) == senderID {
			return true
		}
	}
	return false
}

func hashDiscordMediaFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// checkGroupPolicy evaluates the group policy for a sender, with pairing support.
// When RequireMention is enabled, pairing replies only fire if the bot was
// explicitly addressed — otherwise the bot stays silent in the channel.
func (c *Channel) checkGroupPolicy(ctx context.Context, senderID, channelID string, mentioned bool) bool {
	result := c.CheckGroupPolicy(ctx, senderID, channelID, c.config.GroupPolicy)
	switch result {
	case channels.PolicyAllow:
		return true
	case channels.PolicyNeedsPairing:
		if c.RequireMention() && !mentioned {
			return false
		}
		groupSenderID := fmt.Sprintf("group:%s", channelID)
		c.sendPairingReply(ctx, groupSenderID, channelID)
		return false
	default:
		return false
	}
}

// checkDMPolicy evaluates the DM policy for a sender, handling pairing flow.
func (c *Channel) checkDMPolicy(ctx context.Context, senderID, channelID string) bool {
	result := c.CheckDMPolicy(ctx, senderID, c.config.DMPolicy)
	switch result {
	case channels.PolicyAllow:
		return true
	case channels.PolicyNeedsPairing:
		c.sendPairingReply(ctx, senderID, channelID)
		return false
	default:
		slog.Debug("discord DM rejected by policy", "sender_id", senderID, "policy", c.config.DMPolicy)
		return false
	}
}

// sendPairingReply sends a pairing code to the user via DM.
func (c *Channel) sendPairingReply(ctx context.Context, senderID, channelID string) {
	ps := c.PairingService()
	if ps == nil {
		return
	}

	if !c.CanSendPairingNotif(senderID, pairingDebounceTime) {
		return
	}

	code, err := ps.RequestPairing(ctx, senderID, c.Name(), channelID, "default", nil)
	if err != nil {
		slog.Debug("discord pairing request failed", "sender_id", senderID, "error", err)
		return
	}

	replyText := fmt.Sprintf(
		"GoClaw: access not configured.\n\nYour Discord user ID: %s\n\nPairing code: %s\n\nAsk the bot owner to approve with:\n  goclaw pairing approve %s",
		senderID, code, code,
	)

	if _, err := c.session.ChannelMessageSend(channelID, replyText); err != nil {
		slog.Warn("failed to send discord pairing reply", "error", err)
	} else {
		c.MarkPairingNotifSent(senderID)
		slog.Info("discord pairing reply sent", "sender_id", senderID, "code", code)
	}
}

// resolveDisplayName returns the best available display name for a Discord message author.
// Priority: server nickname > global display name > username.
func resolveDisplayName(m *discordgo.MessageCreate) string {
	if m.Member != nil && m.Member.Nick != "" {
		return m.Member.Nick
	}
	if m.Author.GlobalName != "" {
		return m.Author.GlobalName
	}
	return m.Author.Username
}

// recordBotMessageToHistory captures messages from other bots or webhooks into
// pending group history without sending pairing replies or triggering an agent turn.
func (c *Channel) recordBotMessageToHistory(ctx context.Context, m *discordgo.MessageCreate) {
	if c == nil || c.BaseChannel == nil || m == nil || m.Message == nil || m.Author == nil {
		return
	}
	if m.GuildID == "" || c.HistoryLimit() <= 0 || c.GroupHistory() == nil {
		return
	}
	if c.CheckGroupPolicy(ctx, m.Author.ID, m.ChannelID, c.config.GroupPolicy) != channels.PolicyAllow {
		return
	}
	body := extractDiscordMessageContent(m.Message, "")
	if notes := formatAttachmentNotes(m.Attachments); notes != "" {
		if body != "" {
			body += " " + notes
		} else {
			body = notes
		}
	}
	if body == "" {
		return
	}
	c.GroupHistory().Record(m.ChannelID, channels.HistoryEntry{
		Sender:    resolveDisplayName(m) + " [bot]",
		SenderID:  m.Author.ID,
		Body:      body,
		Timestamp: m.Timestamp,
		MessageID: m.ID,
	}, c.HistoryLimit())
}

func (c *Channel) resolveCachedChannelTitle(channelID string) string {
	if c == nil || c.session == nil || channelID == "" {
		return ""
	}
	if c.session.State != nil {
		if ch, err := c.session.State.Channel(channelID); err == nil && ch != nil {
			return channels.SanitizeDisplayName(ch.Name)
		}
	}
	if ch := c.cachedChannelInfo(channelID); ch != nil {
		return channels.SanitizeDisplayName(ch.Name)
	}
	return ""
}
