# seabird-discord-backend

## Permissions

The bot needs View Channels, Send Messages and Read Message History in the
channels it's used in.

With Manage Webhooks as well, messages relayed from other chat services are
posted under their author's name, as "alice (IRC)", through a webhook in each
channel. Without it, the bot posts them itself with the author's name at the
start of the message.

## Replies

Replies to messages are passed to core with the ID of the message they reply
to, and what core sends in reply to a message is sent as a Discord reply. The
replied-to user isn't pinged. If the original message has been deleted, the
reply is sent as a normal message.

Webhooks can't send Discord replies, so a message relayed from another chat
service through a webhook has a line above it saying what it replies to, like
"↪ alice", linking to the message when it's known. The line also has a short
excerpt of that message, up to 80 characters, like Discord's own reply preview:

    ↪ alice: hey did anyone see the new release notes…

The excerpt comes from the bot's cache of the last 200 messages in each channel,
or is fetched from Discord, which needs Read Message History. Mentions in it are
shown as names, and anything the bot added to the message, like an earlier
reply line or the author's name at the start, is left out. If the message was
deleted, has no text or can't be fetched, the line has no excerpt. When the bot
posts the message itself, because it can't use a webhook, it's a normal Discord
reply.
