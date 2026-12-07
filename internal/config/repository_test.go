package config

import (
	"slices"
	"testing"
)

func TestLoadRepository(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		want        []string
		wantErr     bool
	}{
		{"unset", "", nil, false},
		{"github", " github.com ", []string{"github.com"}, false},
		{"case and duplicate", "GitHub.com, github.com", []string{"github.com"}, false},
		{"gitlab", "github.com,gitlab.com", nil, true},
		{"url", "https://github.com", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadRepository(func(key string) string {
				if key == "OPENSVC_AI_REPOSITORY_HOSTS" {
					return tc.value
				}
				return ""
			})
			if tc.wantErr != (err != nil) || !slices.Equal(cfg.Hosts, tc.want) || cfg.Enabled() != (len(tc.want) > 0) {
				t.Fatalf("OPENSVC_AI_REPOSITORY_HOSTS=%q: %+v, %v", tc.value, cfg, err)
			}
		})
	}
}
