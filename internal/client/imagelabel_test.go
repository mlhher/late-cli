package client

import "testing"

func TestContentPartImageLabel(t *testing.T) {
	tests := []struct {
		name string
		part ContentPart
		want string
	}{
		{
			name: "name and dims",
			part: ContentPart{ImageName: "photo.jpg", ImageRef: "abc123.jpg", ImageWidth: 500, ImageHeight: 281},
			want: "photo.jpg (500x281)",
		},
		{
			name: "fallback to blob name",
			part: ContentPart{ImageRef: "abc123.jpg", ImageWidth: 500, ImageHeight: 281},
			want: "abc123.jpg (500x281)",
		},
		{
			name: "name without dims",
			part: ContentPart{ImageName: "photo.jpg", ImageRef: "abc123.jpg"},
			want: "photo.jpg",
		},
		{
			name: "no name and no dims",
			part: ContentPart{},
			want: "",
		},
		{
			name: "width only",
			part: ContentPart{ImageName: "photo.jpg", ImageWidth: 500},
			want: "photo.jpg",
		},
		{
			name: "height only",
			part: ContentPart{ImageName: "photo.jpg", ImageHeight: 281},
			want: "photo.jpg",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.part.ImageLabel(); got != tc.want {
				t.Errorf("ImageLabel() = %q, want %q", got, tc.want)
			}
		})
	}
}
