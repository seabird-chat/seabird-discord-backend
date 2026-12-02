package seabird_discord

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"

	"github.com/seabird-chat/seabird-go/pb"
)

// unknownReplyAuthor is the link text for a reply to a message whose author
// isn't known.
const unknownReplyAuthor = "Replying to a message"

// replyExcerptRunes is the most of a replied-to message shown in a reply line.
const replyExcerptRunes = 80

// replyFetchTimeout bounds fetching a replied-to message for its excerpt, well
// under seabird-core's 5s request timeout, since the send waits on it.
const replyFetchTimeout = 2 * time.Second

// Prefixes the backend adds to the messages it posts. A reply line starts with
// "-# ↪ ", and the bot names the author at the start of messages it posts for
// them, as "**alice (IRC)**: hi" or "\* **alice (IRC)** waves" for actions.
const replyLinePrefix = "-# ↪ "

var (
	authorPrefix       = regexp.MustCompile(`^\*\*(?:\\.|[^*\\\n])+\*\*: `)
	authorActionPrefix = regexp.MustCompile(`^\\\* \*\*(?:\\.|[^*\\\n])+\*\* `)
)

// botMentions is what Discord allows in a message when nothing is set: users,
// roles and everyone.
var botMentions = &discordgo.MessageAllowedMentions{
	Parse: []discordgo.AllowedMentionType{
		discordgo.AllowedMentionTypeUsers,
		discordgo.AllowedMentionTypeRoles,
		discordgo.AllowedMentionTypeEveryone,
	},
}

// replyTo returns the message m replies to, or nil if m isn't a reply. Discord
// marks forwards with a message reference too, so the message type is checked.
// The author is left unset if the replied-to message is unavailable or was
// posted by a webhook. In a DM the only author that's set is the user, who is
// identified by the DM channel, so a reply to the bot has none.
func replyTo(m *discordgo.Message, fromDM bool) *pb.MessageRef {
	if m.Type != discordgo.MessageTypeReply || m.MessageReference == nil || m.MessageReference.MessageID == "" {
		return nil
	}

	ref := &pb.MessageRef{Id: m.MessageReference.MessageID}

	replied := m.ReferencedMessage
	if replied == nil || replied.Author == nil || replied.WebhookID != "" {
		return ref
	}

	switch {
	case !fromDM:
		ref.Author = &pb.User{Id: replied.Author.ID, DisplayName: replied.Author.Username}
	case m.Author != nil && replied.Author.ID == m.Author.ID:
		ref.Author = &pb.User{Id: m.ChannelID, DisplayName: replied.Author.Username}
	}
	return ref
}

// withReply makes send a reply to target in a channel, if target has a message
// ID. The replied-to user isn't pinged, and the message is still sent if the
// original has been deleted. Other mentions keep working as they did before.
func withReply(send *discordgo.MessageSend, channelID string, target *pb.ReplyTarget) *discordgo.MessageSend {
	if target.GetMessageId() == "" {
		return send
	}

	failIfNotExists := false
	send.Reference = &discordgo.MessageReference{
		MessageID:       target.MessageId,
		ChannelID:       channelID,
		FailIfNotExists: &failIfNotExists,
	}

	mentions := botMentions
	if send.AllowedMentions != nil {
		mentions = send.AllowedMentions
	}
	noRepliedPing := *mentions
	noRepliedPing.RepliedUser = false
	send.AllowedMentions = &noRepliedPing
	return send
}

// replyLine returns a subtext line saying what a webhook message replies to,
// since webhooks can't send native replies. It ends in a newline, and is empty
// if there is nothing to say.
func (b *Backend) replyLine(channelID string, target *pb.ReplyTarget) string {
	if target.GetMessageId() == "" && target.GetAuthor().GetDisplayName() == "" {
		return ""
	}

	guildID := ""
	if channel, err := b.discord.State.Channel(channelID); err == nil {
		guildID = channel.GuildID
	}
	return formatReplyLine(guildID, channelID, target, b.replyExcerpt(channelID, target.GetMessageId()))
}

// replyExcerpt returns a short, markdown-safe excerpt of a message in a
// channel, or "" if it can't be found or has no text. It's looked up in the
// state's message cache before it's fetched.
func (b *Backend) replyExcerpt(channelID, messageID string) string {
	if messageID == "" {
		return ""
	}

	state := b.discord.State
	msg, err := state.Message(channelID, messageID)
	if err != nil {
		ctx, cancel := context.WithTimeout(context.Background(), replyFetchTimeout)
		defer cancel()

		msg, err = b.discord.ChannelMessage(channelID, messageID, discordgo.WithContext(ctx))
		if err != nil {
			b.logger.Debug().Err(err).Str("channel_id", channelID).Str("message_id", messageID).Msg("failed to fetch replied-to message")
			return ""
		}
	}

	// Messages fetched over REST don't say which guild they're from.
	cleaned := *msg
	if cleaned.ChannelID == "" {
		cleaned.ChannelID = channelID
	}
	if cleaned.GuildID == "" {
		if channel, err := state.Channel(channelID); err == nil {
			cleaned.GuildID = channel.GuildID
		}
	}

	text := ReplaceMentions(b.logger, b.discord, &cleaned)
	if strings.HasPrefix(text, replyLinePrefix) {
		_, text, _ = strings.Cut(text, "\n")
	}
	if state.User != nil && cleaned.Author != nil && cleaned.Author.ID == state.User.ID && cleaned.WebhookID == "" {
		text = authorPrefix.ReplaceAllString(text, "")
		text = authorActionPrefix.ReplaceAllString(text, "")
	}

	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > replyExcerptRunes {
		text = strings.TrimSpace(string(runes[:replyExcerptRunes])) + "…"
	}
	return escapeInline(text)
}

// formatReplyLine renders a reply as a Discord subtext line, linking to the
// message when its ID is known and followed by an excerpt of it if there is
// one. guildID is empty for DMs.
func formatReplyLine(guildID, channelID string, target *pb.ReplyTarget, excerpt string) string {
	name := replyAuthorName(target.GetAuthor())

	if target.GetMessageId() == "" {
		if name == "" {
			return ""
		}
		return "-# ↪ " + name + "\n"
	}

	if name == "" {
		name = unknownReplyAuthor
	}
	if guildID == "" {
		guildID = "@me"
	}
	line := fmt.Sprintf("-# ↪ [%s](<https://discord.com/channels/%s/%s/%s>)", name, guildID, channelID, target.MessageId)
	if excerpt != "" {
		line += ": " + excerpt
	}
	return line + "\n"
}

// replyAuthorName returns an author's display name escaped to sit on one line
// of Discord markdown, or "" if there isn't one.
func replyAuthorName(author *pb.User) string {
	return escapeInline(strings.Join(strings.Fields(author.GetDisplayName()), " "))
}

// escapeInline escapes text from another chat to sit in a line of Discord
// markdown. Angle brackets are escaped too, so it can't form a mention.
func escapeInline(text string) string {
	return strings.ReplaceAll(escapeMarkdown(text), "<", `\<`)
}
