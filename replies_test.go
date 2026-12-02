package seabird_discord

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/rs/zerolog"
	"github.com/seabird-chat/seabird-go/pb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// sentRequest is a request the backend made to Discord.
type sentRequest struct {
	Method string
	Path   string
	Body   map[string]any
}

// recordingTransport records requests that send messages and answers each with
// a created message whose ID is "sent", or fails with the status set for its
// path in failures. GET requests fetch messages. They're recorded in fetches
// and answered with the JSON set for their path in messages, or as unknown
// messages if there is none.
type recordingTransport struct {
	requests []sentRequest
	failures map[string]int
	fetches  []string
	messages map[string]string
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet {
		return rt.fetch(req), nil
	}

	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	sent := sentRequest{Method: req.Method, Path: req.URL.Path}
	if err := json.Unmarshal(body, &sent.Body); err != nil {
		return nil, err
	}
	rt.requests = append(rt.requests, sent)

	status, respBody := http.StatusOK, `{"id":"sent"}`
	if failure, ok := rt.failures[req.URL.Path]; ok {
		status, respBody = failure, `{"code":0,"message":"failed"}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}, nil
}

// fetch answers a request for a message.
func (rt *recordingTransport) fetch(req *http.Request) *http.Response {
	rt.fetches = append(rt.fetches, req.URL.Path)

	status, respBody := http.StatusNotFound, `{"code":10008,"message":"Unknown Message"}`
	if failure, ok := rt.failures[req.URL.Path]; ok {
		status, respBody = failure, `{"code":0,"message":"failed"}`
	} else if message, ok := rt.messages[req.URL.Path]; ok {
		status, respBody = http.StatusOK, message
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(respBody)),
		Request:    req,
	}
}

const (
	webhookPath = "/api/v9/webhooks/hook/tok"
	chanPath    = "/api/v9/channels/chan/messages"
	dmPath      = "/api/v9/channels/dm/messages"
)

// newSendBackend returns a Backend that sends through the returned transport.
// The guild channel "chan" and the DM "dm" are known, and have webhooks set
// up. So does "gone", which isn't known to the session's state.
func newSendBackend(t *testing.T) (*Backend, *recordingTransport) {
	t.Helper()

	session, err := discordgo.New("Bot token")
	require.NoError(t, err)

	rt := &recordingTransport{}
	session.Client = &http.Client{Transport: rt}
	session.State.User = &discordgo.User{ID: "bot"}
	session.State.MaxMessageCount = 200
	require.NoError(t, session.State.GuildAdd(&discordgo.Guild{
		ID:       "guild",
		Channels: []*discordgo.Channel{{ID: "chan", GuildID: "guild", Type: discordgo.ChannelTypeGuildText}},
	}))
	require.NoError(t, session.State.ChannelAdd(&discordgo.Channel{ID: "dm", Type: discordgo.ChannelTypeDM}))

	hook := &discordgo.Webhook{ID: "hook", Token: "tok"}
	b := &Backend{
		logger:            zerolog.Nop(),
		discord:           session,
		guildMentionCache: map[string]*strings.Replacer{},
		webhooks:          map[string]*discordgo.Webhook{"chan": hook, "dm": hook, "gone": hook},
		webhookFailures:   map[string]time.Time{},
		ownWebhooks:       map[string]bool{},
	}
	return b, rt
}

// withoutWebhook makes the backend post to channelID as the bot, as it does
// when it can't set up a webhook there.
func withoutWebhook(b *Backend, channelID string) {
	delete(b.webhooks, channelID)
	b.webhookFailures[channelID] = time.Now()
}

// sendMessage runs a send message request and returns the message IDs it
// reports.
func sendMessage(t *testing.T, b *Backend, req *pb.SendMessageChatRequest) ([]string, error) {
	t.Helper()
	return b.handleRequest(&pb.ChatRequest{Inner: &pb.ChatRequest_SendMessage{SendMessage: req}})
}

// performAction runs a perform action request and returns the message IDs it
// reports.
func performAction(t *testing.T, b *Backend, req *pb.PerformActionChatRequest) ([]string, error) {
	t.Helper()
	return b.handleRequest(&pb.ChatRequest{Inner: &pb.ChatRequest_PerformAction{PerformAction: req}})
}

// wantReference is the message_reference sent for a native reply.
func wantReference(channelID, messageID string) map[string]any {
	return map[string]any{
		"message_id":         messageID,
		"channel_id":         channelID,
		"fail_if_not_exists": false,
	}
}

// Mentions sent with native replies. Replies never ping the replied-to user.
var (
	wantBotReplyMentions = map[string]any{
		"parse":        []any{"users", "roles", "everyone"},
		"replied_user": false,
	}
	wantAuthorReplyMentions = map[string]any{
		"parse":        []any{"users"},
		"replied_user": false,
	}
)

func TestHandleMessageCreateIDsAndReplies(t *testing.T) {
	const botID = "bot"

	state := discordgo.NewState()
	state.User = &discordgo.User{ID: botID}
	require.NoError(t, state.GuildAdd(&discordgo.Guild{
		ID:       "guild",
		Channels: []*discordgo.Channel{{ID: "chan", GuildID: "guild", Type: discordgo.ChannelTypeGuildText}},
	}))
	require.NoError(t, state.ChannelAdd(&discordgo.Channel{ID: "dm", Type: discordgo.ChannelTypeDM}))
	session := &discordgo.Session{State: state}

	alice := &discordgo.User{ID: "alice", Username: "alice"}
	bob := &discordgo.User{ID: "bob", Username: "bob"}

	b := &Backend{
		logger:       zerolog.Nop(),
		cmdPrefix:    "!",
		outputStream: make(chan *pb.ChatEvent, 10),
	}

	// handle runs a message through the backend and returns the events it
	// wrote.
	handle := func(m *discordgo.Message) []*pb.ChatEvent {
		b.handleMessageCreate(session, &discordgo.MessageCreate{Message: m})
		var events []*pb.ChatEvent
		for {
			select {
			case e := <-b.outputStream:
				events = append(events, e)
			default:
				return events
			}
		}
	}

	replyToBob := func(m *discordgo.Message) *discordgo.Message {
		m.Type = discordgo.MessageTypeReply
		m.MessageReference = &discordgo.MessageReference{MessageID: "orig"}
		m.ReferencedMessage = &discordgo.Message{ID: "orig", Author: bob}
		return m
	}
	wantReply := &pb.MessageRef{Id: "orig", Author: &pb.User{Id: "bob", DisplayName: "bob"}}

	t.Run("message", func(t *testing.T) {
		events := handle(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi"})
		require.Len(t, events, 1)
		got := events[0].GetMessage()
		assert.Equal(t, "m1", got.Id)
		assert.Nil(t, got.ReplyTo)
	})

	t.Run("message reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi"}))
		require.Len(t, events, 1)
		got := events[0].GetMessage()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(wantReply, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("forward is not a reply", func(t *testing.T) {
		m := replyToBob(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi"})
		m.Type = discordgo.MessageTypeDefault
		events := handle(m)
		require.Len(t, events, 1)
		assert.Equal(t, "m1", events[0].GetMessage().Id)
		assert.Nil(t, events[0].GetMessage().ReplyTo)
	})

	t.Run("action reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "_waves_"}))
		require.Len(t, events, 1)
		got := events[0].GetAction()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(wantReply, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("command reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "!ping now"}))
		require.Len(t, events, 1)
		got := events[0].GetCommand()
		assert.Equal(t, "m1", got.Id)
		assert.Equal(t, "ping", got.Command)
		assert.True(t, proto.Equal(wantReply, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("mention reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "<@" + botID + "> hi"}))
		require.Len(t, events, 1)
		got := events[0].GetMention()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(wantReply, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("attachment reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{
			ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice,
			Attachments: []*discordgo.MessageAttachment{{Filename: "a.png", URL: "https://x/a.png"}},
		}))
		require.Len(t, events, 1)
		got := events[0].GetMessage()
		assert.Equal(t, "m1", got.Id)
		assert.Equal(t, "a.png: https://x/a.png", got.Text)
		assert.True(t, proto.Equal(wantReply, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("text and attachment of a reply both reply", func(t *testing.T) {
		events := handle(replyToBob(&discordgo.Message{
			ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
			Attachments: []*discordgo.MessageAttachment{{Filename: "a.png", URL: "https://x/a.png"}},
		}))
		require.Len(t, events, 2)
		for _, event := range events {
			assert.Equal(t, "m1", event.GetMessage().Id)
			assert.True(t, proto.Equal(wantReply, event.GetMessage().ReplyTo), "got %v", event.GetMessage().ReplyTo)
		}
	})

	t.Run("private attachment reply", func(t *testing.T) {
		events := handle(&discordgo.Message{
			ID: "m1", ChannelID: "dm", Author: alice,
			Type:              discordgo.MessageTypeReply,
			MessageReference:  &discordgo.MessageReference{MessageID: "orig"},
			ReferencedMessage: &discordgo.Message{ID: "orig", Author: alice},
			Attachments:       []*discordgo.MessageAttachment{{Filename: "a.png", URL: "https://x/a.png"}},
		})
		require.Len(t, events, 1)
		got := events[0].GetMessage()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(&pb.MessageRef{Id: "orig", Author: &pb.User{Id: "dm", DisplayName: "alice"}}, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("attachments share the message ID", func(t *testing.T) {
		events := handle(&discordgo.Message{
			ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
			Attachments: []*discordgo.MessageAttachment{{Filename: "a.png", URL: "https://x/a.png"}},
		})
		require.Len(t, events, 2)
		assert.Equal(t, "m1", events[0].GetMessage().Id)
		assert.Equal(t, "m1", events[1].GetMessage().Id)
		assert.Equal(t, "a.png: https://x/a.png", events[1].GetMessage().Text)
	})

	t.Run("private message", func(t *testing.T) {
		events := handle(&discordgo.Message{ID: "m1", ChannelID: "dm", Author: alice, Content: "hi"})
		require.Len(t, events, 1)
		got := events[0].GetPrivateMessage()
		assert.Equal(t, "m1", got.Id)
		assert.Nil(t, got.ReplyTo)
	})

	t.Run("private message reply to the bot", func(t *testing.T) {
		events := handle(&discordgo.Message{
			ID: "m1", ChannelID: "dm", Author: alice, Content: "hi",
			Type:              discordgo.MessageTypeReply,
			MessageReference:  &discordgo.MessageReference{MessageID: "orig"},
			ReferencedMessage: &discordgo.Message{ID: "orig", Author: &discordgo.User{ID: botID, Username: "seabird"}},
		})
		require.Len(t, events, 1)
		got := events[0].GetPrivateMessage()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(&pb.MessageRef{Id: "orig"}, got.ReplyTo), "got %v", got.ReplyTo)
	})

	t.Run("private action reply to the user", func(t *testing.T) {
		events := handle(&discordgo.Message{
			ID: "m1", ChannelID: "dm", Author: alice, Content: "_waves_",
			Type:              discordgo.MessageTypeReply,
			MessageReference:  &discordgo.MessageReference{MessageID: "orig"},
			ReferencedMessage: &discordgo.Message{ID: "orig", Author: alice},
		})
		require.Len(t, events, 1)
		got := events[0].GetPrivateAction()
		assert.Equal(t, "m1", got.Id)
		assert.True(t, proto.Equal(&pb.MessageRef{Id: "orig", Author: &pb.User{Id: "dm", DisplayName: "alice"}}, got.ReplyTo), "got %v", got.ReplyTo)
	})

	// Replies to messages that can't be fully described still carry the ID of
	// what they reply to.
	replyCases := []struct {
		name  string
		msg   *discordgo.Message
		wants *pb.MessageRef
	}{
		{
			name: "reply without a reference",
			msg: &discordgo.Message{
				ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
				Type: discordgo.MessageTypeReply,
			},
		},
		{
			name: "guild reply to the bot",
			msg: &discordgo.Message{
				ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
				Type:              discordgo.MessageTypeReply,
				MessageReference:  &discordgo.MessageReference{MessageID: "orig"},
				ReferencedMessage: &discordgo.Message{ID: "orig", Author: &discordgo.User{ID: botID, Username: "seabird"}},
			},
			wants: &pb.MessageRef{Id: "orig", Author: &pb.User{Id: botID, DisplayName: "seabird"}},
		},
		{
			name: "deleted original",
			msg: &discordgo.Message{
				ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
				Type:             discordgo.MessageTypeReply,
				MessageReference: &discordgo.MessageReference{MessageID: "orig"},
			},
			wants: &pb.MessageRef{Id: "orig"},
		},
		{
			name: "original from a webhook",
			msg: &discordgo.Message{
				ID: "m1", ChannelID: "chan", GuildID: "guild", Author: alice, Content: "hi",
				Type:             discordgo.MessageTypeReply,
				MessageReference: &discordgo.MessageReference{MessageID: "orig"},
				ReferencedMessage: &discordgo.Message{
					ID: "orig", WebhookID: "hook", Author: &discordgo.User{ID: "hook", Username: "carol (IRC)"},
				},
			},
			wants: &pb.MessageRef{Id: "orig"},
		},
		{
			name: "private reply with a deleted original",
			msg: &discordgo.Message{
				ID: "m1", ChannelID: "dm", Author: alice, Content: "hi",
				Type:             discordgo.MessageTypeReply,
				MessageReference: &discordgo.MessageReference{MessageID: "orig"},
			},
			wants: &pb.MessageRef{Id: "orig"},
		},
	}
	for _, tc := range replyCases {
		t.Run(tc.name, func(t *testing.T) {
			events := handle(tc.msg)
			require.Len(t, events, 1)
			var got *pb.MessageRef
			switch inner := events[0].Inner.(type) {
			case *pb.ChatEvent_Message:
				got = inner.Message.ReplyTo
			case *pb.ChatEvent_PrivateMessage:
				got = inner.PrivateMessage.ReplyTo
			default:
				t.Fatalf("unexpected event %v", events[0])
			}
			assert.True(t, proto.Equal(tc.wants, got), "want %v, got %v", tc.wants, got)
		})
	}
}

func TestHandleRequestBotReplies(t *testing.T) {
	alice := &pb.User{DisplayName: "alice"}
	irc := &pb.Backend{Type: "irc", DisplayName: "IRC"}
	reply := &pb.ReplyTarget{MessageId: "orig", Author: alice}

	t.Run("reply", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{ChannelId: "chan", Text: "hi", ReplyTo: reply})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, chanPath, rt.requests[0].Path)
		assert.Equal(t, "hi", rt.requests[0].Body["content"])
		assert.Equal(t, wantReference("chan", "orig"), rt.requests[0].Body["message_reference"])
		assert.Equal(t, wantBotReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("action reply", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := performAction(t, b, &pb.PerformActionChatRequest{ChannelId: "chan", Text: "waves", ReplyTo: reply})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, "_waves_", rt.requests[0].Body["content"])
		assert.Equal(t, wantReference("chan", "orig"), rt.requests[0].Body["message_reference"])
		assert.Equal(t, wantBotReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("no reply changes nothing", func(t *testing.T) {
		b, rt := newSendBackend(t)

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{ChannelId: "chan", Text: "hi"})
		require.NoError(t, err)

		require.Len(t, rt.requests, 1)
		assert.NotContains(t, rt.requests[0].Body, "message_reference")
		assert.NotContains(t, rt.requests[0].Body, "allowed_mentions")
	})

	t.Run("reply target without a message ID changes nothing", func(t *testing.T) {
		b, rt := newSendBackend(t)

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{ChannelId: "chan", Text: "hi", ReplyTo: &pb.ReplyTarget{Author: alice}})
		require.NoError(t, err)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, "hi", rt.requests[0].Body["content"])
		assert.NotContains(t, rt.requests[0].Body, "message_reference")
		assert.NotContains(t, rt.requests[0].Body, "allowed_mentions")
	})

	t.Run("author without a webhook replies natively", func(t *testing.T) {
		b, rt := newSendBackend(t)
		withoutWebhook(b, "chan")

		ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc, ReplyTo: reply,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, chanPath, rt.requests[0].Path)
		assert.Equal(t, "**alice (IRC)**: hi", rt.requests[0].Body["content"])
		assert.Equal(t, wantReference("chan", "orig"), rt.requests[0].Body["message_reference"])
		assert.Equal(t, wantAuthorReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("author without a webhook or a reply only allows user mentions", func(t *testing.T) {
		b, rt := newSendBackend(t)
		withoutWebhook(b, "chan")

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc})
		require.NoError(t, err)

		require.Len(t, rt.requests, 1)
		assert.NotContains(t, rt.requests[0].Body, "message_reference")
		assert.Equal(t, wantAuthorReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("failed webhook falls back to a native reply", func(t *testing.T) {
		b, rt := newSendBackend(t)
		rt.failures = map[string]int{webhookPath: http.StatusInternalServerError}

		ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc, ReplyTo: reply,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 2)
		assert.Equal(t, webhookPath, rt.requests[0].Path)
		assert.Equal(t, chanPath, rt.requests[1].Path)
		assert.Equal(t, "**alice (IRC)**: hi", rt.requests[1].Body["content"])
		assert.Equal(t, wantReference("chan", "orig"), rt.requests[1].Body["message_reference"])
		assert.Equal(t, wantAuthorReplyMentions, rt.requests[1].Body["allowed_mentions"])
	})
}

func TestHandleRequestWebhookReplies(t *testing.T) {
	alice := &pb.User{DisplayName: "alice"}
	irc := &pb.Backend{Type: "irc", DisplayName: "IRC"}

	testCases := []struct {
		name      string
		channelID string
		reply     *pb.ReplyTarget
		want      string
	}{
		{
			name:      "link to the message in a guild",
			channelID: "chan",
			reply:     &pb.ReplyTarget{MessageId: "orig", Author: alice},
			want:      "-# ↪ [alice](<https://discord.com/channels/guild/chan/orig>)\nhi",
		},
		{
			name:      "link to the message in a DM",
			channelID: "dm",
			reply:     &pb.ReplyTarget{MessageId: "orig", Author: alice},
			want:      "-# ↪ [alice](<https://discord.com/channels/@me/dm/orig>)\nhi",
		},
		{
			name:      "link to the message in an unknown channel",
			channelID: "gone",
			reply:     &pb.ReplyTarget{MessageId: "orig", Author: alice},
			want:      "-# ↪ [alice](<https://discord.com/channels/@me/gone/orig>)\nhi",
		},
		{
			name:      "unknown author",
			channelID: "chan",
			reply:     &pb.ReplyTarget{MessageId: "orig"},
			want:      "-# ↪ [Replying to a message](<https://discord.com/channels/guild/chan/orig>)\nhi",
		},
		{
			name:      "author without a message",
			channelID: "chan",
			reply:     &pb.ReplyTarget{Author: alice},
			want:      "-# ↪ alice\nhi",
		},
		{
			name:      "neither author nor message",
			channelID: "chan",
			reply:     &pb.ReplyTarget{},
			want:      "hi",
		},
		{
			name:      "no reply",
			channelID: "chan",
			want:      "hi",
		},
		{
			name:      "markdown in the name is escaped",
			channelID: "chan",
			reply:     &pb.ReplyTarget{MessageId: "orig", Author: &pb.User{DisplayName: "*a*](<x>)\n_b_"}},
			want:      "-# ↪ [\\*a\\*\\](\\<x>) \\_b\\_](<https://discord.com/channels/guild/chan/orig>)\nhi",
		},
		{
			name:      "markdown in the name is escaped without a message",
			channelID: "chan",
			reply:     &pb.ReplyTarget{Author: &pb.User{DisplayName: "a_b"}},
			want:      "-# ↪ a\\_b\nhi",
		},
		{
			name:      "mention in the name is neutralized",
			channelID: "chan",
			reply:     &pb.ReplyTarget{MessageId: "orig", Author: &pb.User{DisplayName: "<@123>"}},
			want:      "-# ↪ [\\<@123>](<https://discord.com/channels/guild/chan/orig>)\nhi",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			b, rt := newSendBackend(t)

			ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{
				ChannelId: tc.channelID, Text: "hi", Author: alice, AuthorBackend: irc, ReplyTo: tc.reply,
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"sent"}, ids)

			require.Len(t, rt.requests, 1)
			body := rt.requests[0].Body
			assert.Equal(t, webhookPath, rt.requests[0].Path)
			assert.Equal(t, tc.want, body["content"])
			assert.Equal(t, "alice (IRC)", body["username"])

			// Webhooks can't reply, and keep pinging only users.
			assert.NotContains(t, body, "message_reference")
			assert.Equal(t, wantAuthorReplyMentions, body["allowed_mentions"])
		})
	}

	t.Run("action keeps the line out of the italics", func(t *testing.T) {
		b, rt := newSendBackend(t)

		_, err := performAction(t, b, &pb.PerformActionChatRequest{
			ChannelId: "chan", Text: "waves", Author: alice, AuthorBackend: irc,
			ReplyTo: &pb.ReplyTarget{MessageId: "orig", Author: alice},
		})
		require.NoError(t, err)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, "-# ↪ [alice](<https://discord.com/channels/guild/chan/orig>)\n_waves_", rt.requests[0].Body["content"])
	})
}

func TestHandleRequestMessageIDs(t *testing.T) {
	reply := &pb.ReplyTarget{MessageId: "orig"}

	t.Run("link preview is dropped", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "https://example.com", ReplyTo: reply,
			Tags: map[string]string{linkPreviewTag: ""},
		})
		require.NoError(t, err)
		assert.Empty(t, ids)
		assert.Empty(t, rt.requests)
	})

	t.Run("send private message reply", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := b.handleRequest(&pb.ChatRequest{Inner: &pb.ChatRequest_SendPrivateMessage{SendPrivateMessage: &pb.SendPrivateMessageChatRequest{
			UserId: "dm", Text: "hi", ReplyTo: reply,
		}}})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, dmPath, rt.requests[0].Path)
		assert.Equal(t, "hi", rt.requests[0].Body["content"])
		assert.Equal(t, wantReference("dm", "orig"), rt.requests[0].Body["message_reference"])
		assert.Equal(t, wantBotReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("send private message without a reply", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := b.handleRequest(&pb.ChatRequest{Inner: &pb.ChatRequest_SendPrivateMessage{SendPrivateMessage: &pb.SendPrivateMessageChatRequest{
			UserId: "dm", Text: "hi",
		}}})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.NotContains(t, rt.requests[0].Body, "message_reference")
		assert.NotContains(t, rt.requests[0].Body, "allowed_mentions")
	})

	t.Run("perform private action reply", func(t *testing.T) {
		b, rt := newSendBackend(t)

		ids, err := b.handleRequest(&pb.ChatRequest{Inner: &pb.ChatRequest_PerformPrivateAction{PerformPrivateAction: &pb.PerformPrivateActionChatRequest{
			UserId: "dm", Text: "waves", ReplyTo: reply,
		}}})
		require.NoError(t, err)
		assert.Equal(t, []string{"sent"}, ids)

		require.Len(t, rt.requests, 1)
		assert.Equal(t, dmPath, rt.requests[0].Path)
		assert.Equal(t, "_waves_", rt.requests[0].Body["content"])
		assert.Equal(t, wantReference("dm", "orig"), rt.requests[0].Body["message_reference"])
		assert.Equal(t, wantBotReplyMentions, rt.requests[0].Body["allowed_mentions"])
	})

	t.Run("failed send reports no IDs", func(t *testing.T) {
		b, rt := newSendBackend(t)
		rt.failures = map[string]int{chanPath: http.StatusInternalServerError}

		ids, err := performAction(t, b, &pb.PerformActionChatRequest{ChannelId: "chan", Text: "waves"})
		assert.Error(t, err)
		assert.Empty(t, ids)
	})
}

func TestHandleRequestWebhookReplyExcerpts(t *testing.T) {
	const link = "[alice](<https://discord.com/channels/guild/chan/orig>)"

	alice := &pb.User{DisplayName: "alice"}
	irc := &pb.Backend{Type: "irc", DisplayName: "IRC"}

	// message is the JSON Discord serves for a message in "chan".
	message := func(authorID, content string, mentions ...map[string]any) string {
		data, err := json.Marshal(map[string]any{
			"id":         "orig",
			"channel_id": "chan",
			"content":    content,
			"author":     map[string]any{"id": authorID, "username": authorID},
			"mentions":   mentions,
		})
		require.NoError(t, err)
		return string(data)
	}
	const origPath = "/api/v9/channels/chan/messages/orig"

	testCases := []struct {
		name  string
		reply *pb.ReplyTarget
		// served is the message Discord returns when it's fetched.
		served string
		// fail makes fetching the message fail with this status.
		fail int
		want string
	}{
		{
			name:   "excerpt of a fetched message",
			served: message("bob", "hey did anyone see the new release notes"),
			want:   "-# ↪ " + link + ": hey did anyone see the new release notes\nhi",
		},
		{
			name:   "unknown author keeps the placeholder name",
			reply:  &pb.ReplyTarget{MessageId: "orig"},
			served: message("bob", "hey"),
			want:   "-# ↪ [Replying to a message](<https://discord.com/channels/guild/chan/orig>): hey\nhi",
		},
		{
			name:   "long text is cut on a rune boundary",
			served: message("bob", strings.Repeat("é", 100)),
			want:   "-# ↪ " + link + ": " + strings.Repeat("é", 80) + "…\nhi",
		},
		{
			name:   "text at the limit is not cut",
			served: message("bob", strings.Repeat("é", 80)),
			want:   "-# ↪ " + link + ": " + strings.Repeat("é", 80) + "\nhi",
		},
		{
			name:   "space before the cut is dropped",
			served: message("bob", strings.Repeat("a", 79)+" b"),
			want:   "-# ↪ " + link + ": " + strings.Repeat("a", 79) + "…\nhi",
		},
		{
			name:   "whitespace and newlines are collapsed",
			served: message("bob", "a\n\n  b\tc "),
			want:   "-# ↪ " + link + ": a b c\nhi",
		},
		{
			name:   "mentions are replaced with names",
			served: message("bob", "<@42> look at this", map[string]any{"id": "42", "username": "carol"}),
			want:   "-# ↪ " + link + ": @carol look at this\nhi",
		},
		{
			name:   "markdown is escaped",
			served: message("bob", "*bold* and _this_"),
			want:   "-# ↪ " + link + ": \\*bold\\* and \\_this\\_\nhi",
		},
		{
			name:   "angle brackets are neutralized",
			served: message("bob", "<@999> and <b>"),
			want:   "-# ↪ " + link + ": \\<@999> and \\<b>\nhi",
		},
		{
			name:   "an earlier reply line is dropped",
			served: message("hook", "-# ↪ [carol](<https://discord.com/channels/guild/chan/x>): old\nactual text"),
			want:   "-# ↪ " + link + ": actual text\nhi",
		},
		{
			name:   "an earlier reply line alone leaves no excerpt",
			served: message("hook", "-# ↪ [carol](<https://discord.com/channels/guild/chan/x>)\n"),
			want:   "-# ↪ " + link + "\nhi",
		},
		{
			name:   "the author prefix on a message posted by the bot is dropped",
			served: message("bot", "**bob (IRC)**: real text"),
			want:   "-# ↪ " + link + ": real text\nhi",
		},
		{
			name:   "the author prefix on an action posted by the bot is dropped",
			served: message("bot", "\\* **bob (IRC)** waves"),
			want:   "-# ↪ " + link + ": waves\nhi",
		},
		{
			name:   "bold at the start of someone else's message is kept",
			served: message("bob", "**Note**: keep this"),
			want:   "-# ↪ " + link + ": \\*\\*Note\\*\\*: keep this\nhi",
		},
		{
			name:   "no text leaves just the link",
			served: message("bob", ""),
			want:   "-# ↪ " + link + "\nhi",
		},
		{
			name: "deleted original leaves just the link",
			want: "-# ↪ " + link + "\nhi",
		},
		{
			name: "failed fetch leaves just the link",
			fail: http.StatusInternalServerError,
			want: "-# ↪ " + link + "\nhi",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			b, rt := newSendBackend(t)
			if tc.served != "" {
				rt.messages = map[string]string{origPath: tc.served}
			}
			if tc.fail != 0 {
				rt.failures = map[string]int{origPath: tc.fail}
			}
			reply := tc.reply
			if reply == nil {
				reply = &pb.ReplyTarget{MessageId: "orig", Author: alice}
			}

			ids, err := sendMessage(t, b, &pb.SendMessageChatRequest{
				ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc, ReplyTo: reply,
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"sent"}, ids)

			assert.Equal(t, []string{origPath}, rt.fetches)
			require.Len(t, rt.requests, 1)
			assert.Equal(t, webhookPath, rt.requests[0].Path)
			assert.Equal(t, tc.want, rt.requests[0].Body["content"])
		})
	}

	t.Run("a cached message is not fetched", func(t *testing.T) {
		b, rt := newSendBackend(t)
		require.NoError(t, b.discord.State.MessageAdd(&discordgo.Message{
			ID: "orig", ChannelID: "chan", GuildID: "guild", Content: "from the cache",
			Author: &discordgo.User{ID: "bob", Username: "bob"},
		}))

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc,
			ReplyTo: &pb.ReplyTarget{MessageId: "orig", Author: alice},
		})
		require.NoError(t, err)

		assert.Empty(t, rt.fetches)
		require.Len(t, rt.requests, 1)
		assert.Equal(t, "-# ↪ "+link+": from the cache\nhi", rt.requests[0].Body["content"])
	})

	t.Run("a cached message with mentions has them replaced", func(t *testing.T) {
		b, rt := newSendBackend(t)
		require.NoError(t, b.discord.State.MessageAdd(&discordgo.Message{
			ID: "orig", ChannelID: "chan", GuildID: "guild", Content: "<@42> hello",
			Author:   &discordgo.User{ID: "bob", Username: "bob"},
			Mentions: []*discordgo.User{{ID: "42", Username: "carol"}},
		}))

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc,
			ReplyTo: &pb.ReplyTarget{MessageId: "orig", Author: alice},
		})
		require.NoError(t, err)

		assert.Empty(t, rt.fetches)
		require.Len(t, rt.requests, 1)
		assert.Equal(t, "-# ↪ "+link+": @carol hello\nhi", rt.requests[0].Body["content"])
	})

	t.Run("the message is looked up in the channel being sent to", func(t *testing.T) {
		b, rt := newSendBackend(t)
		rt.messages = map[string]string{"/api/v9/channels/gone/messages/orig": message("bob", "hello")}

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "gone", Text: "hi", Author: alice, AuthorBackend: irc,
			ReplyTo: &pb.ReplyTarget{MessageId: "orig", Author: alice},
		})
		require.NoError(t, err)

		assert.Equal(t, []string{"/api/v9/channels/gone/messages/orig"}, rt.fetches)
		require.Len(t, rt.requests, 1)
		assert.Equal(t, "-# ↪ [alice](<https://discord.com/channels/@me/gone/orig>): hello\nhi", rt.requests[0].Body["content"])
	})

	t.Run("no message ID fetches nothing", func(t *testing.T) {
		b, rt := newSendBackend(t)

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", Author: alice, AuthorBackend: irc,
			ReplyTo: &pb.ReplyTarget{Author: alice},
		})
		require.NoError(t, err)

		assert.Empty(t, rt.fetches)
		require.Len(t, rt.requests, 1)
		assert.Equal(t, "-# ↪ alice\nhi", rt.requests[0].Body["content"])
	})

	t.Run("bot replies fetch nothing", func(t *testing.T) {
		b, rt := newSendBackend(t)

		_, err := sendMessage(t, b, &pb.SendMessageChatRequest{
			ChannelId: "chan", Text: "hi", ReplyTo: &pb.ReplyTarget{MessageId: "orig", Author: alice},
		})
		require.NoError(t, err)

		assert.Empty(t, rt.fetches)
	})
}
