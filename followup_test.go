package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func TestFollowUpWindowConfig(t *testing.T) {
	if cfg := parseConfig(""); cfg.FollowUpWindow != 180*time.Second {
		t.Fatalf("default = %v", cfg.FollowUpWindow)
	}
	if cfg := parseConfig(`{"followUpWindowSeconds":0}`); cfg.FollowUpWindow != 0 {
		t.Fatalf("off = %v", cfg.FollowUpWindow)
	}
	if cfg := parseConfig(`{"followUpWindowSeconds":9999}`); cfg.FollowUpWindow != maxFollowUpSecs*time.Second {
		t.Fatalf("clamp = %v", cfg.FollowUpWindow)
	}
	if cfg := parseConfig(`{"followUpWindowSeconds":-5}`); cfg.FollowUpWindow != 0 {
		t.Fatalf("negative = %v", cfg.FollowUpWindow)
	}
}

// fakeClock drives a bot's channel conversations through time.
func fakeClock(b *Bot) func(time.Duration) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	b.convos.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	return func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
}

func msgWithID(id, channel, content string, mention bool) *discordgo.Message {
	m := guildMsg(channel, content, mention)
	m.ID = id
	return m
}

func TestFollowUpWindow(t *testing.T) {
	b := testBot(t, parseConfig(`{"messageContentIntent":true,"followUpWindowSeconds":60}`))
	advance := fakeClock(b)

	if b.accept(guildMsg(testChan, "just chatting", false)) != nil {
		t.Fatal("followed up before the bot took part in the channel")
	}
	in := b.accept(guildMsg(testChan, "<@"+testSelf+"> hello", true))
	if in == nil || in.ctx.FollowUp || in.sessionKey() != sessionKey(testChan) || in.thread != nil {
		t.Fatalf("mention = %+v", in)
	}

	advance(30 * time.Second)
	in = b.accept(guildMsg(testChan, "and one more thing", false))
	if in == nil || !in.ctx.FollowUp || in.sessionKey() != sessionKey(testChan) || !in.reference {
		t.Fatalf("follow-up = %+v", in)
	}

	// A follow-up does not keep the window open by itself.
	advance(31 * time.Second)
	if b.accept(guildMsg(testChan, "unrelated", false)) != nil {
		t.Fatal("followed up after the window closed")
	}
	// The bot speaking there does.
	b.convos.touch(testChan, sessionKey(testChan), nil)
	advance(59 * time.Second)
	if in := b.accept(guildMsg(testChan, "really?", false)); in == nil || !in.ctx.FollowUp {
		t.Fatalf("follow-up after the bot spoke = %+v", in)
	}

	// A thread is not a channel: it has its own rules.
	if b.accept(guildMsg(testThread, "hi", false)) != nil {
		t.Fatal("followed up in a thread the bot never joined")
	}
	// A follow-up `!stop` stops the channel's conversation.
	if in := b.accept(guildMsg(testChan, "!stop", false)); in == nil || in.sessionKey() != sessionKey(testChan) {
		t.Fatalf("stop = %+v", in)
	}
}

func TestFollowUpWindowNeedsIntentAndMentions(t *testing.T) {
	for _, raw := range []string{
		`{"followUpWindowSeconds":60}`,
		`{"messageContentIntent":true,"followUpWindowSeconds":0}`,
		`{"messageContentIntent":true,"respondToMentions":false}`,
	} {
		b := testBot(t, parseConfig(raw))
		b.convos.start(testChan, sessionKey(testChan), nil)
		if b.accept(guildMsg(testChan, "chatting", false)) != nil {
			t.Fatalf("%s: followed up", raw)
		}
	}
}

func TestFollowUpPrompt(t *testing.T) {
	single := buildSystemPromptExtra(promptContext{FollowUp: true, ChannelID: "1"})
	if !strings.Contains(single, "## Follow-up message\n") || !strings.Contains(single, noReplyToken) {
		t.Fatalf("follow-up prompt = %s", single)
	}
	if strings.Contains(buildSystemPromptExtra(promptContext{ChannelID: "1"}), "Follow-up") {
		t.Fatal("an addressed message was described as a follow-up")
	}
	batched := buildSystemPromptExtra(promptContext{FollowUp: true, Batched: true})
	if !strings.Contains(batched, `labelled "`+followUpLabel+`"`) {
		t.Fatalf("batched follow-up prompt = %s", batched)
	}

	follow := &incoming{text: "lol", msg: &discordgo.Message{ID: "9"}, ctx: promptContext{UserName: "bob", UserID: "2", FollowUp: true}}
	addressed := &incoming{text: "hi", msg: &discordgo.Message{ID: "8"}, ctx: promptContext{UserName: "al", UserID: "1"}}
	got := batchText([]*incoming{addressed, follow})
	if !strings.Contains(got, "[bob (user ID 2), message ID 9, "+followUpLabel+"] lol") || strings.Count(got, followUpLabel) != 1 {
		t.Fatalf("batch = %s", got)
	}
	if !strings.Contains(steerText([]*incoming{follow}), "Take them into account only if") {
		t.Fatal("steered follow-up carries no explanation")
	}
	if strings.Contains(steerText([]*incoming{addressed}), "Take them into account") {
		t.Fatal("steered message explained as a follow-up")
	}
}

// fakeDiscord stands in for Discord's REST API and records the calls
// that change something.
type fakeDiscord struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v"+discordgo.APIVersion)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	body, status := "{}", http.StatusOK
	switch {
	case strings.HasSuffix(path, "/typing"):
		status, body = http.StatusNoContent, ""
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/messages"):
		body = "[]"
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/threads"):
		// channels/{channel}/messages/{message}/threads
		body = fmt.Sprintf(`{"id":%q,"type":11,"name":"t","parent_id":%q}`, parts[3], parts[1])
		f.record(r.Method + " " + path)
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/messages"):
		body = fmt.Sprintf(`{"id":"1","channel_id":%q}`, parts[1])
		f.record(r.Method + " " + path)
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (f *fakeDiscord) record(call string) {
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
}

func (f *fakeDiscord) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

// wireTurns points b at a fake Discord and a kojo that answers every
// turn with reply.
func wireTurns(t *testing.T, b *Bot, reply *string) *fakeDiscord {
	t.Helper()
	fd := &fakeDiscord{}
	b.dg.Client = &http.Client{Transport: fd}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := json.Marshal(map[string]any{"type": "done", "message": map[string]string{"content": *reply}})
		w.Write(append(data, '\n'))
	}))
	t.Cleanup(srv.Close)
	b.kojo = newKojoClient(Env{APIBase: srv.URL, Token: "tok", AgentID: "ag_1"})
	return fd
}

func TestReplyInThreadStartsThreadOnFirstPost(t *testing.T) {
	const mentionID, followID = "710000000000000001", "720000000000000002"
	b := testBot(t, parseConfig(`{"replyInThread":true,"messageContentIntent":true}`))
	reply := noReplyToken
	fd := wireTurns(t, b, &reply)

	mention := b.accept(msgWithID(mentionID, testChan, "<@"+testSelf+"> what is up", true))
	if mention == nil || mention.sessionKey() != sessionKey(mentionID) || mention.replyTo != testChan ||
		mention.thread == nil || mention.thread.name != "what is up" {
		t.Fatalf("mention = %+v", mention)
	}
	// Said in the channel while the answer is being written: the same
	// conversation, not a new one.
	follow := b.accept(msgWithID(followID, testChan, "also this", false))
	if follow == nil || !follow.ctx.FollowUp || follow.sessionKey() != mention.sessionKey() || follow.thread != mention.thread {
		t.Fatalf("follow-up = %+v", follow)
	}
	if stop := b.accept(msgWithID("730000000000000003", testChan, "<@"+testSelf+"> !stop", true)); stop == nil || stop.sessionKey() != mention.sessionKey() {
		t.Fatalf("stop = %+v", stop)
	}

	// Silence leaves no empty thread behind.
	b.runTurn(context.Background(), mention.sessionKey(), []*incoming{mention})
	if calls := fd.take(); len(calls) != 0 {
		t.Fatalf("a silent turn called %v", calls)
	}
	if b.threads.has(mentionID) {
		t.Fatal("a silent turn tracked a thread")
	}

	reply = "hello"
	b.runTurn(context.Background(), mention.sessionKey(), []*incoming{mention})
	want := []string{
		"POST /channels/" + testChan + "/messages/" + mentionID + "/threads",
		"POST /channels/" + mentionID + "/messages",
	}
	if calls := fd.take(); strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls = %v", calls)
	}
	if !b.threads.has(mentionID) || mention.replyTo != mentionID || mention.reference || !mention.ctx.IsThread {
		t.Fatalf("after the thread started: %+v", mention)
	}
	// The thread is the conversation's session from now on.
	if b.dg.State.ChannelAdd(&discordgo.Channel{ID: mentionID, GuildID: testGuild, Type: discordgo.ChannelTypeGuildPublicThread, ParentID: testChan}) != nil {
		t.Fatal("could not add the thread")
	}
	inThread := b.accept(msgWithID("740000000000000004", mentionID, "thanks", false))
	if inThread == nil || inThread.sessionKey() != mention.sessionKey() {
		t.Fatalf("message in the thread = %+v", inThread)
	}

	// A follow-up from the channel joins the thread that now exists.
	b.runTurn(context.Background(), follow.sessionKey(), []*incoming{follow})
	if calls := fd.take(); len(calls) != 1 || calls[0] != "POST /channels/"+mentionID+"/messages" {
		t.Fatalf("follow-up calls = %v", calls)
	}
}

func TestPostKeepsChannelWindowOpen(t *testing.T) {
	b := testBot(t, parseConfig(`{"messageContentIntent":true,"followUpWindowSeconds":60}`))
	advance := fakeClock(b)
	reply := "sure"
	fd := wireTurns(t, b, &reply)

	in := b.accept(guildMsg(testChan, "<@"+testSelf+"> hi", true))
	advance(50 * time.Second)
	b.runTurn(context.Background(), in.sessionKey(), []*incoming{in})
	if calls := fd.take(); len(calls) != 1 || calls[0] != "POST /channels/"+testChan+"/messages" {
		t.Fatalf("calls = %v", calls)
	}
	advance(50 * time.Second)
	follow := b.accept(guildMsg(testChan, "thanks!", false))
	if follow == nil || !follow.ctx.FollowUp {
		t.Fatal("the bot's answer did not keep the window open")
	}
	// Silence does not.
	reply = noReplyToken
	b.runTurn(context.Background(), follow.sessionKey(), []*incoming{follow})
	advance(11 * time.Second)
	if b.accept(guildMsg(testChan, "anyway", false)) != nil {
		t.Fatal("a silent turn kept the window open")
	}
}
