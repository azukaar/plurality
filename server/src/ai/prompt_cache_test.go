package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/miniapps"
	"github.com/azukaar/plurality/src/storage"
	"github.com/azukaar/plurality/src/utils"
)

func setup(t *testing.T) {
	t.Helper()
	t.Setenv("USER_DATA_STORAGE", t.TempDir())
	storage.Init()
	Models.mu.Lock()
	old := Models.byName
	Models.byName = map[string]ModelEntry{
		"tools":  {Name: "tools", Mode: "chat", SupportsFunctionCalling: true},
		"vision": {Name: "vision", Mode: "chat", SupportsFunctionCalling: true, SupportsVision: true},
		"plain":  {Name: "plain", Mode: "chat"},
	}
	Models.mu.Unlock()
	t.Cleanup(func() {
		Models.mu.Lock()
		Models.byName = old
		Models.mu.Unlock()
	})
}

func blob(t *testing.T, size int, ext string) string {
	t.Helper()
	url, err := storage.SaveBlob("u", make([]byte, size), ext)
	if err != nil {
		t.Fatal(err)
	}
	return url
}

func imagePart(url string) utils.ContentPart {
	return utils.ContentPart{Type: "image_url", ImageURL: &utils.ContentImageURL{URL: url}}
}

func textPart(text string) utils.ContentPart { return utils.ContentPart{Type: "text", Text: text} }

var clock = 0

func message(role string, parts ...utils.ContentPart) utils.Message {
	clock++
	return utils.Message{
		Role:      role,
		Content:   utils.NewPartsContent(parts),
		Timestamp: fmt.Sprintf("2026-01-02T%02d:%02d:00+01:00", clock/60%24, clock%60),
	}
}

func toolCall(id, name string) utils.Message {
	m := message("assistant")
	m.ToolCalls = []utils.ToolCall{{ID: id, Type: "function", Function: utils.FunctionCall{Name: name, Arguments: "{}"}}}
	return m
}

func toolResult(id, name string, parts ...utils.ContentPart) utils.Message {
	m := message("tool", parts...)
	m.ToolCallID, m.Name = id, name
	return m
}

func checkpoint(summary string) []utils.Message {
	return []utils.Message{
		toolCall("eco_1", utils.EcoCheckpointToolName),
		toolResult("eco_1", utils.EcoCheckpointToolName, textPart(summary)),
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestPromptPrefixIsStable replays a conversation and checks that each request
// starts with the whole previous one, which is what prompt caches match on.
func TestPromptPrefixIsStable(t *testing.T) {
	setup(t)
	history := []utils.Message{
		message("user", textPart("hello")),
		message("assistant", textPart("hi")),
		message("user", textPart("look"), utils.ContentPart{Type: "snippet", Filename: "a.go", Text: strings.Repeat("a", 10*kb)}),
		message("assistant", textPart(strings.Repeat("long answer ", 6*kb))),
		message("user", textPart("and this"), utils.ContentPart{Type: "snippet", Filename: "b.go", Text: strings.Repeat("b", 30*kb)}),
		toolCall("t1", "fs_read"),
		toolResult("t1", "fs_read", textPart(strings.Repeat("c", 80*kb))),
		toolCall("t2", "conversation_attachments"),
		toolResult("t2", "conversation_attachments", textPart(strings.Repeat("c", 40*kb))),
		message("assistant", textPart("done")),
		message("user", textPart("a photo"), imagePart(blob(t, 200*kb, "png"))),
		toolCall("t3", "generate_image"),
		toolResult("t3", "generate_image", imagePart(blob(t, 100*kb, "png"))),
		toolCall("t4", "conversation_attachments"),
		toolResult("t4", "conversation_attachments", imagePart(blob(t, 100*kb, "png")), textPart("[Retrieved image]")),
		message("assistant", textPart("nice")),
		message("user", textPart("a report"), utils.ContentPart{Type: "pdf", Filename: "r.pdf", Text: blob(t, 20*kb, "pdf")}),
		message("assistant", textPart("read")),
		message("user", textPart("1")), message("assistant", textPart("1")),
		message("user", textPart("2")), message("assistant", textPart("2")),
		message("user", textPart("3")),
	}

	model := utils.Model{Name: "vision", Tools: map[string]string{
		"roll_dice": "true", "web": "true", "client_a": "true", "client_b": "true", "client_c": "true",
		"filesystem_server__fs_read": "true", "filesystem_server__fs_write": "true",
	}}
	clientTools := []utils.FunctionToolsRequest{
		{Name: "client_a"}, {Name: "client_b"}, {Name: "client_c"}, {Name: "client_off_1"}, {Name: "client_off_2"},
	}
	skills := []string{"one", "two", "three", "four"}

	for _, eco := range []bool{true, false} {
		t.Run(fmt.Sprintf("eco=%v", eco), func(t *testing.T) {
			var prev StandardChatRequest
			for n := 1; n <= len(history); n++ {
				last := history[n-1]
				if last.Role == "assistant" {
					continue // the LLM is called after user messages and tool results
				}
				rand.Shuffle(len(clientTools), func(i, j int) { clientTools[i], clientTools[j] = clientTools[j], clientTools[i] })
				rand.Shuffle(len(skills), func(i, j int) { skills[i], skills[j] = skills[j], skills[i] })

				conv := utils.Conversation{ID: "c", UserID: "u", Messages: history[:n], ModelSelected: utils.ModelSelected{EcoMode: eco}}
				ctx := context.WithValue(context.Background(), "userID", "u")
				req, err := buildChatRequest(ctx, model, conv, ChatPayload{ClientSideTools: clientTools, AvailableSkills: skills})
				if err != nil {
					t.Fatal(err)
				}
				if prev.Messages != nil {
					if toJSON(t, req.Tools) != toJSON(t, prev.Tools) {
						t.Fatalf("after message %d: tools changed", n)
					}
					for i := range prev.Messages {
						if got, want := toJSON(t, req.Messages[i]), toJSON(t, prev.Messages[i]); got != want {
							t.Fatalf("after message %d: message %d (%s) changed from %.300s\nto %.300s", n, i, prev.Messages[i].Role, want, got)
						}
					}
				}
				prev = req
			}
		})
	}
}

// Clients send the preset with user messages, but not with tool results or
// approvals. The conversation remembers it.
func TestPresetPromptSurvivesToolResults(t *testing.T) {
	setup(t)
	app, err := miniapps.Create("u", utils.MiniApp{ID: "pirate", Name: "Pirate", Prompt: map[string]string{"en": "Talk like a pirate."}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), "userID", "u")
	conv := utils.Conversation{ID: "c", UserID: "u", MiniApp: app, Messages: []utils.Message{message("user", textPart("hi"))}}

	var prompts []string
	for _, payload := range []ChatPayload{{MiniApp: *app}, {}} {
		req, err := buildChatRequest(ctx, utils.Model{Name: "tools"}, conv, payload)
		if err != nil {
			t.Fatal(err)
		}
		prompts = append(prompts, toJSON(t, req.Messages[0]))
	}
	if !strings.Contains(prompts[0], "Talk like a pirate.") || prompts[0] != prompts[1] {
		t.Errorf("system prompt changed from %.200s\nto %.200s", prompts[0], prompts[1])
	}
}

func TestAttachmentPolicy(t *testing.T) {
	setup(t)
	big := "HEAD" + strings.Repeat("x", 60*kb) + "TAIL"
	conv := utils.Conversation{ID: "c", Messages: []utils.Message{
		message("user", utils.ContentPart{Type: "snippet", Text: strings.Repeat("s", 40*kb)}),
		message("user", utils.ContentPart{Type: "snippet", Text: big}),
		message("assistant", textPart(big)),
		toolResult("t", "web", textPart(big)),
		message("user", utils.ContentPart{Type: "pdf", Text: blob(t, 5*kb, "pdf")}),
		message("user", imagePart(blob(t, 300*kb, "png"))),
		toolResult("t", "generate_image", imagePart(blob(t, 5*kb, "png"))),
	}}

	got := visibleMessages(conv, utils.Model{Name: "vision"})
	if len(got[0].ContentParts()[0].Text) != 40*kb {
		t.Error("attachment under the limit should be inline")
	}
	for _, i := range []int{1, 3} {
		text := got[i].ContentParts()[0].Text
		if !strings.Contains(text, "Attachment omitted: att_") || len(text) > 3*kb {
			t.Errorf("message %d: want a short placeholder, got %d bytes", i, len(text))
		}
		if !strings.Contains(text, "HEAD") || !strings.HasSuffix(text, "TAIL") {
			t.Errorf("message %d: placeholder should show both ends", i)
		}
	}
	if got[2].TextContent() != big {
		t.Error("the model's own answer should be left alone")
	}
	if !strings.Contains(got[4].TextContent(), "read_document") {
		t.Errorf("document should be a placeholder, got %.100q", got[4].TextContent())
	}
	if !got[5].HasImages() || got[5].TextContent() != "[Attachment att_5]" {
		t.Errorf("user image should be inline with its ID, got %q", got[5].TextContent())
	}
	if got[6].HasImages() || !strings.Contains(got[6].TextContent(), "att_6") {
		t.Error("tool image should be a placeholder")
	}

	// Nothing can be fetched back without tools or without a stored conversation.
	stateless := conv
	stateless.ID = ""
	for name, got := range map[string][]utils.Message{
		"model without tools": visibleMessages(conv, utils.Model{Name: "plain"}),
		"stateless API":       visibleMessages(stateless, utils.Model{Name: "vision"}),
	} {
		if got[1].ContentParts()[0].Text != big || !got[5].HasImages() {
			t.Errorf("%s: attachments should all be inline", name)
		}
	}
}

// The checkpoint is the only trace left of the compacted messages, and the IDs
// shown to the model must be the ones the attachment tools resolve.
func TestCheckpointIsKeptAndDoesNotRenumber(t *testing.T) {
	setup(t)
	big := strings.Repeat("x", 60*kb)
	summary := strings.Repeat("summary ", 8*kb)
	messages := []utils.Message{message("user", textPart(big)), message("assistant", textPart("ok"))}
	messages = append(messages, checkpoint(summary)...)
	for i := 0; i < 4; i++ {
		messages = append(messages, message("user", textPart(big)), message("assistant", textPart("ok")))
	}

	conv := utils.Conversation{ID: "c", Messages: messages, ModelSelected: utils.ModelSelected{EcoMode: true}}
	got := visibleMessages(conv, utils.Model{Name: "tools"})
	if got[1].TextContent() != summary {
		t.Errorf("checkpoint summary was replaced by %.100q", got[1].TextContent())
	}
	if !strings.Contains(got[2].TextContent(), "att_1 ") {
		t.Errorf("want att_1 (second attachment of the full history), got %.100q", got[2].TextContent())
	}
	index := utils.BuildAttachmentIndex(messages, nil)
	if len(index.Items) != 5 || index.Items[1].MessageIndex != 4 {
		t.Errorf("unexpected index: %+v", index.Items)
	}
}

func TestOldImagesAreDroppedInBatches(t *testing.T) {
	setup(t)
	url := blob(t, 3*1024*kb, "png")
	var messages []utils.Message
	prev, drops := 0, 0
	for i := 0; i < 20; i++ {
		messages = append(messages, message("user", imagePart(url)))
		shown := 0
		out := applyAttachmentPolicy(messages, true)
		for _, m := range out {
			if m.HasImages() {
				shown++
			}
		}
		if !out[i].HasImages() {
			t.Fatalf("image %d was dropped on arrival", i)
		}
		if shown*3*1024*kb > maxImageBytes {
			t.Fatalf("%d images shown, over the limit", shown)
		}
		if shown <= prev {
			drops++
		}
		prev = shown
	}
	if drops == 0 || drops > 5 {
		t.Errorf("history changed %d times in 20 turns", drops)
	}
}

func TestParallelToolResultsStayTogether(t *testing.T) {
	setup(t)
	call := toolCall("a", "conversation_attachments")
	call.ToolCalls = append(call.ToolCalls, utils.ToolCall{ID: "b", Type: "function", Function: utils.FunctionCall{Name: "web"}})
	conv := utils.Conversation{ID: "c", Messages: []utils.Message{
		message("user", textPart("go")), call,
		toolResult("a", "conversation_attachments", imagePart(blob(t, 10*kb, "png"))),
		toolResult("b", "web", textPart("result")),
	}}
	var roles []string
	for _, m := range visibleMessages(conv, utils.Model{Name: "vision"}) {
		roles = append(roles, m.Role)
	}
	if got := strings.Join(roles, " "); got != "user assistant tool tool user" {
		t.Errorf("got %s", got)
	}
}

func TestSelectModelIgnoresCompactedImages(t *testing.T) {
	setup(t)
	selected := utils.ModelSelected{Text: &utils.Model{Name: "tools"}, Vision: &utils.Model{Name: "vision"}, EcoMode: true}
	messages := []utils.Message{message("user", imagePart(blob(t, 10*kb, "png"))), message("assistant", textPart("a cat"))}
	for i := 0; i < 3; i++ {
		messages = append(messages, message("user", textPart("more")), message("assistant", textPart("ok")))
	}
	if got := SelectModel(selected, utils.Conversation{ID: "c", Messages: messages, ModelSelected: selected}); got.Name != "vision" {
		t.Errorf("image in context: got %s", got.Name)
	}
	compacted := append(append(append([]utils.Message{}, messages[:2]...), checkpoint("a cat photo")...), messages[2:]...)
	if got := SelectModel(selected, utils.Conversation{ID: "c", Messages: compacted, ModelSelected: selected}); got.Name != "tools" {
		t.Errorf("image compacted away: got %s", got.Name)
	}
}

func TestSentAt(t *testing.T) {
	if got := sentAt(utils.Message{Timestamp: "2026-12-18T21:05:33+01:00"}); got != "[Sent: Fri 2026-12-18 21:05 +01:00]" {
		t.Errorf("got %q", got)
	}
	if got := sentAt(utils.Message{}); got != "" {
		t.Errorf("no timestamp: got %q", got)
	}
}

// TestCompactionIsRare runs a long conversation through repeated compactions.
// Each one rewrites the history, so it must free enough room to last a while.
func TestCompactionIsRare(t *testing.T) {
	const trigger, target, system, perTurn, summary = 100000, 50000, 5000, 4000, 3000
	var messages []utils.Message
	checkpointEnd, compactions := -1, 0

	for turn := 1; turn <= 200; turn++ {
		messages = append(messages, utils.Message{Role: "user"})
		tokens := system
		if checkpointEnd >= 0 {
			tokens += summary
		}
		for _, m := range messages[checkpointEnd+1:] {
			if m.Role == "user" {
				tokens += perTurn
			}
		}
		messages = append(messages, utils.Message{Role: "assistant", PromptTokens: tokens})
		if tokens > trigger+perTurn {
			t.Fatalf("turn %d: prompt grew to %d tokens", turn, tokens)
		}
		if tokens <= trigger {
			continue
		}
		cutoff := findCutoffIndex(messages, tokens, target, checkpointEnd)
		if cutoff < 0 {
			t.Fatalf("turn %d: no cutoff at %d tokens", turn, tokens)
		}
		compactions++
		// Same as ReplaceCheckpoint: the old pair goes, the new one lands at cutoff.
		var next []utils.Message
		for i, m := range messages {
			if i == cutoff {
				checkpointEnd = len(next) + 1
				next = append(next, checkpoint("s")...)
			}
			if !utils.IsCheckpointMessage(m) {
				next = append(next, m)
			}
		}
		messages = next
	}
	// 200 turns of 4k tokens, at least ~40k freed each time.
	if compactions < 10 || compactions > 20 {
		t.Errorf("%d compactions in 200 turns", compactions)
	}
}
