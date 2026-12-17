package config

import (
	"os"
	"testing"
	"time"
)

func TestConfigValidation(t *testing.T) {
	// Limpiar variables de entorno previas
	envVars := []string{
		"MOUNT_PATH", "CACHE_DIR", "CACHE_SIZE_MB", "TELEGRAM_API_ID",
		"TELEGRAM_API_HASH", "TELEGRAM_BOT_TOKENS", "BOT_HELPER_IDLE_TIMEOUT_MINUTES", "BOT_HELPER_MIN_CHUNKS", "BOT_HELPER_SCALE_INTERVAL_SECONDS", "BOT_HELPER_ERROR_PAUSE_SECONDS", "MAX_CONCURRENT_DOWNLOADS",
		"TELEGRAM_STRING_SESSION", "TELEGRAM_CHAT_ID", "EXCLUDE_TOPIC_IDS",
		"EXCLUDE_TOPIC_NAMES", "INCLUDE_EXTENSIONS", "POLL_INTERVAL_MINUTES",
	}
	for _, k := range envVars {
		os.Unsetenv(k)
	}

	// 1. Debe fallar sin API_ID
	_, err := LoadFromEnv()
	if err == nil {
		t.Fatal("esperaba error por falta de TELEGRAM_API_ID")
	}

	// 2. Establecer mínimos
	os.Setenv("TELEGRAM_API_ID", "12345")
	os.Setenv("TELEGRAM_API_HASH", "abcdef0123456789")
	os.Setenv("TELEGRAM_CHAT_ID", "-1001234567890")
	if _, err := LoadFromEnv(); err == nil {
		t.Fatal("esperaba error si falta TELEGRAM_STRING_SESSION")
	}
	os.Setenv("TELEGRAM_STRING_SESSION", "c2Vzc2lvbg==")
	os.Setenv("TELEGRAM_BOT_TOKENS", "12345:tokenxyz, 54321:othertoken")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("error inesperado cargando configuración básica: %v", err)
	}

	if cfg.APIID != 12345 {
		t.Errorf("APIID esperado 12345, obtenido %d", cfg.APIID)
	}
	if len(cfg.BotTokens) != 2 {
		t.Errorf("se esperaban dos tokens ayudantes, obtenidos %d", len(cfg.BotTokens))
	}
	if cfg.BotHelperIdleTimeout != 15*time.Minute {
		t.Errorf("timeout de ayudantes esperado 15m, obtenido %s", cfg.BotHelperIdleTimeout)
	}

	// 4. Probar exclusiones de temas e inclusiones de extensiones
	os.Setenv("EXCLUDE_TOPIC_IDS", "1, 2, 99")
	os.Setenv("EXCLUDE_TOPIC_NAMES", "General, Normas, Spam y Avisos")
	os.Setenv("INCLUDE_EXTENSIONS", ".mkv, mp4")
	os.Setenv("POLL_INTERVAL_MINUTES", "45")

	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("error cargando config con filtros: %v", err)
	}

	if !cfg.IsTopicExcluded(1, "Otro") {
		t.Errorf("El tema con ID 1 debería estar excluido")
	}
	if !cfg.IsTopicExcluded(50, "general") {
		t.Errorf("El tema con nombre 'general' debería estar excluido")
	}
	if cfg.IsTopicExcluded(10, "Peliculas de Accion") {
		t.Errorf("El tema 'Peliculas de Accion' NO debería estar excluido")
	}

	if !cfg.IsExtensionIncluded("video.mkv") {
		t.Errorf("video.mkv debería ser aceptado")
	}
	if !cfg.IsExtensionIncluded("video.MP4") {
		t.Errorf("video.MP4 debería ser aceptado")
	}
	if cfg.IsExtensionIncluded("document.pdf") {
		t.Errorf("document.pdf NO debería ser aceptado")
	}

	if cfg.PollInterval != 45*time.Minute {
		t.Errorf("Intervalo esperado 45m, obtenido %v", cfg.PollInterval)
	}
}

func TestFloodWaitLimits(t *testing.T) {
	t.Setenv("TELEGRAM_API_ID", "12345")
	t.Setenv("TELEGRAM_API_HASH", "abcdef0123456789")
	t.Setenv("TELEGRAM_CHAT_ID", "-1001234567890")
	t.Setenv("TELEGRAM_STRING_SESSION", "c2Vzc2lvbg==")

	cases := []struct {
		name           string
		read, sync     string
		wantRead, want time.Duration
	}{
		{"por defecto", "", "", DefaultReadFloodWaitMax, DefaultSyncFloodWaitMax},
		{"valores explícitos", "30", "120", 30 * time.Second, 2 * time.Minute},
		{"cero es válido", "0", "0", 0, 0},
		{"negativo usa el valor por defecto", "-5", "-1", DefaultReadFloodWaitMax, DefaultSyncFloodWaitMax},
		{"no numérico usa el valor por defecto", "abc", "1m", DefaultReadFloodWaitMax, DefaultSyncFloodWaitMax},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("READ_FLOOD_WAIT_MAX_SECONDS", tc.read)
			t.Setenv("SYNC_FLOOD_WAIT_MAX_SECONDS", tc.sync)
			cfg, err := LoadFromEnv()
			if err != nil {
				t.Fatalf("LoadFromEnv() error = %v", err)
			}
			if cfg.ReadFloodWaitMax != tc.wantRead {
				t.Errorf("ReadFloodWaitMax = %s, se esperaba %s", cfg.ReadFloodWaitMax, tc.wantRead)
			}
			if cfg.SyncFloodWaitMax != tc.want {
				t.Errorf("SyncFloodWaitMax = %s, se esperaba %s", cfg.SyncFloodWaitMax, tc.want)
			}
		})
	}
}
