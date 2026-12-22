package config

import "testing"

func TestSplitArchivesEnabled(t *testing.T) {
	for _, tc := range []struct {
		extensions []string
		want       bool
	}{
		{[]string{".mkv"}, false},
		{[]string{".001", ".002"}, false},
		{[]string{".mkv", ".002"}, false},
		{[]string{".mkv", ".001", ".002"}, true},
	} {
		cfg := &Config{IncludeExtensions: make(map[string]bool)}
		for _, ext := range tc.extensions {
			cfg.IncludeExtensions[ext] = true
		}
		if got := cfg.SplitArchivesEnabled(); got != tc.want {
			t.Errorf("%v: SplitArchivesEnabled() = %v", tc.extensions, got)
		}
	}
	cfg := &Config{IncludeExtensions: map[string]bool{".mkv": true, ".001": true}}
	for name, want := range map[string]bool{"a.MKV": true, "a.nfo": false, "a.001": false, "a": false} {
		if got := cfg.IsArchiveEntryIncluded(name); got != want {
			t.Errorf("IsArchiveEntryIncluded(%q) = %v", name, got)
		}
	}
}
