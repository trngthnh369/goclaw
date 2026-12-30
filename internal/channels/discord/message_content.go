package discord

import (
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/nextlevelbuilder/goclaw/internal/channels"
)

const discordEmbedMaxChars = 800

// extractDiscordMessageContent extracts readable text from a Discord message,
// including resolved user mentions, embeds, and forwarded message snapshots.
// When botUserID is non-empty, mentions of that bot ID are left intact so the
// caller can strip self-mentions after mention gating.
func extractDiscordMessageContent(m *discordgo.Message, botUserID string) string {
	if m == nil {
		return ""
	}

	parts := make([]string, 0, 1+len(m.Embeds)+len(m.MessageSnapshots))
	if text := strings.TrimSpace(replaceDiscordMentions(m.Content, m.Mentions, botUserID)); text != "" {
		parts = append(parts, text)
	}

	for _, embed := range m.Embeds {
		if formatted := formatDiscordEmbed(embed); formatted != "" {
			parts = append(parts, formatted)
		}
	}

	for _, snap := range m.MessageSnapshots {
		if formatted := formatDiscordSnapshotMessage(snap.Message, botUserID); formatted != "" {
			parts = append(parts, formatted)
		}
	}

	return strings.Join(parts, "\n")
}

// formatDiscordSnapshotMessage formats a forwarded message snapshot (one level deep).
func formatDiscordSnapshotMessage(m *discordgo.Message, botUserID string) string {
	if m == nil {
		return ""
	}

	parts := make([]string, 0, 2+len(m.Embeds))
	if text := strings.TrimSpace(replaceDiscordMentions(m.Content, m.Mentions, botUserID)); text != "" {
		parts = append(parts, text)
	}
	for _, embed := range m.Embeds {
		if formatted := formatDiscordEmbed(embed); formatted != "" {
			parts = append(parts, formatted)
		}
	}
	if attNotes := formatAttachmentNotes(m.Attachments); attNotes != "" {
		parts = append(parts, attNotes)
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("[Forwarded message]\n%s\n[/Forwarded message]", strings.Join(parts, "\n"))
}

// replaceDiscordMentions replaces <@id> and <@!id> user mentions with readable display names.
// Mentions matching skipUserID are left untouched when skipUserID is non-empty.
func replaceDiscordMentions(content string, mentions []*discordgo.User, skipUserID string) string {
	if content == "" || len(mentions) == 0 {
		return content
	}

	replacements := make([]string, 0, len(mentions)*4)
	for _, u := range mentions {
		if u == nil || u.ID == "" {
			continue
		}
		if skipUserID != "" && u.ID == skipUserID {
			continue
		}
		display := strings.TrimSpace(u.GlobalName)
		if display == "" {
			display = strings.TrimSpace(u.Username)
		}
		if display == "" {
			continue
		}
		label := "@" + display
		replacements = append(replacements,
			"<@"+u.ID+">", label,
			"<@!"+u.ID+">", label,
		)
	}
	if len(replacements) == 0 {
		return content
	}
	return strings.NewReplacer(replacements...).Replace(content)
}

// stripBotMention removes both standard and nickname-style bot mentions from content.
func stripBotMention(content, botUserID string) string {
	if botUserID == "" {
		return strings.TrimSpace(content)
	}
	stripped := strings.NewReplacer(
		"<@"+botUserID+">", "",
		"<@!"+botUserID+">", "",
	).Replace(content)
	return strings.TrimSpace(stripped)
}

// formatDiscordEmbed renders a Discord embed into a compact plain-text summary.
func formatDiscordEmbed(embed *discordgo.MessageEmbed) string {
	if embed == nil {
		return ""
	}

	var parts []string
	if embed.Author != nil {
		if name := strings.TrimSpace(embed.Author.Name); name != "" {
			parts = append(parts, name)
		}
	}
	if desc := strings.TrimSpace(embed.Description); desc != "" {
		parts = append(parts, desc)
	}
	for _, field := range embed.Fields {
		if field == nil {
			continue
		}
		name := strings.TrimSpace(field.Name)
		value := strings.TrimSpace(field.Value)
		switch {
		case name != "" && value != "":
			parts = append(parts, fmt.Sprintf("%s: %s", name, value))
		case value != "":
			parts = append(parts, value)
		case name != "":
			parts = append(parts, name)
		}
	}
	if embed.Footer != nil {
		if text := strings.TrimSpace(embed.Footer.Text); text != "" {
			parts = append(parts, text)
		}
	}

	title := strings.TrimSpace(embed.Title)
	if title == "" && len(parts) == 0 {
		return ""
	}

	header := "[Embed]"
	if title != "" {
		header = fmt.Sprintf("[Embed: %s]", title)
	}
	if len(parts) == 0 {
		return channels.Truncate(header, discordEmbedMaxChars)
	}
	return channels.Truncate(header+" "+strings.Join(parts, " | "), discordEmbedMaxChars)
}

// formatAttachmentNotes returns compact filename markers for attachments that are not downloaded.
func formatAttachmentNotes(attachments []*discordgo.MessageAttachment) string {
	if len(attachments) == 0 {
		return ""
	}
	notes := make([]string, 0, len(attachments))
	for _, att := range attachments {
		if att == nil {
			continue
		}
		name := strings.TrimSpace(att.Filename)
		if name == "" {
			name = "file"
		}
		notes = append(notes, fmt.Sprintf("[attachment: %s]", name))
	}
	return strings.Join(notes, ", ")
}
