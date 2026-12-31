package session

import (
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"strings"
)

// PendingImage is one prepared image that has not been written yet.
type PendingImage struct {
	Name   string // caption label
	Data   []byte // PrepareImage output
	Width  int
	Height int
}

// ImagesDir returns the directory holding this session's image blobs and whether
// it is usable: the pinned directory when there is one (a subagent session with
// no history file), otherwise the one derived from HistoryPath. A session with
// neither (an in-memory root session) has no image storage, and its images are
// refused with a note rather than dropped silently.
//
// It does not lock: the caller either already holds imgMu or is the session's
// own goroutine. Do not add a lock here — the callers that hold imgMu
// (pruneImagesLocked, AppendToolResultWithImages) would deadlock on it.
func (s *Session) ImagesDir() (string, bool) {
	if s.imageDir != "" {
		return s.imageDir, true
	}
	dir, err := imagesDirForHistoryPath(s.HistoryPath)
	if err != nil {
		return "", false
	}
	return dir, true
}

// SetImageDir pins the directory this session's image blobs live in. Used for a
// subagent session whose history is not persisted. The caller validates the path
// (session.SubagentImageDir); it is not created here. It takes imgMu so the pin
// is ordered against a concurrent blob write or sweep, both of which read
// imageDir through ImagesDir.
func (s *Session) SetImageDir(dir string) {
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	s.imageDir = dir
}

// SupportsVision reports whether the session's current client accepts image
// input. Nil-safe: a session with no client reports false.
func (s *Session) SupportsVision() bool {
	c := s.Client()
	return c != nil && c.SupportsVision()
}

// pruneImagesLocked removes image blobs the session's history no longer
// references. It assumes imgMu is held, so a sweep cannot run while a blob has
// been written but its ref has not yet reached history.
func (s *Session) pruneImagesLocked() {
	dir, ok := s.ImagesDir()
	if !ok {
		return
	}
	// Best-effort: a prune failure must never fail the save it follows.
	_, _ = PruneUnreferencedImages(dir, s.History)
}

// PruneImages removes image blobs the session's history no longer references.
// Best-effort and a no-op when the images directory does not exist.
func (s *Session) PruneImages() {
	s.imgMu.Lock()
	defer s.imgMu.Unlock()
	s.pruneImagesLocked()
}

// AttachToolImages decides which of the images a tool returned may be attached,
// and returns the tool text with one note appended per refused image, in the
// order the images arrived. It writes nothing: the caller hands the accepted
// images to AppendToolResultWithImages.
func (s *Session) AttachToolImages(text string, refs []common.ImageRef) (string, []PendingImage) {
	if len(refs) == 0 {
		return text, nil
	}
	if !s.SupportsVision() {
		note := "[image not attached: the current model does not support image input. Force it on with --enable-images.]"
		return text + "\n\n" + note, nil
	}
	if _, ok := s.ImagesDir(); !ok {
		notes := make([]string, 0, len(refs))
		for range refs {
			notes = append(notes, "[image not attached: this session has no image storage (no history file)]")
		}
		return text + "\n\n" + strings.Join(notes, "\n"), nil
	}

	used := countImageParts(s.History)
	var images []PendingImage
	var notes []string
	for _, ref := range refs {
		if used >= common.MaxImagesPerSession {
			notes = append(notes, fmt.Sprintf("[image not attached: this session already holds %d images and the limit is %d. Use /new to start a fresh session.]", used, common.MaxImagesPerSession))
			break
		}

		label := ref.Name
		if label == "" {
			label = "image"
		}

		data := ref.Data
		if data == nil {
			// The bytes are the contract: the tool already read or decoded the image, so there is nothing to lazily load.
			notes = append(notes, fmt.Sprintf("[image not attached: %s: the tool returned no image bytes]", label))
			continue
		}

		// PrepareImage re-sniffs the bytes, so the mime it returns is not
		// needed here: PutImage derives the blob extension from the delivered
		// bytes itself.
		blob, _, w, h, err := PrepareImage(data)
		if err != nil {
			notes = append(notes, fmt.Sprintf("[image not attached: %s: %v]", label, err))
			continue
		}

		images = append(images, PendingImage{Name: label, Data: blob, Width: w, Height: h})
		used++
	}

	if len(notes) > 0 {
		return text + "\n\n" + strings.Join(notes, "\n"), images
	}
	return text, images
}

// AppendToolResultWithImages writes each prepared blob into the session's images
// directory and appends ONE role:"tool" message whose content is the text part
// followed by one late_image_ref part per stored blob. Writing and appending
// happen under one lock so a concurrent image sweep can never delete a blob that
// history is about to reference.
func (s *Session) AppendToolResultWithImages(toolCallID, text string, images []PendingImage) error {
	s.imgMu.Lock()
	defer s.imgMu.Unlock()

	parts := []client.ContentPart{{Type: client.ContentPartText, Text: text}}
	var labels []string
	dir, ok := s.ImagesDir()
	for _, img := range images {
		if !ok {
			// No image storage: keep the tool result, report each image.
			parts[0].Text += fmt.Sprintf("\n[image not attached: %s: this session has no image storage (no history file)]", img.Name)
			continue
		}
		name, _, err := PutImage(dir, img.Data)
		if err != nil {
			parts[0].Text += fmt.Sprintf("\n[image not attached: %s: %v]", img.Name, err)
			continue
		}
		labels = append(labels, fmt.Sprintf("%s (%dx%d)", img.Name, img.Width, img.Height))
		parts = append(parts, client.ContentPart{
			Type:        client.ContentPartImageRef,
			ImageRef:    name,
			ImageName:   img.Name,
			ImageWidth:  img.Width,
			ImageHeight: img.Height,
		})
	}

	// Never leave an empty role:"tool" message: an MCP ImageContent-only result
	// has no text, so the message would be {"role":"tool","content":""}, which
	// strict OpenAI-compatible endpoints reject. (On main the "[Image:
	// image/png]" stub kept it non-empty.) Caption the blobs we did write.
	if strings.TrimSpace(parts[0].Text) == "" && len(labels) > 0 {
		parts[0].Text = "[image attached: " + strings.Join(labels, ", ") + "]"
	}

	return s.appendMessageLocked(client.ChatMessage{
		Role:       "tool",
		ToolCallID: toolCallID,
		Content:    client.MessageContent{Parts: parts},
	})
}
