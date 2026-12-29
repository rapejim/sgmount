package config

import (
	"strings"
	"testing"
	"time"
)

// Los valores inválidos o fuera de rango usan el valor por defecto
// y dejan un aviso; los válidos se respetan sin avisos.
func TestValidationWarnings(t *testing.T) {
	cases := []struct {
		key, val string
		check    func(*Config) bool
		warn     bool
	}{
		{"CACHE_SIZE_MB", "2048", func(c *Config) bool { return c.CacheSizeMB == 2048 }, false},
		{"CACHE_SIZE_MB", "999999", func(c *Config) bool { return c.CacheSizeMB == 1024 }, true},
		{"CACHE_SIZE_MB", "mucho", func(c *Config) bool { return c.CacheSizeMB == 1024 }, true},
		{"PREFETCH_CHUNKS", "0", func(c *Config) bool { return c.PrefetchChunks == 0 }, false},
		{"PREFETCH_CHUNKS", "500", func(c *Config) bool { return c.PrefetchChunks == 16 }, true},
		{"MAX_CONCURRENT_DOWNLOADS", "4", func(c *Config) bool { return c.MaxDownloads == 4 }, false},
		{"MAX_CONCURRENT_DOWNLOADS", "0", func(c *Config) bool { return c.MaxDownloads == 8 }, true},
		{"MAX_CONCURRENT_DOWNLOADS", "100", func(c *Config) bool { return c.MaxDownloads == 8 }, true},
		{"POLL_INTERVAL_MINUTES", "0", func(c *Config) bool { return c.PollInterval == 30*time.Minute }, true},
		{"TELEGRAM_MEDIA_SERVERS", "", func(c *Config) bool { return c.MediaServers }, false},
		{"TELEGRAM_MEDIA_SERVERS", "false", func(c *Config) bool { return !c.MediaServers }, false},
		{"TELEGRAM_MEDIA_SERVERS", "true", func(c *Config) bool { return c.MediaServers }, true},
		{"DEBUG_LOGS", "si", func(c *Config) bool { return !c.DebugLogs }, true},
		{"DEBUG_LOGS", "true", func(c *Config) bool { return c.DebugLogs && !c.VerboseLogs }, false},
		{"VERBOSE_LOGS", "true", func(c *Config) bool { return c.VerboseLogs }, false},
		{"VERBOSE_LOGS", "false", func(c *Config) bool { return !c.VerboseLogs }, true},
		{"CONTENT_TYPE", "false", func(c *Config) bool { return c.ContentType == "shows" }, true},
		{"CONTENT_TYPE", "Movies", func(c *Config) bool { return c.ContentType == "movies" }, false},
		{"PUID", "-1", func(c *Config) bool { return c.FileUID == 0 }, true},
		// Definida con el valor por defecto: se respeta y se avisa de que sobra.
		{"CACHE_SIZE_MB", "1024", func(c *Config) bool { return c.CacheSizeMB == 1024 }, true},
		{"DEBUG_LOGS", "false", func(c *Config) bool { return !c.DebugLogs }, true},
		{"CONTENT_TYPE", "Shows", func(c *Config) bool { return c.ContentType == "shows" }, true},
		{"MOUNT_PATH", "/mnt/host/media/", func(c *Config) bool { return c.MountPath == "/mnt/host/media/" }, true},
		{"MOUNT_PATH", "/mnt/otra", func(c *Config) bool { return c.MountPath == "/mnt/otra" }, false},
		{"CACHE_DIR", "/cache", func(c *Config) bool { return c.CacheDir == "/cache" }, true},
		{"INCLUDE_EXTENSIONS", "MKV", func(c *Config) bool { return c.IncludeExtensions[".mkv"] }, true},
		{"INCLUDE_EXTENSIONS", ".mkv,.mp4", func(c *Config) bool { return c.IncludeExtensions[".mp4"] }, false},
		{"FILE_MODE", "0440", func(c *Config) bool { return c.FileMode == 0440 }, true},
		{"FILE_MODE", "0444", func(c *Config) bool { return c.FileMode == 0444 }, false},
		{"POLL_INTERVAL_MINUTES", "30", func(c *Config) bool { return c.PollInterval == 30*time.Minute }, true},
		{"EXCLUDE_TOPIC_IDS", "1, x, 3", func(c *Config) bool {
			return c.ExcludeTopicIDs[1] && c.ExcludeTopicIDs[3] && len(c.ExcludeTopicIDs) == 2
		}, true},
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
