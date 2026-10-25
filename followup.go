package main

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
)

// channelConvo is the conversation the bot last took part in in one
// server channel (not a thread).
type channelConvo struct {
	at  time.Time // when the bot was last addressed there or spoke there
	key string    // the session the conversation runs under
	// thread is set with replyInThread: the conversation moves into a
	// thread on this message once the bot first answers.
	thread *threadAnchor
}

// threadAnchor is the message a conversation's thread is (or will be)
// started on. Discord gives a thread started from a message the
// message's ID, so the session key can name the thread before it exists.
type threadAnchor struct {
	msg  *discordgo.Message
	name string
}

// channelConvos remembers, per server channel, the bot's latest
// conversation there. It opens the follow-up window — messages shortly
// after the bot was addressed or spoke reach the agent without a
// mention — and tells a `!stop` which conversation to stop.
type channelConvos struct {
	mu  sync.Mutex
	now func() time.Time
	m   map[string]channelConvo
}

// convoRetention bounds how long a channel's entry is kept: past it the
// window is long closed and a `!stop` has nothing left to find.
const convoRetention = time.Hour

func newChannelConvos() *channelConvos {
	return &channelConvos{now: time.Now, m: map[string]channelConvo{}}
}

// start records a new conversation in channelID, replacing the last one.
func (c *channelConvos) start(channelID, key string, thread *threadAnchor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked()
	c.m[channelID] = channelConvo{at: c.now(), key: key, thread: thread}
}

// touch keeps channelID's conversation going: the bot spoke there. A
// channel without one gets key's.
func (c *channelConvos) touch(channelID, key string, thread *threadAnchor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.m[channelID]
	if !ok {
		c.pruneLocked()
		cur = channelConvo{key: key, thread: thread}
	}
	cur.at = c.now()
	c.m[channelID] = cur
}

// latest returns channelID's conversation and whether it is still
// within window.
func (c *channelConvos) latest(channelID string, window time.Duration) (channelConvo, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cur, ok := c.m[channelID]
	if !ok || c.now().Sub(cur.at) > convoRetention {
		return channelConvo{}, false, false
	}
	return cur, true, window > 0 && c.now().Sub(cur.at) <= window
}

func (c *channelConvos) pruneLocked() {
	if len(c.m) < 256 {
		return
	}
	for id, cur := range c.m {
		if c.now().Sub(cur.at) > convoRetention {
			delete(c.m, id)
		}
	}
}

// followUpOn reports whether the operator turned the follow-up window on.
// It needs the Message Content intent: without it Discord blanks the
// messages it would let through.
func (b *Bot) followUpOn() bool {
	return b.cfg.MessageContentIntent && b.cfg.FollowUpWindow > 0 && b.cfg.RespondToMentions
}

// canThread reports whether replyInThread applies to ch.
func canThread(ch *discordgo.Channel) bool {
	return ch.Type == discordgo.ChannelTypeGuildText || ch.Type == discordgo.ChannelTypeGuildNews
}

// routeChannel decides which conversation a message in a server channel
// belongs to. A follow-up or a `!stop` joins the channel's latest
// conversation; anything else addressed to the bot starts one — in a
// thread on the message when the operator asked for threads.
func (b *Bot) routeChannel(in *incoming, convo channelConvo, known bool) {
	stop := strings.EqualFold(in.text, stopCommand)
	if in.ctx.FollowUp || (stop && known) {
		in.key, in.thread = convo.key, convo.thread
		return
	}
	if stop {
		return
	}
	if b.cfg.ReplyInThread && canThread(in.channel) {
		in.key = sessionKey(in.msg.ID)
		in.thread = &threadAnchor{msg: in.msg, name: threadName(in.text)}
	}
	b.convos.start(in.channel.ID, in.sessionKey(), in.thread)
}

func threadName(text string) string {
	name := strings.Join(strings.Fields(text), " ")
	if cut := cutAt(name, 80); cut < len(name) {
		name = name[:cut] + "…"
	}
	if name == "" {
		name = "chat"
	}
	return name
}

// enterThread moves the answer into the thread of in's conversation,
// starting the thread on its anchor message if it does not exist yet.
// It runs just before the first post, so a turn that ends in silence
// leaves no empty thread behind. When the thread cannot be started the
// answer goes to the channel.
func (b *Bot) enterThread(in *incoming) {
	a := in.thread
	if a == nil {
		return
	}
	in.thread = nil
	id, name := a.msg.ID, a.name
	if !b.threads.has(id) {
		th, err := b.dg.MessageThreadStartComplex(a.msg.ChannelID, a.msg.ID, &discordgo.ThreadStart{
			Name:                a.name,
			AutoArchiveDuration: 1440,
		})
		var restErr *discordgo.RESTError
		switch {
		case err == nil:
			id, name = th.ID, th.Name
		case errors.As(err, &restErr) && restErr.Message != nil && restErr.Message.Code == discordgo.ErrCodeThreadAlreadyCreatedForThisMessage:
			// Started already — by a turn whose post failed, or by hand.
		default:
			b.log.Warn("could not start a thread; replying in the channel", "channel", a.msg.ChannelID, "err", err)
			return
		}
		b.threads.add(id)
	}
	in.replyTo = id
	in.reference = false
	in.ctx.IsThread = true
	in.ctx.ParentID = a.msg.ChannelID
	in.ctx.ChannelID = id
	in.ctx.ChannelName = name
}
