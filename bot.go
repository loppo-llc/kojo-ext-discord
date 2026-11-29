package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

const (
	typingInterval     = 8 * time.Second
	maxAttachments     = 10
	maxAttachmentBytes = 25 << 20
	maxHeldPerChat     = 20
	stopCommand        = "!stop"
	busyRetries        = 5
)

// Bot bridges one Discord bot account to one kojo agent.
type Bot struct {
	env     Env
	cfg     Config
	kojo    *KojoClient
	dg      *discordgo.Session
	log     *slog.Logger
	threads *threadStore
	convos  *channelConvos
	http    *http.Client

	selfID string

	sess *sessions
}

// incoming is a Discord message or reaction that passed the filters,
// with the conversation it belongs to already resolved.
type incoming struct {
	msg       *discordgo.Message // nil for a reaction
	text      string             // the message, or a description of the reaction
	channel   *discordgo.Channel // nil for a DM
	replyTo   string             // channel the answer goes to
	reference bool               // answer as a Discord reply to msg
	key       string             // session key; "" means sessionKey(replyTo)
	thread    *threadAnchor      // answer in this thread, started on first post
	ctx       promptContext
}

func (in *incoming) sessionKey() string {
	if in.key != "" {
		return in.key
	}
	return sessionKey(in.replyTo)
}

func newBot(env Env, dg *discordgo.Session, log *slog.Logger) *Bot {
	b := &Bot{
		env:     env,
		cfg:     env.Config,
		kojo:    newKojoClient(env),
		dg:      dg,
		log:     log,
		threads: newThreadStore(env.DataDir),
		convos:  newChannelConvos(),
		http:    &http.Client{Timeout: 2 * time.Minute},
		sess:    newSessions(env.Config.BatchWindow, maxHeldPerChat),
	}
	b.sess.run = b.runTurn
	b.sess.steer = b.steerBatch
	return b
}

func sessionKey(channelID string) string { return "ch-" + channelID }

// channel resolves a channel from the gateway cache, falling back to
// REST for one the cache has not seen (an archived thread, usually).
func (b *Bot) channel(id string) (*discordgo.Channel, error) {
	if ch, err := b.dg.State.Channel(id); err == nil {
		return ch, nil
	}
	ch, err := b.dg.Channel(id)
	if err != nil {
		return nil, err
	}
	_ = b.dg.State.ChannelAdd(ch)
	return ch, nil
}

func mentionsUser(m *discordgo.Message, userID string) bool {
	for _, u := range m.Mentions {
		if u != nil && u.ID == userID {
			return true
		}
	}
	return false
}

// mentionedSelfRole returns the bot's own role if m mentions it, or "".
// Discord gives every bot with permissions a role of the same name, and
// the @ picker offers both, so people pick either to call the bot.
func (b *Bot) mentionedSelfRole(m *discordgo.Message) string {
	if len(m.MentionRoles) == 0 || m.GuildID == "" {
		return ""
	}
	// State hands out shared pointers that later updates write through, so
	// the role list is copied under its lock, or before it is shared.
	var mine []string
	if me, err := b.dg.State.Member(m.GuildID, b.selfID); err == nil {
		b.dg.State.RLock()
		mine = slices.Clone(me.Roles)
		b.dg.State.RUnlock()
	} else {
		me, err := b.dg.GuildMember(m.GuildID, b.selfID)
		if err != nil {
			b.log.Warn("own member lookup failed", "guild", m.GuildID, "err", err)
			return ""
		}
		mine = slices.Clone(me.Roles)
		me.GuildID = m.GuildID
		_ = b.dg.State.MemberAdd(me)
	}
	for _, id := range m.MentionRoles {
		if !slices.Contains(mine, id) {
			continue
		}
		// Other roles the bot was given address a group, not the bot. A
		// managed role cannot be assigned by hand, so one the bot holds
		// is its own.
		if r, err := b.dg.State.Role(m.GuildID, id); err == nil && r.Managed {
			return id
		}
	}
	return ""
}

// cleanContent drops the bot's own mention (of the user, or of its role
// selfRole) and turns the others into readable @names, so the agent does
// not see raw <@123> tokens.
func cleanContent(m *discordgo.Message, selfID, selfRole string) string {
	text := m.Content
	own := []string{"<@" + selfID + ">", "<@!" + selfID + ">"}
	if selfRole != "" {
		own = append(own, "<@&"+selfRole+">")
	}
	for _, form := range own {
		text = strings.ReplaceAll(text, form, "")
	}
	for _, u := range m.Mentions {
		if u == nil || u.ID == selfID {
			continue
		}
		name := "@" + sanitizeName(displayName(u, nil))
		text = strings.ReplaceAll(text, "<@"+u.ID+">", name)
		text = strings.ReplaceAll(text, "<@!"+u.ID+">", name)
	}
	return strings.TrimSpace(text)
}

func displayName(u *discordgo.User, member *discordgo.Member) string {
	if member != nil && member.Nick != "" {
		return member.Nick
	}
	if u == nil {
		return ""
	}
	if u.GlobalName != "" {
		return u.GlobalName
	}
	return u.Username
}

func (b *Bot) onMessageCreate(_ *discordgo.Session, mc *discordgo.MessageCreate) {
	m := mc.Message
	if m == nil || m.Author == nil {
		return
	}
	if m.Author.ID == b.selfID {
		// The bot's own post — from a reply, or from the agent calling
		// the MCP tools — marks a thread as one it takes part in.
		if m.GuildID != "" {
			if ch, err := b.channel(m.ChannelID); err == nil && ch.IsThread() {
				b.threads.add(ch.ID)
			}
		}
		return
	}
	if m.Author.Bot || m.Author.System || m.WebhookID != "" {
		return
	}
	if m.Type != discordgo.MessageTypeDefault && m.Type != discordgo.MessageTypeReply {
		return
	}
	in := b.accept(m)
	if in == nil {
		return
	}
	b.dispatch(in)
}

// accept applies the operator's filters and decides whether the bot
// was addressed. It returns nil for a message to ignore.
func (b *Bot) accept(m *discordgo.Message) *incoming {
	if !b.cfg.AllowedUsers.allows(m.Author.ID) {
		return nil
	}
	in := &incoming{msg: m, replyTo: m.ChannelID, reference: true}
	in.ctx = promptContext{
		ChannelID: m.ChannelID,
		MessageID: m.ID,
		UserID:    m.Author.ID,
		UserName:  displayName(m.Author, m.Member),
	}
	selfRole := b.mentionedSelfRole(m)
	mentioned := mentionsUser(m, b.selfID) || selfRole != "" ||
		(m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil && m.ReferencedMessage.Author.ID == b.selfID)
	var (
		convo                 channelConvo
		convoKnown, convoOpen bool
	)

	if m.GuildID == "" {
		if !b.cfg.RespondToDMs {
			return nil
		}
		ch, err := b.channel(m.ChannelID)
		if err != nil || ch.Type != discordgo.ChannelTypeDM {
			return nil
		}
		in.ctx.IsDM = true
		in.reference = false
	} else {
		if !b.cfg.AllowedGuilds.allows(m.GuildID) {
			return nil
		}
		ch, err := b.channel(m.ChannelID)
		if err != nil {
			b.log.Warn("channel lookup failed", "channel", m.ChannelID, "err", err)
			return nil
		}
		if !b.cfg.AllowedChannels.allows(ch.ID, ch.ParentID) {
			return nil
		}
		inTrackedThread := ch.IsThread() && b.cfg.RespondInThreads && b.threads.has(ch.ID)
		if !ch.IsThread() {
			convo, convoKnown, convoOpen = b.convos.latest(ch.ID, b.cfg.FollowUpWindow)
		}
		if !(mentioned && b.cfg.RespondToMentions) && !inTrackedThread {
			// Shortly after the bot took part in a channel's conversation,
			// what is said there may be its continuation.
			if !convoOpen || !b.followUpOn() {
				return nil
			}
			in.ctx.FollowUp = true
		}
		in.channel = ch
		in.ctx.GuildID = m.GuildID
		in.ctx.ChannelName = ch.Name
		in.ctx.IsThread = ch.IsThread()
		in.ctx.ParentID = ch.ParentID
		if g, err := b.dg.State.Guild(m.GuildID); err == nil {
			in.ctx.GuildName = g.Name
		}
	}

	content := cleanContent(m, b.selfID, selfRole)
	in.text = joinText(content, extraText(m))
	if strings.EqualFold(content, stopCommand) {
		// A sticker or a link preview beside it must not hide the command.
		in.text = content
	}
	if in.ctx.FollowUp && content == "" && len(m.Attachments) == 0 && len(m.MessageSnapshots) == 0 {
		// A sticker or an embed alone; nothing to continue with.
		return nil
	}
	if in.text == "" && len(m.Attachments) == 0 {
		// Content that held nothing but the role mention was readable.
		pinged := mentionsUser(m, b.selfID) || (selfRole != "" && m.Content != "")
		if !pinged && !in.ctx.IsDM {
			// Without the Message Content intent Discord blanks the
			// text of anything that does not mention the bot user.
			b.log.Warn("message has no readable content; enable the Message Content intent to follow threads and un-pinged replies",
				"channel", m.ChannelID)
			return nil
		}
		in.text = "(The user mentioned you without writing anything.)"
	}
	if in.text == "" {
		// kojo requires a message; the files alone are the message.
		in.text = "(The user sent the attached file(s) without writing anything.)"
	}
	if in.channel != nil && !in.channel.IsThread() {
		b.routeChannel(in, convo, convoKnown)
	}
	return in
}

// dispatch handles !stop and files everything else under its
// conversation.
func (b *Bot) dispatch(in *incoming) {
	if strings.EqualFold(in.text, stopCommand) {
		if b.sess.stop(in.sessionKey()) {
			b.react(in.msg, "🛑")
		}
		return
	}
	b.submit(in)
}

func (b *Bot) submit(in *incoming) {
	if !b.sess.add(in.sessionKey(), in) && in.msg != nil {
		b.react(in.msg, "⏳")
	}
}

// steerBatch hands a batch to the turn already running for key, marking
// the messages it delivered.
func (b *Bot) steerBatch(key string, batch []*incoming) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := b.kojo.Steer(ctx, key, steerText(batch))
	cancel()
	switch code := apiErrorCode(err); {
	case err == nil:
	case code == "steer_uncertain":
		// kojo could not confirm delivery but the turn may have it.
		// Running it again as a new turn could do the work twice.
		b.log.Warn("steer delivery unconfirmed; not resending", "err", err)
	case code == "not_busy" || code == "steer_unsupported":
		return err
	default:
		b.log.Warn("steer failed; queueing instead", "err", err)
		return err
	}
	for _, in := range batch {
		if in.msg != nil {
			b.react(in.msg, "👀")
		}
	}
	return nil
}

// runTurn runs one agent turn for everything in batch and posts the
// answer. A batch shares a session key, so it shares a channel too.
func (b *Bot) runTurn(ctx context.Context, key string, batch []*incoming) {
	// The answer goes out as a reply to the newest message; a batch of
	// reactions alone has none and is answered in the channel.
	in := batch[len(batch)-1]
	for i := len(batch) - 1; i >= 0; i-- {
		if batch[i].msg != nil {
			in = batch[i]
			break
		}
	}
	stopTyping := b.startTyping(ctx, in.replyTo)
	defer stopTyping()

	attachments, skipped := b.downloadAttachments(ctx, batch)
	message := batchText(batch)
	if skipped > 0 {
		message += fmt.Sprintf("\n(%d attachment(s) could not be downloaded and are not included.)", skipped)
	}
	pc := in.ctx
	pc.Batched = len(batch) > 1
	for _, item := range batch {
		pc.FollowUp = pc.FollowUp || item.ctx.FollowUp
	}
	if in.thread != nil {
		pc.ReplyThreadID = in.thread.msg.ID
	}
	req := ChatRequest{
		SessionKey:        key,
		Message:           message,
		SystemPromptExtra: buildSystemPromptExtra(pc),
		History:           b.history(batch),
		HistorySelfUserID: b.selfID,
		Attachments:       attachments,
	}

	var (
		resp     responseBuilder
		terminal string
		failure  string
		stopped  bool
	)
	onEvent := func(evt ChatEvent) {
		// A subagent's text belongs to its Task tool, not to the reply.
		if evt.ParentToolUseID != "" {
			return
		}
		switch evt.Type {
		case "text":
			resp.addText(evt.Delta)
		case "tool_use":
			resp.toolBoundary()
		case "error":
			if failure == "" {
				failure = evt.ErrorMessage
			}
		case "done":
			if evt.Message != nil {
				terminal = evt.Message.Content
			}
			if evt.ErrorMessage != "" && failure == "" {
				failure = evt.ErrorMessage
			}
		}
	}

	var err error
	for attempt := 0; ; attempt++ {
		err = b.kojo.Chat(ctx, req, onEvent)
		// kojo still holds the session for a moment after the previous
		// turn's stream closes; "busy" right after one is that window.
		if apiErrorCode(err) != "busy" || attempt >= busyRetries {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}
	stopTyping()
	if ctx.Err() != nil {
		stopped = true
	}

	text := resp.final(terminal)
	switch {
	case stopped:
		// The operator's !stop already got its reaction; post what
		// was written so far, if anything.
		if strings.TrimSpace(text) != "" && !isNoReply(text) {
			b.post(in, text)
		}
		return
	case err != nil:
		b.log.Warn("turn failed", "session", key, "err", err)
		if strings.TrimSpace(text) != "" && !isNoReply(text) {
			b.post(in, text)
		}
		b.post(in, "⚠️ "+userFacingError(err))
		return
	case failure != "":
		b.log.Warn("agent reported an error", "session", key, "err", failure)
		if strings.TrimSpace(text) != "" && !isNoReply(text) {
			b.post(in, text)
		}
		b.post(in, "⚠️ "+truncate(failure, 500))
		return
	}
	if strings.TrimSpace(text) == "" || isNoReply(text) {
		return
	}
	b.post(in, text)
}

func userFacingError(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "busy":
			return "The agent is still busy with the previous message in this conversation. Try again in a moment."
		case "not_found":
			return "The kojo agent this bot is bound to no longer exists."
		case "unavailable", "chat_rejected":
			return "The agent cannot take messages right now: " + truncate(ae.Message, 300)
		}
		return "kojo refused the message: " + truncate(ae.Message, 300)
	}
	return "The connection to kojo was lost before the reply was complete."
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if cut := cutAt(s, max); cut < len(s) {
		return s[:cut] + "…"
	}
	return s
}

// startTyping keeps the typing indicator alive until the returned
// function is called. Discord clears it after about ten seconds.
func (b *Bot) startTyping(ctx context.Context, channelID string) func() {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(typingInterval)
		defer t.Stop()
		for {
			_ = b.dg.ChannelTyping(channelID, discordgo.WithContext(ctx))
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return cancel
}

// post sends text to the conversation, split to Discord's limit. Only
// user mentions ping: an agent must not be able to @everyone.
func (b *Bot) post(in *incoming, text string) {
	b.enterThread(in)
	for i, chunk := range splitMessage(text, discordMessageLimit) {
		send := &discordgo.MessageSend{
			Content:         chunk,
			AllowedMentions: &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{discordgo.AllowedMentionTypeUsers}},
		}
		if i == 0 && in.reference {
			lenient := false
			send.Reference = &discordgo.MessageReference{
				MessageID:       in.msg.ID,
				ChannelID:       in.msg.ChannelID,
				GuildID:         in.msg.GuildID,
				FailIfNotExists: &lenient,
			}
		}
		if _, err := b.dg.ChannelMessageSendComplex(in.replyTo, send); err != nil {
			b.log.Error("posting to Discord failed", "channel", in.replyTo, "err", err)
			return
		}
	}
	switch {
	case in.ctx.IsThread:
		b.threads.add(in.replyTo)
	case in.channel != nil && !in.ctx.IsDM:
		// Speaking in a channel keeps its follow-up window open.
		b.convos.touch(in.replyTo, in.sessionKey(), nil)
	}
}

func (b *Bot) react(m *discordgo.Message, emoji string) {
	if err := b.dg.MessageReactionAdd(m.ChannelID, m.ID, emoji); err != nil {
		b.log.Debug("reaction failed", "err", err)
	}
}

// history returns the messages that preceded the current one, oldest
// first, as context for a session kojo has not seen before.
func (b *Bot) history(batch []*incoming) []HistoryMessage {
	if b.cfg.HistoryLimit <= 0 {
		return nil
	}
	// Up to the oldest message of the batch; a batch of reactions alone
	// gets the channel's latest messages.
	in, before := batch[0], ""
	for _, item := range batch {
		if item.msg != nil {
			in, before = item, item.msg.ID
			break
		}
	}
	msgs, err := b.dg.ChannelMessages(in.replyTo, b.cfg.HistoryLimit, before, "", "")
	if err != nil {
		b.log.Debug("history fetch failed", "channel", in.replyTo, "err", err)
		return nil
	}
	return toHistory(b.trusted(msgs), in.ctx.ParentID)
}

// trusted drops messages written by people the bot would not answer.
// Without this an allowlisted user's question would carry everyone
// else's earlier messages to the agent as context — a way around the
// allowlist for anyone who can post in the channel.
func (b *Bot) trusted(msgs []*discordgo.Message) []*discordgo.Message {
	if len(b.cfg.AllowedUsers) == 0 {
		return msgs
	}
	out := make([]*discordgo.Message, 0, len(msgs))
	for _, m := range msgs {
		src := threadStarter(m)
		if src == nil || src.Author == nil {
			continue
		}
		if src.Author.ID == b.selfID || b.cfg.AllowedUsers.allows(src.Author.ID) {
			out = append(out, m)
		}
	}
	return out
}

// toHistory converts Discord's newest-first page into kojo's
// oldest-first history, dropping messages with nothing readable.
func toHistory(msgs []*discordgo.Message, parentID string) []HistoryMessage {
	out := make([]HistoryMessage, 0, len(msgs))
	for i := len(msgs) - 1; i >= 0; i-- {
		m := threadStarter(msgs[i])
		if m == nil || m.Author == nil {
			continue
		}
		text := joinText(m.Content, extraText(m))
		if n := len(m.Attachments); n > 0 {
			text = strings.TrimSpace(text + fmt.Sprintf(" [%d attachment(s)]", n))
		}
		if text == "" {
			continue
		}
		h := HistoryMessage{
			Platform:  "discord",
			ChannelID: m.ChannelID,
			MessageID: m.ID,
			UserID:    m.Author.ID,
			UserName:  sanitizeName(displayName(m.Author, m.Member)),
			Text:      text,
			Timestamp: m.Timestamp.UTC().Format(time.RFC3339),
			IsBot:     m.Author.Bot,
		}
		if parentID != "" {
			// Not the channel of m: a thread's starter lives in the parent.
			h.ThreadID = msgs[i].ChannelID
			h.ChannelID = parentID
		}
		out = append(out, h)
	}
	return out
}

// downloadAttachments saves the files of the batch's messages into
// kojo's upload directory, the only place kojo accepts attachment paths
// from.
func (b *Bot) downloadAttachments(ctx context.Context, batch []*incoming) (saved []Attachment, skipped int) {
	var files []*discordgo.MessageAttachment
	for _, in := range batch {
		if in.msg != nil {
			files = append(files, in.msg.Attachments...)
		}
	}
	if len(files) == 0 {
		return nil, 0
	}
	if b.env.UploadDir == "" {
		return nil, len(files)
	}
	if err := os.MkdirAll(b.env.UploadDir, 0o700); err != nil {
		return nil, len(files)
	}
	for _, a := range files {
		if a == nil || len(saved) >= maxAttachments || a.Size > maxAttachmentBytes {
			skipped++
			continue
		}
		path, size, err := b.download(ctx, a)
		if err != nil {
			b.log.Warn("attachment download failed", "name", a.Filename, "err", err)
			skipped++
			continue
		}
		saved = append(saved, Attachment{Path: path, Name: a.Filename, Mime: a.ContentType, Size: size})
	}
	return saved, skipped
}

func (b *Bot) download(ctx context.Context, a *discordgo.MessageAttachment) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return "", 0, err
	}
	resp, err := b.http.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("download returned %s", resp.Status)
	}
	path := filepath.Join(b.env.UploadDir, uploadName(a.Filename))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	n, err := io.Copy(f, io.LimitReader(resp.Body, maxAttachmentBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > maxAttachmentBytes {
		err = errors.New("attachment is larger than the limit")
	}
	if err != nil {
		_ = os.Remove(path)
		return "", 0, err
	}
	return path, n, nil
}

// uploadName builds a collision-free file name that keeps a harmless
// version of the original, so the agent still sees the extension.
func uploadName(original string) string {
	var sb strings.Builder
	for _, r := range filepath.Base(original) {
		switch {
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r == '.', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteRune('_')
		}
	}
	safe := strings.TrimLeft(sb.String(), ".")
	if len(safe) > 80 {
		safe = safe[len(safe)-80:]
	}
	if safe == "" {
		safe = "file"
	}
	var nonce [8]byte
	_, _ = rand.Read(nonce[:])
	return "discord-" + hex.EncodeToString(nonce[:]) + "-" + safe
}
