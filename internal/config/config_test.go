package config

import (
	"os"
	"testing"
	"time"

	"github.com/rapejim/sgmount/internal/model"
)

func TestConfigValidation(t *testing.T) {
	// Limpiar variables de entorno previas
	envVars := []string{
		"MOUNT_PATH", "CACHE_DIR", "CACHE_SIZE_MB", "TELEGRAM_API_ID",
		"TELEGRAM_API_HASH", "TELEGRAM_AUTH_MODE", "TELEGRAM_BOT_TOKENS",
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
	os.Setenv("TELEGRAM_BOT_TOKENS", "12345:tokenxyz")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("error inesperado cargando configuración básica: %v", err)
	}

	if cfg.APIID != 12345 {
		t.Errorf("APIID esperado 12345, obtenido %d", cfg.APIID)
	}
	if cfg.ActiveAuthMethod() != model.AuthModeBot {
		t.Errorf("Modo esperado bot, obtenido %s", cfg.ActiveAuthMethod())
	}

	// 3. Probar precedencia cuando se suministra String Session
	os.Setenv("TELEGRAM_STRING_SESSION", "session_base64_string")
	cfg, err = LoadFromEnv()
	if err != nil {
		t.Fatalf("error recargando config: %v", err)
	}
	if cfg.ActiveAuthMethod() != model.AuthModeSession {
		t.Errorf("Modo esperado session con precedencia en auto, obtenido %s", cfg.ActiveAuthMethod())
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
