package config

import (
	"strings"
	"testing"
	"time"
)

// SGM-013: los valores inválidos o fuera de rango usan el valor por defecto
// y dejan un aviso; los válidos se respetan sin avisos.
func TestValidationWarnings(t *testing.T) {
	cases := []struct {
		key, val string
		check    func(*Config) bool
		warn     bool
	}{
		{"CHUNK_SIZE_KB", "512", func(c *Config) bool { return c.ChunkSize == 512*1024 }, false},
		{"CHUNK_SIZE_KB", "4", func(c *Config) bool { return c.ChunkSize == 4*1024 }, false},
		{"CHUNK_SIZE_KB", "2", func(c *Config) bool { return c.ChunkSize == 1024*1024 }, true},
		{"CHUNK_SIZE_KB", "12", func(c *Config) bool { return c.ChunkSize == 1024*1024 }, true},
		{"CHUNK_SIZE_KB", "2048", func(c *Config) bool { return c.ChunkSize == 1024*1024 }, true},
		{"CACHE_SIZE_MB", "2048", func(c *Config) bool { return c.CacheSizeMB == 2048 }, false},
		{"CACHE_SIZE_MB", "999999", func(c *Config) bool { return c.CacheSizeMB == 1024 }, true},
		{"CACHE_SIZE_MB", "mucho", func(c *Config) bool { return c.CacheSizeMB == 1024 }, true},
		{"PREFETCH_CHUNKS", "0", func(c *Config) bool { return c.PrefetchChunks == 0 }, false},
		{"PREFETCH_CHUNKS", "500", func(c *Config) bool { return c.PrefetchChunks == 16 }, true},
		{"BOT_HELPER_MIN_CHUNKS", "0", func(c *Config) bool { return c.BotHelperMinChunks == 0 }, false},
		{"BOT_HELPER_MIN_CHUNKS", "5000", func(c *Config) bool { return c.BotHelperMinChunks == 16 }, true},
		{"BOT_HELPER_SCALE_INTERVAL_SECONDS", "0", func(c *Config) bool { return c.BotHelperScaleInterval == 0 }, false},
		{"BOT_HELPER_SCALE_INTERVAL_SECONDS", "999", func(c *Config) bool { return c.BotHelperScaleInterval == 15*time.Second }, true},
		{"BOT_HELPER_ERROR_PAUSE_SECONDS", "30", func(c *Config) bool { return c.BotHelperErrorPause == 30*time.Second }, false},
		{"BOT_HELPER_ERROR_PAUSE_SECONDS", "-1", func(c *Config) bool { return c.BotHelperErrorPause == 15*time.Second }, true},
		{"MAX_CONCURRENT_DOWNLOADS", "4", func(c *Config) bool { return c.MaxDownloads == 4 }, false},
		{"MAX_CONCURRENT_DOWNLOADS", "0", func(c *Config) bool { return c.MaxDownloads == 8 }, true},
		{"MAX_CONCURRENT_DOWNLOADS", "100", func(c *Config) bool { return c.MaxDownloads == 8 }, true},
		{"POLL_INTERVAL_MINUTES", "0", func(c *Config) bool { return c.PollInterval == 30*time.Minute }, true},
		{"DEBUG_LOGS", "si", func(c *Config) bool { return !c.DebugLogs }, true},
		{"DEBUG_LOGS", "true", func(c *Config) bool { return c.DebugLogs }, false},
		{"CONTENT_TYPE", "false", func(c *Config) bool { return c.ContentType == "shows" }, true},
		{"CONTENT_TYPE", "Movies", func(c *Config) bool { return c.ContentType == "movies" }, false},
		{"PUID", "-1", func(c *Config) bool { return c.FileUID == 0 }, true},
		{"EXCLUDE_TOPIC_IDS", "1, x, 3", func(c *Config) bool {
			return c.ExcludeTopicIDs[1] && c.ExcludeTopicIDs[3] && len(c.ExcludeTopicIDs) == 2
		}, true},
		{"BOT_HELPER_IDLE_TIMEOUT_MINUTES", "0", func(c *Config) bool { return c.BotHelperIdleTimeout == 15*time.Minute }, true},
	}
	for _, tc := range cases {
		t.Run(tc.key+"="+tc.val, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv(EnvStringSession, testSession)
			t.Setenv(EnvStringSession+fileSuffix, "")
			t.Setenv(tc.key, tc.val)
			cfg, err := LoadFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			if !tc.check(cfg) {
				t.Fatalf("valor resultante incorrecto: %+v", cfg)
			}
			warned := false
			for _, w := range cfg.Warnings {
				if strings.HasPrefix(w, tc.key) {
					warned = true
				}
			}
			if warned != tc.warn {
				t.Fatalf("aviso = %v, quiero %v: %q", warned, tc.warn, cfg.Warnings)
			}
		})
	}
}
