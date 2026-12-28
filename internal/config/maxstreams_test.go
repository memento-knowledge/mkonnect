package config_test

import (
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/config"
)

func TestLoadMaxStreams(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
		ok   bool
	}{
		{"", config.DefaultMaxStreams, true},
		{"32", 32, true},
		{"100", 100, true},
		{"31", 0, false},
		{"0", 0, false},
		{"many", 0, false},
	} {
		clearEnv(t)
		t.Setenv("GATEWAY_URL", "wss://gateway.example.com/ws")
		t.Setenv("CONNECTOR_ID", "c1")
		t.Setenv("MAX_STREAMS", tc.raw)
		cfg, err := config.Load()
		if !tc.ok {
			if err == nil {
				t.Errorf("MAX_STREAMS=%q must be refused", tc.raw)
			}
			continue
		}
		if err != nil || cfg.MaxStreams != tc.want {
			t.Errorf("MAX_STREAMS=%q: got %v, %v; want %d", tc.raw, cfg, err, tc.want)
		}
	}
}
