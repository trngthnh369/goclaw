package discord

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/nextlevelbuilder/goclaw/internal/bus"
	"github.com/nextlevelbuilder/goclaw/internal/channels"
	"github.com/nextlevelbuilder/goclaw/internal/channels/media"
)

const (
	discordThreadHistoryLimit        = 25
	discordChannelHistoryLimit       = 20
	discordThreadHistoryMaxBytes     = 5 * 1024 * 1024
	discordThreadHistoryMaxFiles     = 15
	discordChannelHistoryMaxFiles    = 5
	discordThreadHistoryTimeout      = 30 * time.Second
	discordHistoryRESTTimeout        = 10 * time.Second
	discordHistoryMaxChars           = 12000
	discordHistoryMsgMaxChars        = 1000
	discordHistoryBotMsgMaxChars     = 400
	discordThreadHistoryContextHead  = "[Discord thread messages before this mention - for context]"
	discordChannelHistoryContextHead = "[Recent Discord channel messages - for context]"
)

type channelBackfillResult struct {
	Context   string
	Media     []bus.MediaFile
	SeenIDs   map[string]struct{}
	Channel   *discordgo.Channel
	IsThread  bool
	Succeeded bool // true when ChannelMessages REST call succeeded
}

type threadHistoryAttachment struct {
	File bus.MediaFile
	Tag  string
}

func (c *Channel) backfillChannelHistory(ctx context.Context, m *discordgo.MessageCreate, maxBytes int64) channelBackfillResult {
	if c == nil || c.session == nil || m == nil || m.Message == nil || m.ChannelID == "" || m.ID == "" || m.GuildID == "" || c.HistoryLimit() <= 0 {
		return channelBackfillResult{}
	}

	ctx, cancel := context.WithTimeout(ctx, discordThreadHistoryTimeout)
	defer cancel()

	ch := c.resolveChannelInfo(ctx, m.ChannelID)
	isThread := ch != nil && ch.IsThread()

	fetchLimit := discordChannelHistoryLimit
	maxFiles := discordChannelHistoryMaxFiles
	if isThread {
		fetchLimit = discordThreadHistoryLimit
		maxFiles = discordThreadHistoryMaxFiles
	}
	if hl := c.HistoryLimit(); hl > 0 && hl < fetchLimit {
		fetchLimit = hl
	}

	messages, err := c.session.ChannelMessages(
		m.ChannelID,
		fetchLimit,
		m.ID,
		"",
		"",
		discordgo.WithContext(ctx),
	)
	if err != nil {
		slog.Warn("discord: channel history backfill failed",
			"channel_id", m.ChannelID, "message_id", m.ID, "is_thread", isThread, "error", err)
		return channelBackfillResult{Channel: ch, IsThread: isThread, Succeeded: false}
	}

	res := channelBackfillResult{
		SeenIDs:   make(map[string]struct{}, len(messages)),
		Channel:   ch,
		IsThread:  isThread,
		Succeeded: true,
	}
	if len(messages) == 0 {
		return res
	}
	if maxBytes <= 0 || maxBytes > discordThreadHistoryMaxBytes {
		maxBytes = discordThreadHistoryMaxBytes
	}

	// messages is ordered newest-to-oldest (0 is newest).
	// Find the most recent substantive message sent by this bot so older
	// attachments are referenced by filename instead of re-downloaded.
	lastBotIdx := -1
	for i, hm := range messages {
		if hm == nil || hm.Author == nil || hm.Author.ID != c.botUserID {
			continue
		}
		trimmed := strings.TrimSpace(hm.Content)
		if trimmed == "" || trimmed == "Thinking..." {
			continue
		}
		lastBotIdx = i
		break
	}

	var entries []string
	var starterLine string
	var mediaFiles []bus.MediaFile

	for i := len(messages) - 1; i >= 0; i-- {
		hm := messages[i]
		if hm == nil || hm.ID == m.ID {
			continue
		}
		res.SeenIDs[hm.ID] = struct{}{}

		if hm.Type == discordgo.MessageTypeThreadStarterMessage {
			starter := c.resolveThreadStarterMessage(ctx, hm)
			if starter != nil {
				starterBody := extractDiscordMessageContent(starter, "")
				if notes := formatAttachmentNotes(starter.Attachments); notes != "" {
					if starterBody != "" {
						starterBody += " " + notes
					} else {
						starterBody = notes
					}
				}
				if starterBody != "" {
					starterLine = fmt.Sprintf("[Thread starter] %s: %s",
						discordHistoryAuthorName(starter),
						channels.Truncate(starterBody, discordHistoryMsgMaxChars))
					entries = append(entries, starterLine)
				}
			}
			continue
		}

		if hm.Author == nil {
			continue
		}

		tsPrefix := ""
		if !hm.Timestamp.IsZero() {
			tsPrefix = fmt.Sprintf("[%s] ", hm.Timestamp.Format("15:04"))
		}

		if hm.Author.ID == c.botUserID {
			body := extractDiscordMessageContent(hm, "")
			if body == "" || body == "Thinking..." {
				continue
			}
			entries = append(entries, fmt.Sprintf("%sYou (bot): %s",
				tsPrefix, channels.Truncate(body, discordHistoryBotMsgMaxChars)))
			continue
		}

		author := discordHistoryAuthorName(hm)
		if hm.Author.Bot {
			author += " [bot]"
		}

		body := extractDiscordMessageContent(hm, "")
		if hm.ReferencedMessage != nil {
			refAuthor := discordHistoryAuthorName(hm.ReferencedMessage)
			refSnippet := channels.Truncate(extractDiscordMessageContent(hm.ReferencedMessage, ""), 120)
			if refSnippet != "" {
				replyPrefix := fmt.Sprintf("(replying to %s: %q) ", refAuthor, refSnippet)
				if body != "" {
					body = replyPrefix + body
				} else {
					body = replyPrefix + "[message]"
				}
			}
		}

		isUnseen := lastBotIdx == -1 || i < lastBotIdx
		var attachmentNotes string
		var downloaded []threadHistoryAttachment
		if len(hm.Attachments) > 0 {
			if isUnseen && len(mediaFiles) < maxFiles {
				downloaded = c.resolveThreadHistoryAttachments(ctx, hm.Attachments, maxBytes, maxFiles-len(mediaFiles))
			} else {
				attachmentNotes = formatAttachmentNotes(hm.Attachments)
			}
		}

		if body != "" {
			line := fmt.Sprintf("%s%s: %s", tsPrefix, author, channels.Truncate(body, discordHistoryMsgMaxChars))
			if attachmentNotes != "" {
				line += " " + attachmentNotes
			}
			entries = append(entries, line)
		} else if attachmentNotes != "" {
			entries = append(entries, fmt.Sprintf("%s%s: %s", tsPrefix, author, attachmentNotes))
		}

		for _, attachment := range downloaded {
			if attachment.Tag != "" {
				entries = append(entries, attachment.Tag)
			}
			mediaFiles = append(mediaFiles, attachment.File)
		}
	}

	if len(entries) == 0 && len(mediaFiles) == 0 {
		return res
	}

	kept := trimHistoryLinesToBudget(entries, starterLine, discordHistoryMaxChars)
	res.Media = mediaFiles
	if len(kept) > 0 {
		head := discordChannelHistoryContextHead
		if isThread {
			head = discordThreadHistoryContextHead
		}
		headerLines := []string{head}
		if ch != nil {
			if topic := strings.TrimSpace(ch.Topic); topic != "" {
				headerLines = append(headerLines, fmt.Sprintf("[Channel topic: %s]", channels.Truncate(topic, 300)))
			}
		}
		res.Context = strings.Join(append(headerLines, kept...), "\n")
	}
	return res
}

func (c *Channel) resolveThreadStarterMessage(ctx context.Context, hm *discordgo.Message) *discordgo.Message {
	if hm == nil {
		return nil
	}
	if hm.ReferencedMessage != nil {
		return hm.ReferencedMessage
	}
	if hm.MessageReference == nil || hm.MessageReference.ChannelID == "" || hm.MessageReference.MessageID == "" {
		return nil
	}
	fetchCtx, cancel := context.WithTimeout(ctx, discordHistoryRESTTimeout)
	defer cancel()
	starter, err := c.session.ChannelMessage(
		hm.MessageReference.ChannelID,
		hm.MessageReference.MessageID,
		discordgo.WithContext(fetchCtx),
	)
	if err != nil {
		slog.Debug("discord: thread starter lookup failed",
			"channel_id", hm.MessageReference.ChannelID,
			"message_id", hm.MessageReference.MessageID,
			"error", err)
		return nil
	}
	return starter
}

// resolveChannelInfo fetches channel metadata using discordgo state, a bounded TTL cache,
// and finally a REST lookup.
func (c *Channel) resolveChannelInfo(ctx context.Context, channelID string) *discordgo.Channel {
	if c == nil || c.session == nil || channelID == "" {
		return nil
	}
	if c.session.State != nil {
		if ch, err := c.session.State.Channel(channelID); err == nil && ch != nil {
			return ch
		}
	}
	if ch := c.cachedChannelInfo(channelID); ch != nil {
		return ch
	}

	lookupCtx, cancel := context.WithTimeout(ctx, discordChannelLookupTO)
	defer cancel()
	ch, err := c.session.Channel(channelID, discordgo.WithContext(lookupCtx))
	if err != nil {
		slog.Debug("discord: channel info lookup failed", "channel_id", channelID, "error", err)
		return nil
	}
	if ch != nil {
		c.storeChannelInfo(channelID, ch)
	}
	return ch
}

func (c *Channel) cachedChannelInfo(channelID string) *discordgo.Channel {
	c.channelCacheMu.RLock()
	defer c.channelCacheMu.RUnlock()
	if c.channelCache == nil {
		return nil
	}
	entry, ok := c.channelCache[channelID]
	if !ok || time.Since(entry.fetchedAt) >= discordChannelCacheTTL {
		return nil
	}
	return entry.channel
}

func (c *Channel) storeChannelInfo(channelID string, ch *discordgo.Channel) {
	c.channelCacheMu.Lock()
	defer c.channelCacheMu.Unlock()
	if c.channelCache == nil {
		c.channelCache = make(map[string]cachedChannelInfo)
	}
	if len(c.channelCache) >= discordChannelCacheMax {
		now := time.Now()
		for k, v := range c.channelCache {
			if now.Sub(v.fetchedAt) >= discordChannelCacheTTL {
				delete(c.channelCache, k)
			}
		}
		if len(c.channelCache) >= discordChannelCacheMax {
			c.channelCache = make(map[string]cachedChannelInfo)
		}
	}
	c.channelCache[channelID] = cachedChannelInfo{
		channel:   ch,
		fetchedAt: time.Now(),
	}
}

func trimHistoryLinesToBudget(lines []string, pinnedLine string, maxChars int) []string {
	if len(lines) == 0 || maxChars <= 0 {
		return lines
	}
	total := 0
	for _, line := range lines {
		total += len(line) + 1
	}
	if total <= maxChars {
		return lines
	}

	remainingBudget := maxChars
	hasPinned := pinnedLine != ""
	if hasPinned {
		remainingBudget -= len(pinnedLine) + 1
	}

	var tail []string
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if hasPinned && line == pinnedLine {
			continue
		}
		cost := len(line) + 1
		if len(tail) > 0 && used+cost > remainingBudget {
			break
		}
		if len(tail) == 0 && remainingBudget > 0 && cost > remainingBudget {
			tail = append(tail, channels.Truncate(line, remainingBudget))
			break
		}
		if remainingBudget <= 0 {
			break
		}
		tail = append(tail, line)
		used += cost
	}

	// Reverse tail back into chronological order.
	for l, r := 0, len(tail)-1; l < r; l, r = l+1, r-1 {
		tail[l], tail[r] = tail[r], tail[l]
	}

	if hasPinned {
		out := make([]string, 0, 1+len(tail))
		out = append(out, pinnedLine)
		out = append(out, tail...)
		return out
	}
	return tail
}

func buildUnseenPendingContext(entries []channels.HistoryEntry, seenIDs map[string]struct{}) string {
	if len(entries) == 0 {
		return ""
	}
	var lines []string
	for _, e := range entries {
		if e.MessageID != "" {
			if _, seen := seenIDs[e.MessageID]; seen {
				continue
			}
		}
		ts := ""
		if !e.Timestamp.IsZero() {
			ts = fmt.Sprintf(" [%s]", e.Timestamp.Format("15:04"))
		}
		lines = append(lines, fmt.Sprintf("  %s%s: %s", e.Sender, ts, e.Body))
	}
	if len(lines) == 0 {
		return ""
	}
	return "[Earlier pending messages - for context]\n" + strings.Join(lines, "\n")
}

func (c *Channel) resolveThreadHistoryAttachments(ctx context.Context, attachments []*discordgo.MessageAttachment, maxBytes int64, remaining int) []threadHistoryAttachment {
	if len(attachments) == 0 || remaining <= 0 {
		return nil
	}
	var mediaFiles []threadHistoryAttachment
	for _, att := range attachments {
		if att == nil || att.URL == "" || remaining <= 0 {
			continue
		}
		if int64(att.Size) > maxBytes {
			slog.Debug("discord: thread history attachment too large, skipping", "filename", att.Filename, "size", att.Size, "max", maxBytes)
			continue
		}
		filePath, err := downloadFromURLContext(ctx, att.URL, maxBytes)
		if err != nil {
			slog.Warn("discord: thread history attachment download failed", "filename", att.Filename, "error", err)
			continue
		}
		ct := att.ContentType
		if ct == "" {
			ct = media.DetectMIMEType(att.Filename)
		}
		info := media.MediaInfo{
			Type:        classifyMediaType(ct, att.Filename),
			FilePath:    filePath,
			SourceURL:   att.URL,
			ContentType: ct,
			FileName:    att.Filename,
			FileSize:    int64(att.Size),
		}
		mediaFiles = append(mediaFiles, threadHistoryAttachment{
			File: bus.MediaFile{
				Path:     filePath,
				MimeType: ct,
				Filename: att.Filename,
			},
			Tag: media.BuildMediaTags([]media.MediaInfo{info}),
		})
		remaining--
	}
	return mediaFiles
}

func discordHistoryAuthorName(m *discordgo.Message) string {
	if m == nil || m.Author == nil {
		return "unknown"
	}
	if m.Author.GlobalName != "" {
		return m.Author.GlobalName
	}
	return m.Author.Username
}
