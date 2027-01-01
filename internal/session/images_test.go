package session

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"late/internal/client"
)

// storeTestBlobNameRe is the shape every blob name produced by PutImage must
// have: 64 lowercase hex digits, a dot, and a lowercase alphanumeric extension.
var storeTestBlobNameRe = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]+$`)

// storeTestRefMessage builds a history entry carrying one image-ref part.
func storeTestRefMessage(role, blobName string) client.ChatMessage {
	return client.ChatMessage{
		Role: role,
		Content: client.MessageContent{
			Parts: []client.ContentPart{
				{Type: client.ContentPartText, Text: "Image file: photo.png"},
				{
					Type:        client.ContentPartImageRef,
					ImageRef:    blobName,
					ImageName:   "photo.png",
					ImageWidth:  4,
					ImageHeight: 4,
				},
			},
		},
	}
}

func TestImageStorePutImageContentAddressedAndNoRewrite(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 4, 4, 1)

	name1, mime1, err := PutImage(dir, data)
	if err != nil {
		t.Fatalf("PutImage (first) returned error: %v", err)
	}
	if mime1 != "image/png" {
		t.Errorf("mime = %q, want %q", mime1, "image/png")
	}
	if !storeTestBlobNameRe.MatchString(name1) {
		t.Errorf("blob name %q does not match %s", name1, storeTestBlobNameRe.String())
	}
	if ext := filepath.Ext(name1); ext != ".png" {
		t.Errorf("blob extension = %q, want %q", ext, ".png")
	}

	blobPath := filepath.Join(dir, name1)
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("blob %q was not written: %v", blobPath, err)
	}

	// Age the blob, then store the same bytes again: an existing blob must be
	// left exactly as it is (same bytes, same mtime), never rewritten.
	oldTime := time.Unix(1000000000, 0)
	if err := os.Chtimes(blobPath, oldTime, oldTime); err != nil {
		t.Fatalf("os.Chtimes failed: %v", err)
	}

	name2, mime2, err := PutImage(dir, data)
	if err != nil {
		t.Fatalf("PutImage (second) returned error: %v", err)
	}
	if name2 != name1 {
		t.Errorf("second PutImage name = %q, want the first name %q", name2, name1)
	}
	if mime2 != mime1 {
		t.Errorf("second PutImage mime = %q, want %q", mime2, mime1)
	}

	info, err := os.Stat(blobPath)
	if err != nil {
		t.Fatalf("os.Stat after second PutImage failed: %v", err)
	}
	if !info.ModTime().Equal(oldTime) {
		t.Errorf("blob mtime = %v, want unchanged %v (blob must not be rewritten)", info.ModTime(), oldTime)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir failed: %v", err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("images dir holds %d entries (%v), want exactly 1", len(entries), names)
	}
	if entries[0].Name() != name1 {
		t.Errorf("only entry in images dir = %q, want %q", entries[0].Name(), name1)
	}
	if got, err := os.ReadFile(blobPath); err != nil {
		t.Fatalf("os.ReadFile blob failed: %v", err)
	} else if !bytes.Equal(got, data) {
		t.Errorf("stored blob bytes changed after re-PutImage")
	}
}

func TestImageStorePutImageDeterminism(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	// Two different seeds give two different fixtures, so the two blob names
	// below must differ.
	dataA := testImagePNG(t, 4, 4, 2)
	dataB := testImagePNG(t, 4, 4, 3)

	nameA, _, err := PutImage(dirA, dataA)
	if err != nil {
		t.Fatalf("PutImage(dataA) returned error: %v", err)
	}
	nameB, _, err := PutImage(dirA, dataB)
	if err != nil {
		t.Fatalf("PutImage(dataB) returned error: %v", err)
	}
	if nameA == nameB {
		t.Errorf("different bytes produced the same blob name %q", nameA)
	}

	nameA2, _, err := PutImage(dirB, dataA)
	if err != nil {
		t.Fatalf("PutImage(dataA) in second dir returned error: %v", err)
	}
	if nameA2 != nameA {
		t.Errorf("same bytes in a different dir gave %q, want %q", nameA2, nameA)
	}
}

func TestImageStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	data := testImagePNG(t, 4, 4, 4)

	name, _, err := PutImage(dir, data)
	if err != nil {
		t.Fatalf("PutImage returned error: %v", err)
	}

	got, err := GetImage(dir, name)
	if err != nil {
		t.Fatalf("GetImage(%q) returned error: %v", name, err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("GetImage returned %d bytes, want the %d written bytes back verbatim", len(got), len(data))
	}
}

func TestImageStoreGetImageRejectsInvalidNames(t *testing.T) {
	dir := t.TempDir()

	bad := []string{
		"",
		"../x.png",
		"/etc/passwd",
		"a/b",
		"short.png",
		strings.Repeat("a", 64),
		strings.Repeat("A", 64) + ".png",
	}
	for _, name := range bad {
		if _, err := GetImage(dir, name); err == nil {
			t.Errorf("GetImage(%q) returned nil error, want rejection", name)
		}
	}

	// The name PutImage produces must still be accepted.
	data := testImagePNG(t, 4, 4, 5)
	goodName, _, err := PutImage(dir, data)
	if err != nil {
		t.Fatalf("PutImage returned error: %v", err)
	}
	if _, err := GetImage(dir, goodName); err != nil {
		t.Errorf("GetImage(%q) returned error %v, want success", goodName, err)
	}
}

func TestImageStoreReferencedNamesAndCount(t *testing.T) {
	blobA := strings.Repeat("a", 64) + ".png"
	blobB := strings.Repeat("b", 64) + ".jpg"

	history := []client.ChatMessage{
		// A tool message with one image-ref part.
		storeTestRefMessage("tool", blobA),
		// A message repeating the same blob name twice.
		{
			Role: "user",
			Content: client.MessageContent{
				Parts: []client.ContentPart{
					{Type: client.ContentPartImageRef, ImageRef: blobA},
					{Type: client.ContentPartImageRef, ImageRef: blobA},
					{Type: client.ContentPartText, Text: "look at this"},
				},
			},
		},
		// A second, distinct blob.
		storeTestRefMessage("tool", blobB),
		// A message with no image ref at all.
		{
			Role: "assistant",
			Content: client.MessageContent{
				Parts: []client.ContentPart{
					{Type: client.ContentPartText, Text: "no images here"},
				},
			},
		},
	}

	refs := ReferencedImageNames(history)
	if len(refs) != 2 {
		t.Fatalf("ReferencedImageNames returned %d entries (%v), want 2 distinct names", len(refs), refs)
	}
	if _, ok := refs[blobA]; !ok {
		t.Errorf("ReferencedImageNames missing %q", blobA)
	}
	if _, ok := refs[blobB]; !ok {
		t.Errorf("ReferencedImageNames missing %q", blobB)
	}

	// The count is of parts, not of distinct names: 1 + 2 + 1 = 4.
	if got := countImageParts(history); got != 4 {
		t.Errorf("countImageParts = %d, want 4 (parts, not distinct names)", got)
	}

	if got := countImageParts(nil); got != 0 {
		t.Errorf("countImageParts(nil) = %d, want 0", got)
	}
	if got := len(ReferencedImageNames(nil)); got != 0 {
		t.Errorf("len(ReferencedImageNames(nil)) = %d, want 0", got)
	}
}

func TestCountImagePartsCountsRefsAndAttachments(t *testing.T) {
	blobA := strings.Repeat("a", 64) + ".png"
	blobB := strings.Repeat("b", 64) + ".jpg"

	attachment := func(url string) client.ContentPart {
		return client.ContentPart{
			Type:     client.ContentPartImageURL,
			ImageURL: &client.ImageURL{URL: url},
		}
	}

	refsOnly := []client.ChatMessage{
		{Role: "tool", Content: client.MessageContent{Parts: []client.ContentPart{
			{Type: client.ContentPartText, Text: "text is not an image"},
			{Type: client.ContentPartImageRef, ImageRef: blobA},
			{Type: client.ContentPartImageRef, ImageRef: blobA},
			{Type: client.ContentPartImageRef, ImageRef: blobB},
		}}},
	}

	urlsOnly := []client.ChatMessage{
		// User attachments are persisted inline as image_url data parts (one
		// message with several images, plus a second message).
		{Role: "user", Content: client.MessageContent{Parts: []client.ContentPart{
			{Type: client.ContentPartText, Text: "see these"},
			attachment("data:image/png;base64,AAAA"),
			attachment("data:image/png;base64,BBBB"),
		}}},
		{Role: "user", Content: client.MessageContent{Parts: []client.ContentPart{
			attachment("data:image/jpeg;base64,CCCC"),
		}}},
	}

	mixed := []client.ChatMessage{
		storeTestRefMessage("tool", blobA),
		{Role: "user", Content: client.MessageContent{Parts: []client.ContentPart{
			attachment("data:image/png;base64,AAAA"),
			attachment("data:image/png;base64,BBBB"),
		}}},
		storeTestRefMessage("tool", blobB),
	}

	// A ref part without a blob name names no image, so it is not counted; a
	// text part never is either.
	emptyRef := []client.ChatMessage{
		{Role: "user", Content: client.MessageContent{Parts: []client.ContentPart{
			{Type: client.ContentPartImageRef},
			{Type: client.ContentPartImageRef, ImageRef: ""},
			{Type: client.ContentPartText, Text: "nothing"},
		}}},
		storeTestRefMessage("tool", blobA),
	}

	tests := []struct {
		name    string
		history []client.ChatMessage
		want    int
	}{
		{name: "refs only", history: refsOnly, want: 3},
		{name: "urls only", history: urlsOnly, want: 3},
		{name: "both mixed", history: mixed, want: 4},
		{name: "empty ref does not count", history: emptyRef, want: 1},
		{name: "empty history", history: nil, want: 0},
	}
	for _, tc := range tests {
		if got := countImageParts(tc.history); got != tc.want {
			t.Errorf("countImageParts(%s) = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestPruneUnreferencedImages covers every shape of sweep: an orphan is
// removed while the referenced blob survives, a directory that does not exist
// yet is a no-op rather than an error, a fully referenced directory loses
// nothing, and a subdirectory is skipped because only regular files are swept.
func TestPruneUnreferencedImages(t *testing.T) {
	// pruneExpectation is what a case's fixture leaves for the shared
	// assertions below: the history to prune against, the count
	// PruneUnreferencedImages must report, and the blob and directory names
	// that must (or must not) still be there afterwards.
	type pruneExpectation struct {
		history     []client.ChatMessage
		removed     int
		survive     []string // regular files that must still exist
		gone        []string // regular files that must be gone
		surviveDirs []string // subdirectories that must survive as directories
	}

	cases := []struct {
		name string
		// missingDir prunes a directory that was never created instead of dir.
		missingDir bool
		// setup populates dir and reports what the sweep must then do.
		setup func(t *testing.T, dir string) pruneExpectation
	}{
		{
			name: "orphan removed",
			setup: func(t *testing.T, dir string) pruneExpectation {
				keepName, _, err := PutImage(dir, testImagePNG(t, 4, 4, 6))
				if err != nil {
					t.Fatalf("PutImage(keep) returned error: %v", err)
				}
				orphanName, _, err := PutImage(dir, testImagePNG(t, 4, 4, 7))
				if err != nil {
					t.Fatalf("PutImage(orphan) returned error: %v", err)
				}
				return pruneExpectation{
					history: []client.ChatMessage{storeTestRefMessage("tool", keepName)},
					removed: 1,
					survive: []string{keepName},
					gone:    []string{orphanName},
				}
			},
		},
		{
			name:       "missing dir is a no-op",
			missingDir: true,
			setup: func(t *testing.T, dir string) pruneExpectation {
				return pruneExpectation{history: nil, removed: 0}
			},
		},
		{
			name: "all referenced keeps everything",
			setup: func(t *testing.T, dir string) pruneExpectation {
				nameA, _, err := PutImage(dir, testImagePNG(t, 4, 4, 8))
				if err != nil {
					t.Fatalf("PutImage(A) returned error: %v", err)
				}
				nameB, _, err := PutImage(dir, testImagePNG(t, 4, 4, 9))
				if err != nil {
					t.Fatalf("PutImage(B) returned error: %v", err)
				}
				return pruneExpectation{
					history: []client.ChatMessage{
						storeTestRefMessage("tool", nameA),
						storeTestRefMessage("tool", nameB),
					},
					removed: 0,
					survive: []string{nameA, nameB},
				}
			},
		},
		{
			name: "subdirectory is skipped",
			setup: func(t *testing.T, dir string) pruneExpectation {
				subName := strings.Repeat("c", 64) + ".png"
				subPath := filepath.Join(dir, subName)
				if err := os.Mkdir(subPath, 0o700); err != nil {
					t.Fatalf("os.Mkdir(%q) failed: %v", subPath, err)
				}
				return pruneExpectation{
					history:     nil,
					removed:     0,
					surviveDirs: []string{subName},
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.missingDir {
				dir = filepath.Join(dir, "never-created")
			}
			want := tc.setup(t, dir)

			removed, err := PruneUnreferencedImages(dir, want.history)
			if err != nil {
				t.Fatalf("PruneUnreferencedImages returned error: %v", err)
			}
			if removed != want.removed {
				t.Errorf("removed = %d, want %d", removed, want.removed)
			}
			for _, name := range want.survive {
				if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
					t.Errorf("referenced blob %q should have survived, got stat err=%v", name, err)
				}
			}
			for _, name := range want.gone {
				if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Errorf("orphan blob %q should be gone, got stat err=%v", name, err)
				}
			}
			for _, name := range want.surviveDirs {
				info, statErr := os.Stat(filepath.Join(dir, name))
				if statErr != nil {
					t.Fatalf("subdirectory %q should have survived, got stat err=%v", name, statErr)
				}
				if !info.IsDir() {
					t.Errorf("%q is no longer a directory", name)
				}
			}
		})
	}
}
