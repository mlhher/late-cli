package common

import "testing"

func TestImageMimeToExt(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"image/jpeg", "jpg"},
		{"image/png", "png"},
		{"image/gif", "gif"},
		// ParseMediaType lowercases the media type and drops parameters.
		{"IMAGE/PNG", "png"},
		{"image/jpeg; charset=binary", "jpg"},
		// Unsupported types, including the ones the accept-set drops on
		// purpose, must never map to an extension.
		{"image/webp", ""},
		{"image/bmp", ""},
		{"image/avif", ""},
		{"text/plain", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := ImageMimeToExt(c.in); got != c.want {
			t.Errorf("ImageMimeToExt(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestImageExtToMime(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"jpg", "image/jpeg"},
		{".jpg", "image/jpeg"},
		{"jpeg", "image/jpeg"},
		{".jpeg", "image/jpeg"},
		{"png", "image/png"},
		{".png", "image/png"},
		{"gif", "image/gif"},
		// Names, as read_file and the blob store produce them.
		{"photo.jpg", "image/jpeg"},
		{"photo.JPEG", "image/jpeg"},
		{"diagram.png", "image/png"},
		{"anim.gif", "image/gif"},
		{"<sha256>.png", "image/png"},
		{"dir/sub/photo.jpg", "image/jpeg"},
		// Unsupported and absent suffixes.
		{"photo.webp", ""},
		{"photo.bmp", ""},
		{"photo.avif", ""},
		{"photo.txt", ""},
		{"pngfile", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := ImageExtToMime(c.in); got != c.want {
			t.Errorf("ImageExtToMime(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestImageExtToMimeRoundTripsImageMimeToExt(t *testing.T) {
	// Every accepted mime round-trips through its canonical extension, both
	// bare and dotted.
	for _, m := range []string{"image/jpeg", "image/png", "image/gif"} {
		ext := ImageMimeToExt(m)
		if ext == "" {
			t.Fatalf("ImageMimeToExt(%q) = %q, want a non-empty extension", m, ext)
		}
		if got := ImageExtToMime(ext); got != m {
			t.Errorf("ImageExtToMime(%q) = %q, want %q", ext, got, m)
		}
		if got := ImageExtToMime("." + ext); got != m {
			t.Errorf("ImageExtToMime(%q) = %q, want %q", "."+ext, got, m)
		}
		if got := ImageExtToMime("blob." + ext); got != m {
			t.Errorf("ImageExtToMime(%q) = %q, want %q", "blob."+ext, got, m)
		}
	}
}
