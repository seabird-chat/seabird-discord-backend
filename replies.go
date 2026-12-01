package seabird_discord

import (
	"fmt"
	"strings"

	"github.com/bwmarrin/discordgo"

	"github.com/seabird-chat/seabird-go/pb"
)

// unknownReplyAuthor is the link text for a reply to a message whose author
// isn't known.
const unknownReplyAuthor = "Replying to a message"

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
	return formatReplyLine(guildID, channelID, target)
}

// formatReplyLine renders a reply as a Discord subtext line, linking to the
// message when its ID is known. guildID is empty for DMs.
func formatReplyLine(guildID, channelID string, target *pb.ReplyTarget) string {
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
	return fmt.Sprintf("-# ↪ [%s](<https://discord.com/channels/%s/%s/%s>)\n", name, guildID, channelID, target.MessageId)
}

// replyAuthorName returns an author's display name escaped to sit on one line
// of Discord markdown, or "" if there isn't one. Angle brackets are escaped too,
// so a name can't form a mention.
func replyAuthorName(author *pb.User) string {
	name := escapeMarkdown(strings.Join(strings.Fields(author.GetDisplayName()), " "))
	return strings.ReplaceAll(name, "<", `\<`)
}
