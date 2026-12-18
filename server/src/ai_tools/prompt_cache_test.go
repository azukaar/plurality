package ai_tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/azukaar/plurality/src/utils"
)

func TestToolOrderIsStable(t *testing.T) {
	model := utils.Model{Tools: map[string]string{}}
	for id, tool := range Registry {
		if tool.BundleName == "" {
			model.Tools[id] = "true"
		}
	}
	render := func() string {
		data, err := json.Marshal(GetRequests("u", model, nil, true, true))
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + GetDisabledToolsSummary("u", model, nil)
	}
	want := render()
	for i := 0; i < 50; i++ {
		if render() != want {
			t.Fatal("the same selection gave another tool list")
		}
	}
}

// A recalled attachment stays in context, so a call returns a bounded amount and
// the rest can be read by asking for the next range.
func TestRecallIsPaged(t *testing.T) {
	text := strings.Repeat("é0123456789", 12*1024) // ~144 KB, with multi-byte characters
	conv := utils.Conversation{ID: "c", Messages: []utils.Message{
		{Role: "user", Content: utils.NewTextContent(text)},
	}}

	var read strings.Builder
	for calls := 0; read.Len() < len(text); calls++ {
		if calls == 5 {
			t.Fatal("too many calls")
		}
		list, _ := json.Marshal([]map[string]any{{"id": "att_0", "from": read.Len()}})
		args, _ := json.Marshal(map[string]string{"mode": "get", "attachments": string(list)})
		header, body, _ := strings.Cut(execConversationAttachments(context.Background(), string(args), conv).TextContent(), "\n")
		if want := fmt.Sprintf("bytes %d-%d of %d", read.Len(), read.Len()+len(body), len(text)); !strings.Contains(header, want) {
			t.Fatalf("header %q does not say %q", header, want)
		}
		if len(body) > utils.MaxInlineAttachmentBytes {
			t.Fatalf("got %d bytes in one call", len(body))
		}
		read.WriteString(body)
	}
	if read.String() != text {
		t.Error("pages don't add up to the attachment")
	}

	args, _ := json.Marshal(map[string]string{"mode": "get", "attachments": `[{"id":"att_0"},{"id":"att_0"}]`})
	total := 0
	for _, part := range execConversationAttachments(context.Background(), string(args), conv).ContentParts() {
		total += len(part.Text)
	}
	if total > utils.MaxInlineAttachmentBytes+1024 {
		t.Errorf("the limit is per call, got %d bytes", total)
	}
}
