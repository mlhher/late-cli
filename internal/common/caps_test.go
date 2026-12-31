package common

import "testing"

func TestCapabilitiesHasVision(t *testing.T) {
	roaming := false
	tests := []struct {
		name string
		caps Capabilities
		want bool
	}{
		{
			name: "zero value",
			caps: Capabilities{},
			want: false,
		},
		{
			name: "explicit nil probe",
			caps: Capabilities{Vision: nil},
			want: false,
		},
		{
			name: "probe reports false",
			caps: Capabilities{Vision: func() bool { return false }},
			want: false,
		},
		{
			name: "probe reports true",
			caps: Capabilities{Vision: func() bool { return true }},
			want: true,
		},
		{
			name: "probe is read at call time",
			caps: Capabilities{Vision: func() bool { return roaming }},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.caps.HasVision(); got != tt.want {
				t.Errorf("HasVision() = %v, want %v", got, tt.want)
			}
		})
	}

	// The probe is a function value, not a cached result: flipping what it
	// reports between two calls must be observed without rebuilding the
	// Capabilities value.
	flips := Capabilities{Vision: func() bool { return roaming }}
	if flips.HasVision() {
		t.Fatal("HasVision() = true with roaming=false, want false")
	}
	roaming = true
	if !flips.HasVision() {
		t.Fatal("HasVision() = false after roaming flipped to true, want true")
	}
}
