package config

import "testing"

func TestDeepSeekVisionDefaults(t *testing.T) {
	prof := ProviderProfile{Provider: ProviderDeepSeek}
	for _, tc := range []struct {
		model string
		want  bool
	}{
		{"deepseek-flash", true},
		{"deepseek-flash[1m]", true},
		{"deepseek-v4-pro", true},
		{"deepseek-chat", false},
		{"deepseek-reasoner", false},
	} {
		got := *prof.Features(tc.model).Vision
		if got != tc.want {
			t.Fatalf("Features(%q).Vision = %v, want %v", tc.model, got, tc.want)
		}
	}

	// Explicit override still wins.
	prof.Capabilities = &ModelCapabilities{Vision: new(false)}
	if *prof.Features("deepseek-flash").Vision {
		t.Fatal("explicit Vision=false override should take precedence")
	}
}
