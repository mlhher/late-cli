package session

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"

	"late/internal/client"
	"late/internal/common"
)

// imageBlobNameRe matches a plain blob name ("<sha256>.<ext>"): 64 lowercase
// hex digits, a dot, and a lowercase alphanumeric extension. Anything else --
// path separators, "..", absolute paths, URL-encoded tricks -- fails.
var imageBlobNameRe = regexp.MustCompile(`^[0-9a-f]{64}\.[a-z0-9]+$`)

// PutImage stores data in dir under its content hash and returns the blob name
// ("<sha256>.<ext>") and the detected MIME type. It never rewrites an existing
// blob: the name is the digest of the exact bytes, so an overwrite could only be
// the same bytes back, and refs already in history must keep resolving
// byte-for-byte. The file is written to a temp file and renamed into place, so a
// reader never sees a partial blob.
func PutImage(dir string, data []byte) (name, mime string, err error) {
	sum := sha256.Sum256(data)
	mime = http.DetectContentType(data)

	// The mime->extension mapping is the one accept-set in common; a type it
	// does not map is stored as ".bin" (and is rejected later by the provider's
	// image checks anyway).
	ext := "bin"
	if mapped := common.ImageMimeToExt(mime); mapped != "" {
		ext = mapped
	}
	name = hex.EncodeToString(sum[:]) + "." + ext

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", fmt.Errorf("failed to create images directory: %w", err)
	}

	target := filepath.Join(dir, name)
	if _, err := os.Stat(target); err == nil {
		// The blob is content-addressed: what is there now is what we would
		// write, so leave it (and its mtime) alone.
		return name, mime, nil
	}

	tmpFile, err := os.CreateTemp(dir, "img-*.tmp")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName) // Clean up if something goes wrong before rename

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return "", "", fmt.Errorf("failed to write image blob: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", "", fmt.Errorf("failed to close temp file: %w", err)
	}

	if err := os.Rename(tmpName, target); err != nil {
		return "", "", fmt.Errorf("failed to rename image blob: %w", err)
	}

	return name, mime, nil
}

// GetImage reads a blob. name must be a plain "<hex>.<ext>" blob name, not a
// path: a crafted history file must not be able to read files outside the images
// directory.
func GetImage(dir, name string) ([]byte, error) {
	if !imageBlobNameRe.MatchString(name) {
		// Deliberately names no filesystem path.
		return nil, errors.New("invalid image blob name")
	}
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, fmt.Errorf("failed to read image blob %s: %w", name, err)
	}
	return data, nil
}

// ReferencedImageNames returns the blob names the history still references.
func ReferencedImageNames(history []client.ChatMessage) map[string]struct{} {
	refs := make(map[string]struct{})
	for _, msg := range history {
		for _, part := range msg.Content.Parts {
			if part.Type != client.ContentPartImageRef {
				continue
			}
			refs[part.ImageRef] = struct{}{}
		}
	}
	return refs
}

// countImageParts counts every image part the request will carry (not distinct
// blobs): both the late_image_ref parts tools attach and the image_url parts
// user attachments are persisted as. Both the per-session budget and the
// provider's per-request image limit count parts, so a ref part with no blob
// name does not count while every attachment does.
func countImageParts(history []client.ChatMessage) int {
	count := 0
	for _, msg := range history {
		for _, part := range msg.Content.Parts {
			switch part.Type {
			case client.ContentPartImageRef:
				if part.ImageRef != "" {
					count++
				}
			case client.ContentPartImageURL:
				count++
			}
		}
	}
	return count
}

// PruneUnreferencedImages removes blobs that history no longer references. It is
// best-effort: a missing directory is not an error, and a failure on one file
// does not stop the sweep.
func PruneUnreferencedImages(dir string, history []client.ChatMessage) (removed int, err error) {
	if dir == "" {
		return 0, nil
	}
	if _, statErr := os.Stat(dir); statErr != nil {
		if os.IsNotExist(statErr) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to stat images directory: %w", statErr)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("failed to read images directory: %w", err)
	}

	refs := ReferencedImageNames(history)
	var errs []error
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if _, ok := refs[entry.Name()]; ok {
			continue
		}
		if removeErr := os.Remove(filepath.Join(dir, entry.Name())); removeErr != nil {
			errs = append(errs, removeErr)
			continue
		}
		removed++
	}
	return removed, errors.Join(errs...)
}
