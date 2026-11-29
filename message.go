package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// messageBody is what a message says, apart from who sent it and
// where. Bots often put everything in embeds or components and leave
// the content empty, and a forward carries its text only in a
// snapshot, so the content alone can miss the whole message.
type messageBody struct {
	Content     string      `json:"content"`
	Attachments []string    `json:"attachments,omitempty"`
	Embeds      []embedView `json:"embeds,omitempty"`
	Components  []string    `json:"components,omitempty"`
	Poll        *pollView   `json:"poll,omitempty"`
	Stickers    []string    `json:"stickers,omitempty"`
}

type messageView struct {
	ID        string `json:"id"`
	ChannelID string `json:"channelId"`
	AuthorID  string `json:"authorId,omitempty"`
	Author    string `json:"author,omitempty"`
	IsBot     bool   `json:"isBot,omitempty"`
	// Type is set only for system and command messages.
	Type string `json:"type,omitempty"`
	messageBody
	// Mentions maps the <@id> tokens in the content to names.
	Mentions  []string      `json:"mentions,omitempty"`
	Forwarded []messageBody `json:"forwarded,omitempty"`
	Timestamp string        `json:"timestamp,omitempty"`
	Edited    string        `json:"edited,omitempty"`
	ReplyTo   string        `json:"replyTo,omitempty"`
	Thread    string        `json:"thread,omitempty"`
	Pinned    bool          `json:"pinned,omitempty"`
	Reactions []string      `json:"reactions,omitempty"`
}

type embedView struct {
	Type        string       `json:"type,omitempty"`
	Title       string       `json:"title,omitempty"`
	Description string       `json:"description,omitempty"`
	URL         string       `json:"url,omitempty"`
	Author      string       `json:"author,omitempty"`
	Provider    string       `json:"provider,omitempty"`
	Fields      []embedField `json:"fields,omitempty"`
	Footer      string       `json:"footer,omitempty"`
	Image       string       `json:"image,omitempty"`
	Thumbnail   string       `json:"thumbnail,omitempty"`
	Video       string       `json:"video,omitempty"`
	Timestamp   string       `json:"timestamp,omitempty"`
}

type embedField struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	Inline bool   `json:"inline,omitempty"`
}

type pollView struct {
	Question    string   `json:"question"`
	Answers     []string `json:"answers"`
	Multiselect bool     `json:"multiselect,omitempty"`
	Expiry      string   `json:"expiry,omitempty"`
	Finalized   bool     `json:"finalized,omitempty"`
}

// threadStarter resolves the system message that opens a thread started
// from a channel message. It is blank itself; the channel message it
// stands for comes as its referenced message. Any other message, or one
// whose original is gone, is returned as is.
func threadStarter(m *discordgo.Message) *discordgo.Message {
	if m != nil && m.Type == discordgo.MessageTypeThreadStarterMessage && m.ReferencedMessage != nil {
		return m.ReferencedMessage
	}
	return m
}

func viewMessage(m *discordgo.Message) messageView {
	if src := threadStarter(m); src != m {
		// Under its own IDs, which is where it can be reacted to.
		v := viewMessage(src)
		v.Type = messageTypeName(m.Type)
		return v
	}
	v := messageView{ID: m.ID, ChannelID: m.ChannelID, messageBody: viewBody(m)}
	if !m.Timestamp.IsZero() {
		v.Timestamp = m.Timestamp.UTC().Format(time.RFC3339)
	}
	if m.EditedTimestamp != nil && !m.EditedTimestamp.IsZero() {
		v.Edited = m.EditedTimestamp.UTC().Format(time.RFC3339)
	}
	if m.Author != nil {
		v.AuthorID, v.Author, v.IsBot = m.Author.ID, displayName(m.Author, m.Member), m.Author.Bot
	}
	v.Type = messageTypeName(m.Type)
	for _, u := range m.Mentions {
		if u != nil {
			v.Mentions = append(v.Mentions, u.ID+" "+displayName(u, nil))
		}
	}
	for _, s := range m.MessageSnapshots {
		if s.Message != nil {
			v.Forwarded = append(v.Forwarded, viewBody(s.Message))
		}
	}
	if m.MessageReference != nil && m.MessageReference.Type != discordgo.MessageReferenceTypeForward {
		v.ReplyTo = m.MessageReference.MessageID
	}
	if m.Thread != nil {
		v.Thread = strings.TrimSpace(m.Thread.ID + " " + m.Thread.Name)
	}
	v.Pinned = m.Pinned
	for _, r := range m.Reactions {
		if r != nil && r.Emoji != nil {
			v.Reactions = append(v.Reactions, fmt.Sprintf("%s x%d", emojiLabel(r.Emoji), r.Count))
		}
	}
	return v
}

func viewBody(m *discordgo.Message) messageBody {
	b := messageBody{Content: m.Content, Components: componentLines(m.Components), Poll: viewPoll(m.Poll)}
	for _, a := range m.Attachments {
		if a != nil {
			b.Attachments = append(b.Attachments, a.Filename+" "+a.URL)
		}
	}
	for _, e := range m.Embeds {
		if e != nil {
			b.Embeds = append(b.Embeds, viewEmbed(e))
		}
	}
	for _, s := range m.StickerItems {
		if s != nil {
			b.Stickers = append(b.Stickers, s.Name)
		}
	}
	return b
}

func viewEmbed(e *discordgo.MessageEmbed) embedView {
	v := embedView{
		Type:        string(e.Type),
		Title:       e.Title,
		Description: e.Description,
		URL:         e.URL,
		Timestamp:   e.Timestamp,
	}
	if e.Author != nil {
		v.Author = e.Author.Name
	}
	if e.Provider != nil {
		v.Provider = e.Provider.Name
	}
	if e.Footer != nil {
		v.Footer = e.Footer.Text
	}
	if e.Image != nil {
		v.Image = e.Image.URL
	}
	if e.Thumbnail != nil {
		v.Thumbnail = e.Thumbnail.URL
	}
	if e.Video != nil {
		v.Video = e.Video.URL
	}
	for _, f := range e.Fields {
		if f != nil {
			v.Fields = append(v.Fields, embedField{Name: f.Name, Value: f.Value, Inline: f.Inline})
		}
	}
	return v
}

func viewPoll(p *discordgo.Poll) *pollView {
	if p == nil {
		return nil
	}
	v := &pollView{Question: p.Question.Text, Multiselect: p.AllowMultiselect, Answers: []string{}}
	if p.Expiry != nil && !p.Expiry.IsZero() {
		v.Expiry = p.Expiry.UTC().Format(time.RFC3339)
	}
	votes := map[int]int{}
	if p.Results != nil {
		v.Finalized = p.Results.Finalized
		for _, c := range p.Results.AnswerCounts {
			if c != nil {
				votes[c.ID] = c.Count
			}
		}
	}
	for _, a := range p.Answers {
		text := ""
		if a.Media != nil {
			text = a.Media.Text
			if text == "" && a.Media.Emoji != nil {
				text = a.Media.Emoji.Name
			}
		}
		v.Answers = append(v.Answers, fmt.Sprintf("%s (%d votes)", text, votes[a.AnswerID]))
	}
	return v
}

// componentLines flattens a message's components into readable lines:
// the text of Components V2 displays, and what buttons and menus offer.
func componentLines(cs []discordgo.MessageComponent) []string {
	var out []string
	var walk func(c discordgo.MessageComponent)
	walk = func(c discordgo.MessageComponent) {
		switch c := c.(type) {
		case *discordgo.ActionsRow:
			for _, x := range c.Components {
				walk(x)
			}
		case *discordgo.Section:
			for _, x := range c.Components {
				walk(x)
			}
			walk(c.Accessory)
		case *discordgo.Container:
			for _, x := range c.Components {
				walk(x)
			}
		case *discordgo.TextDisplay:
			if t := strings.TrimSpace(c.Content); t != "" {
				out = append(out, t)
			}
		case *discordgo.Button:
			label := c.Label
			if label == "" && c.Emoji != nil {
				label = c.Emoji.Name
			}
			line := "[button] " + label
			if c.URL != "" {
				line += " " + c.URL
			}
			if c.Disabled {
				line += " (disabled)"
			}
			out = append(out, line)
		case *discordgo.SelectMenu:
			line := "[select] " + c.Placeholder
			var opts []string
			for _, o := range c.Options {
				opts = append(opts, o.Label)
			}
			if len(opts) > 0 {
				line += ": " + strings.Join(opts, " / ")
			}
			out = append(out, strings.TrimSpace(line))
		case *discordgo.Thumbnail:
			out = append(out, mediaLine("[image]", c.Media.URL, c.Description))
		case *discordgo.MediaGallery:
			for _, it := range c.Items {
				out = append(out, mediaLine("[image]", it.Media.URL, it.Description))
			}
		case *discordgo.FileComponent:
			out = append(out, mediaLine("[file]", c.File.URL, nil))
		}
	}
	for _, c := range cs {
		walk(c)
	}
	return out
}

func mediaLine(kind, url string, desc *string) string {
	line := kind + " " + url
	if desc != nil && *desc != "" {
		line += " " + *desc
	}
	return line
}

var messageTypeNames = map[discordgo.MessageType]string{
	discordgo.MessageTypeRecipientAdd:                          "recipient_add",
	discordgo.MessageTypeRecipientRemove:                       "recipient_remove",
	discordgo.MessageTypeCall:                                  "call",
	discordgo.MessageTypeChannelNameChange:                     "channel_name_change",
	discordgo.MessageTypeChannelIconChange:                     "channel_icon_change",
	discordgo.MessageTypeChannelPinnedMessage:                  "pinned_message",
	discordgo.MessageTypeGuildMemberJoin:                       "member_join",
	discordgo.MessageTypeUserPremiumGuildSubscription:          "boost",
	discordgo.MessageTypeUserPremiumGuildSubscriptionTierOne:   "boost_tier_1",
	discordgo.MessageTypeUserPremiumGuildSubscriptionTierTwo:   "boost_tier_2",
	discordgo.MessageTypeUserPremiumGuildSubscriptionTierThree: "boost_tier_3",
	discordgo.MessageTypeChannelFollowAdd:                      "channel_follow_add",
	discordgo.MessageTypeGuildDiscoveryDisqualified:            "discovery_disqualified",
	discordgo.MessageTypeGuildDiscoveryRequalified:             "discovery_requalified",
	discordgo.MessageTypeThreadCreated:                         "thread_created",
	discordgo.MessageTypeChatInputCommand:                      "slash_command",
	discordgo.MessageTypeThreadStarterMessage:                  "thread_starter",
	discordgo.MessageTypeContextMenuCommand:                    "context_menu_command",
}

// messageTypeName names a message's type, or "" for an ordinary
// message or reply.
func messageTypeName(t discordgo.MessageType) string {
	if t == discordgo.MessageTypeDefault || t == discordgo.MessageTypeReply {
		return ""
	}
	if n, ok := messageTypeNames[t]; ok {
		return n
	}
	return fmt.Sprintf("type_%d", t)
}

// extraText renders what a message carries beside its content and its
// own attachments — embeds, components, poll, stickers and forwarded
// messages — as plain text for the agent's prompt and history.
func extraText(m *discordgo.Message) string {
	parts := bodyExtras(viewBody(m))
	for _, s := range m.MessageSnapshots {
		if s.Message == nil {
			continue
		}
		b := viewBody(s.Message)
		lines := []string{"[forwarded message]"}
		if t := strings.TrimSpace(b.Content); t != "" {
			lines = append(lines, t)
		}
		for _, a := range b.Attachments {
			lines = append(lines, "[file] "+a)
		}
		lines = append(lines, bodyExtras(b)...)
		parts = append(parts, strings.Join(lines, "\n"))
	}
	return strings.Join(parts, "\n")
}

func bodyExtras(b messageBody) []string {
	var parts []string
	for _, e := range b.Embeds {
		if t := embedText(e); t != "" {
			parts = append(parts, t)
		}
	}
	parts = append(parts, b.Components...)
	if p := b.Poll; p != nil {
		parts = append(parts, "[poll] "+p.Question+"\n- "+strings.Join(p.Answers, "\n- "))
	}
	for _, s := range b.Stickers {
		parts = append(parts, "[sticker] "+s)
	}
	return parts
}

func embedText(e embedView) string {
	var lines []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			lines = append(lines, s)
		}
	}
	add(e.Author)
	add(e.Title)
	add(e.URL)
	add(e.Description)
	for _, f := range e.Fields {
		add(f.Name + ": " + f.Value)
	}
	add(e.Footer)
	for _, media := range []struct{ kind, url string }{{"[image] ", e.Image}, {"[thumbnail] ", e.Thumbnail}, {"[video] ", e.Video}} {
		if media.url != "" {
			add(media.kind + media.url)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "[embed] " + strings.Join(lines, "\n")
}

func joinText(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}
