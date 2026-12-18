package ai

import (
	"encoding/base64"
	"fmt"
	"unicode/utf8"

	"github.com/azukaar/plurality/src/docsupport"
	"github.com/azukaar/plurality/src/storage"
	"github.com/azukaar/plurality/src/utils"
)

const kb = 1024

// previewBytes is how much of each end of an omitted text the placeholder shows.
// A long paste usually has the user's actual request at one end or the other.
const previewBytes = 1 * kb

// Providers cap the size of a request (Anthropic: 32 MB, base64 included).
// Past maxImageBytes the oldest images are dropped until half is left, so the
// history changes once in a while rather than with every new image.
const maxImageBytes = 16 * 1024 * kb

// PrepareMessagesForAI returns the messages to send to the provider: the
// history as the eco setting shows it, with oversized attachments replaced by
// placeholders and images loaded from disk.
//
// Every message must come out the same on each call for the provider's prompt
// cache to match. What becomes of a message may depend on the message itself and
// on those before it, never on how many came after. The exceptions are
// compaction and dropping images, which are rare by design.
func PrepareMessagesForAI(conv utils.Conversation, model utils.Model) []utils.Message {
	return reInflateImageURLs(visibleMessages(conv, model))
}

// visibleMessages is PrepareMessagesForAI without reading the images.
func visibleMessages(conv utils.Conversation, model utils.Model) []utils.Message {
	// Placeholders are only useful to a model that can call the tools, on a
	// conversation those tools can load.
	canRecall := conv.ID != "" && Models.IsActionModel(model.Name)

	// The policy runs on the full history: attachment IDs are positional.
	messages := applyAttachmentPolicy(conv.Messages, canRecall)
	messages = filterCheckpointsForRequest(messages, conv.ModelSelected.EcoMode)
	return moveToolImages(messages)
}

// applyAttachmentPolicy decides what the model sees of each attachment:
//
//   - Text up to MaxInlineAttachmentBytes stays inline. Longer text is always
//     replaced by a placeholder, from the first turn.
//   - Documents (PDF, DOCX...) are always a placeholder. They are binary files,
//     read with read_document.
//   - Images uploaded by the user or fetched with conversation_attachments stay
//     inline. Images returned by other tools are always a placeholder.
//
// When canRecall is false nothing can be fetched back, so everything stays
// inline except tool images, which are dropped.
//
// The input is not modified.
func applyAttachmentPolicy(messages []utils.Message, canRecall bool) []utils.Message {
	type position struct{ msg, part int }
	index := utils.BuildAttachmentIndex(messages, storage.FileSizeFromURL)
	attachments := make(map[position]utils.AttachmentMeta, len(index.Items))
	for _, att := range index.Items {
		attachments[position{att.MessageIndex, att.PartIndex}] = att
	}

	type inlineImage struct {
		position
		size int
	}
	var images []inlineImage // oldest first
	imageBytes := 0
	dropped := map[position]bool{}

	for i, msg := range messages {
		for j, part := range msg.ContentParts() {
			if part.Type != "image_url" || part.ImageURL == nil || !showsImages(msg) {
				continue
			}
			size := len(part.ImageURL.URL)
			if storage.IsInternalURL(part.ImageURL.URL) {
				size = int(storage.FileSizeFromURL(part.ImageURL.URL))
			}
			images = append(images, inlineImage{position{i, j}, size})
			imageBytes += size
			if imageBytes <= maxImageBytes {
				continue
			}
			for len(images) > 1 && imageBytes > maxImageBytes/2 {
				dropped[images[0].position] = true
				imageBytes -= images[0].size
				images = images[1:]
			}
		}
	}

	result := make([]utils.Message, len(messages))
	for i, msg := range messages {
		result[i] = msg
		parts := msg.ContentParts()
		newParts := make([]utils.ContentPart, 0, len(parts))
		changed := false
		replace := func(text string) {
			newParts = append(newParts, utils.ContentPart{Type: "text", Text: text})
			changed = true
		}

		for j, part := range parts {
			pos := position{i, j}
			att, isAttachment := attachments[pos]

			switch {
			case part.Type == "image_url" && dropped[pos]:
				if isAttachment && canRecall {
					replace(placeholder(att))
				} else {
					replace("[An older image was removed to keep the request within size limits.]")
				}

			case part.Type == "image_url" && !showsImages(msg):
				if isAttachment && canRecall {
					replace(placeholder(att))
				} else {
					changed = true
				}

			case part.Type == "image_url" && isAttachment && canRecall:
				// Give the model the ID it needs to refer to the image, to edit
				// it for example.
				replace(attachmentLabel(att))
				newParts = append(newParts, part)

			case !isAttachment || !canRecall || part.Type == "image_url" || msg.Role == "assistant":
				newParts = append(newParts, part)

			case docsupport.IsDocumentType(att.Type):
				replace(placeholder(att))

			case att.Size > utils.MaxInlineAttachmentBytes:
				replace(placeholder(att) + preview(part.Text))

			default:
				newParts = append(newParts, part)
			}
		}

		if changed {
			result[i].Content = utils.NewPartsContent(newParts)
		}
	}
	return result
}

// showsImages reports whether the images of a message are meant for the model to
// look at, rather than produced for the user.
func showsImages(msg utils.Message) bool {
	return msg.Role == "user" || (msg.Role == "tool" && msg.Name == "conversation_attachments")
}

func attachmentLabel(att utils.AttachmentMeta) string {
	if att.Filename != "" {
		return fmt.Sprintf("[Attachment %s: %s]", att.ID, att.Filename)
	}
	return fmt.Sprintf("[Attachment %s]", att.ID)
}

func placeholder(att utils.AttachmentMeta) string {
	desc := att.Type
	if att.Ext != "" {
		desc = att.Ext
	}
	if att.Filename != "" {
		desc = att.Filename + ", " + desc
	}
	if docsupport.IsDocumentType(att.Type) {
		return fmt.Sprintf(
			"[Document omitted: %s (%s, %d bytes). Use the \"read_document\" function to extract and read its text content, or \"search_document\" to search it.]",
			att.ID, desc, att.Size,
		)
	}
	return fmt.Sprintf(
		"[Attachment omitted: %s (%s, %d bytes). Use the \"conversation_attachments\" function to retrieve it.]",
		att.ID, desc, att.Size,
	)
}

// preview returns both ends of an omitted text.
func preview(text string) string {
	head, tail := previewBytes, len(text)-previewBytes
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return fmt.Sprintf("\nIt starts with:\n%s\n[...]\nIt ends with:\n%s", text[:head], text[tail:])
}

// moveToolImages moves image parts from tool results into user messages so the
// AI can see them. LLM APIs don't support images inside tool results — only in
// user messages. This only modifies the ephemeral copy, not the DB.
func moveToolImages(messages []utils.Message) []utils.Message {
	result := make([]utils.Message, 0, len(messages))
	var imageParts []utils.ContentPart
	flush := func() {
		if len(imageParts) > 0 {
			result = append(result, utils.Message{
				Role:    "user",
				Content: utils.NewPartsContent(imageParts),
			})
			imageParts = nil
		}
	}
	for _, msg := range messages {
		if msg.Role != "tool" {
			// Not before: the results of parallel tool calls must stay together.
			flush()
		}
		if msg.Role != "tool" || !msg.HasImages() {
			result = append(result, msg)
			continue
		}
		var toolParts []utils.ContentPart
		for _, part := range msg.ContentParts() {
			if part.Type == "image_url" {
				imageParts = append(imageParts, part)
			} else {
				toolParts = append(toolParts, part)
			}
		}
		// Keep tool result with text only, add pointer if no text remains
		if len(toolParts) == 0 {
			toolParts = []utils.ContentPart{{Type: "text", Text: "See attached image in next user message."}}
		}
		msg.Content = utils.NewPartsContent(toolParts)
		result = append(result, msg)
	}
	flush()
	return result
}

// reInflateImageURLs reads image files from disk for any ContentPart that uses
// an internal /attachments/... URL, converting back to a data: URI.
// This is called on the ephemeral copy of messages before sending to LLMs.
func reInflateImageURLs(messages []utils.Message) []utils.Message {
	for i, msg := range messages {
		parts := msg.ContentParts()
		if len(parts) == 0 {
			continue
		}

		changed := false
		newParts := make([]utils.ContentPart, len(parts))
		copy(newParts, parts)

		for j, part := range newParts {
			if part.Type == "image_url" && part.ImageURL != nil && storage.IsInternalURL(part.ImageURL.URL) {
				data, mimeType, err := storage.ReadBlob(part.ImageURL.URL)
				if err != nil {
					utils.Error("[Attachments] Error reading blob for re-inflation", err)
					// Replace with text so the LLM doesn't see an opaque internal URL
					newParts[j] = utils.ContentPart{
						Type: "text",
						Text: "[Image unavailable: file could not be read from storage]",
					}
					changed = true
					continue
				}
				b64 := base64.StdEncoding.EncodeToString(data)
				newParts[j].ImageURL = &utils.ContentImageURL{
					URL: fmt.Sprintf("data:%s;base64,%s", mimeType, b64),
				}
				changed = true
			}
		}

		if changed {
			messages[i].Content = utils.NewPartsContent(newParts)
		}
	}
	return messages
}
