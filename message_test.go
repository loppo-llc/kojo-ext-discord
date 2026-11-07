package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// A message as the REST API returns it: a bot post whose content is
// empty and whose text lives in an embed and Components V2.
const embedMessageJSON = `{
  "id": "800000000000000008", "channel_id": "200000000000000002", "type": 0,
  "content": "", "timestamp": "2026-11-07T10:00:00+00:00",
  "edited_timestamp": "2026-11-07T10:05:00+00:00",
  "author": {"id": "900000000000000009", "username": "ci", "bot": true},
  "embeds": [{
    "type": "rich", "title": "Build failed", "description": "main @ abc123",
    "url": "https://ci.example/1",
    "author": {"name": "CI"}, "footer": {"text": "took 3m"},
    "fields": [{"name": "Step", "value": "go test", "inline": true}, {"name": "Error", "value": "TestX timed out"}]
  }],
  "components": [
    {"type": 17, "components": [
      {"type": 10, "content": "## Deploy?"},
      {"type": 9, "components": [{"type": 10, "content": "staging is ready"}],
       "accessory": {"type": 2, "style": 5, "label": "Open", "url": "https://staging.example"}}
    ]},
    {"type": 1, "components": [{"type": 2, "style": 1, "label": "Approve", "custom_id": "ok"}]}
  ],
  "sticker_items": [{"id": "1", "name": "thumbs", "format_type": 1}],
  "poll": {
    "question": {"text": "Ship it?"},
    "answers": [{"answer_id": 1, "poll_media": {"text": "yes"}}, {"answer_id": 2, "poll_media": {"text": "no"}}],
    "allow_multiselect": false,
    "results": {"is_finalized": false, "answer_counts": [{"id": 1, "count": 3, "me_voted": false}]}
  },
  "mentions": [{"id": "100000000000000001", "username": "alice", "global_name": "Alice"}],
  "thread": {"id": "300000000000000003", "name": "build-1", "type": 11}
}`

func TestViewMessageKeepsEmbedsComponentsPollStickers(t *testing.T) {
	var m discordgo.Message
	if err := json.Unmarshal([]byte(embedMessageJSON), &m); err != nil {
		t.Fatal(err)
	}
	v := viewMessage(&m)
	if len(v.Embeds) != 1 {
		t.Fatalf("embeds = %+v", v.Embeds)
	}
	e := v.Embeds[0]
	if e.Title != "Build failed" || e.Description != "main @ abc123" || e.Author != "CI" || e.Footer != "took 3m" || e.URL != "https://ci.example/1" {
		t.Fatalf("embed = %+v", e)
	}
	if len(e.Fields) != 2 || e.Fields[0] != (embedField{"Step", "go test", true}) || e.Fields[1].Value != "TestX timed out" {
		t.Fatalf("fields = %+v", e.Fields)
	}
	wantComp := []string{"## Deploy?", "staging is ready", "[button] Open https://staging.example", "[button] Approve"}
	if strings.Join(v.Components, "|") != strings.Join(wantComp, "|") {
		t.Fatalf("components = %q", v.Components)
	}
	if v.Poll == nil || v.Poll.Question != "Ship it?" || strings.Join(v.Poll.Answers, ",") != "yes (3 votes),no (0 votes)" {
		t.Fatalf("poll = %+v", v.Poll)
	}
	if len(v.Stickers) != 1 || v.Stickers[0] != "thumbs" {
		t.Fatalf("stickers = %v", v.Stickers)
	}
	if v.Edited != "2026-11-07T10:05:00Z" || v.Thread != "300000000000000003 build-1" || v.Type != "" {
		t.Fatalf("meta = edited %q thread %q type %q", v.Edited, v.Thread, v.Type)
	}
	if len(v.Mentions) != 1 || v.Mentions[0] != "100000000000000001 Alice" {
		t.Fatalf("mentions = %v", v.Mentions)
	}

	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"embeds":[{`, `"title":"Build failed"`, `"fields":[{"name":"Step","value":"go test","inline":true}`, `"components":[`, `"poll":{`, `"content":""`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("JSON lacks %s: %s", key, raw)
		}
	}
}

func TestViewMessageForwardAndType(t *testing.T) {
	m := &discordgo.Message{
		ID: "1", ChannelID: testChan, Author: &discordgo.User{ID: testUser},
		MessageReference: &discordgo.MessageReference{Type: discordgo.MessageReferenceTypeForward, MessageID: "5"},
		MessageSnapshots: []discordgo.MessageSnapshot{{Message: &discordgo.Message{
			Content:     "original text",
			Embeds:      []*discordgo.MessageEmbed{{Title: "inner"}},
			Attachments: []*discordgo.MessageAttachment{{Filename: "a.png", URL: "https://cdn/a.png"}},
		}}},
	}
	v := viewMessage(m)
	if v.ReplyTo != "" {
		t.Fatalf("a forward is not a reply: %q", v.ReplyTo)
	}
	if len(v.Forwarded) != 1 || v.Forwarded[0].Content != "original text" || v.Forwarded[0].Embeds[0].Title != "inner" || len(v.Forwarded[0].Attachments) != 1 {
		t.Fatalf("forwarded = %+v", v.Forwarded)
	}
	if got := messageTypeName(discordgo.MessageTypeThreadCreated); got != "thread_created" {
		t.Fatalf("type = %q", got)
	}
	if got := messageTypeName(discordgo.MessageType(99)); got != "type_99" {
		t.Fatalf("unknown type = %q", got)
	}
}

func TestHistoryAndAcceptReadEmbedsAndForwards(t *testing.T) {
	var embedOnly discordgo.Message
	if err := json.Unmarshal([]byte(embedMessageJSON), &embedOnly); err != nil {
		t.Fatal(err)
	}
	h := toHistory([]*discordgo.Message{&embedOnly}, "")
	if len(h) != 1 || !strings.Contains(h[0].Text, "[embed] CI\nBuild failed") || !strings.Contains(h[0].Text, "Error: TestX timed out") ||
		!strings.Contains(h[0].Text, "## Deploy?") || !strings.Contains(h[0].Text, "[poll] Ship it?\n- yes (3 votes)") {
		t.Fatalf("history = %+v", h)
	}

	b := testBot(t, parseConfig(`{"respondToDMs":true}`))
	fwd := &discordgo.Message{
		ID: "1", ChannelID: "600000000000000006", Author: &discordgo.User{ID: testUser},
		MessageSnapshots: []discordgo.MessageSnapshot{{Message: &discordgo.Message{Content: "look at this"}}},
	}
	in := b.accept(fwd)
	if in == nil || in.text != "[forwarded message]\nlook at this" {
		t.Fatalf("forward = %+v", in)
	}

	// A mention with only a sticker says what the sticker was.
	st := guildMsg(testChan, "<@"+testSelf+">", true)
	st.StickerItems = []*discordgo.StickerItem{{Name: "wave"}}
	if in := b.accept(st); in == nil || in.text != "[sticker] wave" {
		t.Fatalf("sticker = %+v", in)
	}
	// In a tracked thread a poll with no text is still a message.
	b.threads.add(testThread)
	poll := guildMsg(testThread, "", false)
	poll.Poll = &discordgo.Poll{Question: discordgo.PollMedia{Text: "lunch?"}}
	if in := b.accept(poll); in == nil || !strings.HasPrefix(in.text, "[poll] lunch?") {
		t.Fatalf("poll in tracked thread = %+v", in)
	}
	// A sticker beside !stop does not hide the command.
	stop := guildMsg(testThread, "!stop", false)
	stop.StickerItems = []*discordgo.StickerItem{{Name: "bye"}}
	if in := b.accept(stop); in == nil || in.text != stopCommand {
		t.Fatalf("stop = %+v", in)
	}

}
