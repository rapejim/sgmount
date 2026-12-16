package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSession = "c2Vzc2lvbg=="

func setRequiredEnv(t *testing.T) {
	t.Helper()
	t.Setenv("TELEGRAM_API_ID", "12345")
	t.Setenv("TELEGRAM_API_HASH", "abcdef0123456789")
	t.Setenv("TELEGRAM_CHAT_ID", "-1001234567890")
	// Con PUID/PGID definidos no hay aviso de permisos del montaje (SGM-008),
	// así que los tests de secretos cuentan solo sus propios avisos.
	t.Setenv("PUID", "99")
	t.Setenv("PGID", "100")
	for _, name := range []string{EnvStringSession, EnvStringSession + fileSuffix, EnvBotTokens, EnvBotTokens + fileSuffix} {
		t.Setenv(name, "")
	}
}

func writeSecret(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertNoSecretIn(t *testing.T, text string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(text, secret) {
			t.Fatalf("el texto %q contiene un secreto", text)
		}
	}
}

// SGM-009: se puede arrancar sin que la sesión ni los tokens estén en
// variables de entorno.
func TestSecretsFromFiles(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv("TELEGRAM_STRING_SESSION_FILE", writeSecret(t, "session", testSession+"\n"))
	t.Setenv("TELEGRAM_BOT_TOKENS_FILE", writeSecret(t, "tokens", "111:aaa\n222:bbb, 333:ccc\r\n\n"))

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.StringSession != testSession {
		t.Fatalf("StringSession no se leyó del fichero (longitud %d)", len(cfg.StringSession))
	}
	if strings.Join(cfg.BotTokens, "|") != "111:aaa|222:bbb|333:ccc" {
		t.Fatalf("BotTokens = %d tokens, se esperaban 3 en orden", len(cfg.BotTokens))
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("con ficheros no debe haber avisos: %q", cfg.Warnings)
	}
}

// Compatibilidad: la variable de entorno sigue funcionando, con un aviso que
// no incluye el valor.
func TestSecretsFromEnvStillWorkWithWarning(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv(EnvStringSession, testSession)
	t.Setenv(EnvBotTokens, "111:aaa,222:bbb")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.StringSession != testSession || len(cfg.BotTokens) != 2 {
		t.Fatal("los secretos por variable de entorno deben seguir funcionando")
	}
	if len(cfg.Warnings) != 2 {
		t.Fatalf("se esperaban 2 avisos (sesión y tokens), hay %d: %q", len(cfg.Warnings), cfg.Warnings)
	}
	for _, warning := range cfg.Warnings {
		if !strings.Contains(warning, "_FILE") {
			t.Fatalf("el aviso debe recomendar *_FILE: %q", warning)
		}
		assertNoSecretIn(t, warning, testSession, "111:aaa", "222:bbb")
	}
}

// Con las dos formas definidas gana el fichero y se avisa.
func TestSecretFilePrecedesEnv(t *testing.T) {
	setRequiredEnv(t)
	t.Setenv(EnvStringSession, "ZW52")
	t.Setenv("TELEGRAM_STRING_SESSION_FILE", writeSecret(t, "session", testSession))

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() error = %v", err)
	}
	if cfg.StringSession != testSession {
		t.Fatal("con ambas definidas debe usarse el fichero")
	}
	if len(cfg.Warnings) != 1 || !strings.Contains(cfg.Warnings[0], "se usa el fichero") {
		t.Fatalf("se esperaba un aviso de precedencia, hay %q", cfg.Warnings)
	}
	assertNoSecretIn(t, cfg.Warnings[0], testSession, "ZW52")
}

func TestSecretFileErrors(t *testing.T) {
	cases := map[string]string{
		"inexistente": filepath.Join(t.TempDir(), "no-existe"),
		"vacío":       writeSecret(t, "empty", " \n"),
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			setRequiredEnv(t)
			t.Setenv(EnvStringSession, testSession)
			t.Setenv("TELEGRAM_STRING_SESSION_FILE", path)
			_, err := LoadFromEnv()
			if err == nil || !strings.Contains(err.Error(), "TELEGRAM_STRING_SESSION_FILE") {
				t.Fatalf("LoadFromEnv() error = %v, se esperaba un error sobre el fichero", err)
			}
			assertNoSecretIn(t, err.Error(), testSession)
		})
	}

	t.Run("tokens ilegibles", func(t *testing.T) {
		setRequiredEnv(t)
		t.Setenv(EnvStringSession, testSession)
		t.Setenv("TELEGRAM_BOT_TOKENS_FILE", t.TempDir()) // un directorio no se puede leer como fichero
		if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "TELEGRAM_BOT_TOKENS_FILE") {
			t.Fatalf("LoadFromEnv() error = %v, se esperaba un error sobre el fichero de tokens", err)
		}
	})
}

func TestMissingSessionMentionsFileVariable(t *testing.T) {
	setRequiredEnv(t)
	_, err := LoadFromEnv()
	if err == nil || !strings.Contains(err.Error(), "TELEGRAM_STRING_SESSION_FILE") {
		t.Fatalf("LoadFromEnv() error = %v, debe mencionar TELEGRAM_STRING_SESSION_FILE", err)
	}
}

// Los bots ayudantes no reciben la sesión del Userbot ni los tokens de otros bots.
func TestHelperConfigDropsUserSession(t *testing.T) {
	cfg := &Config{StringSession: testSession, BotTokens: []string{"111:aaa", "222:bbb"}, APIID: 1, APIHash: "h", ChatID: -100, Warnings: []string{"x"}}
	helper := cfg.HelperConfig("222:bbb")
	if helper.StringSession != "" {
		t.Fatal("la configuración del ayudante no debe contener la sesión del Userbot")
	}
	if len(helper.BotTokens) != 1 || helper.BotTokens[0] != "222:bbb" {
		t.Fatalf("el ayudante solo debe tener su token, tiene %d", len(helper.BotTokens))
	}
	if helper.APIID != 1 || helper.APIHash != "h" || helper.ChatID != -100 {
		t.Fatal("el ayudante debe conservar la configuración no secreta")
	}
	if cfg.StringSession != testSession || len(cfg.BotTokens) != 2 {
		t.Fatal("HelperConfig no debe modificar la configuración original")
	}
}

func TestScrubSecretEnv(t *testing.T) {
	t.Setenv(EnvStringSession, testSession)
	t.Setenv(EnvBotTokens, "111:aaa")
	t.Setenv("TELEGRAM_API_ID", "12345")
	ScrubSecretEnv()
	for _, name := range []string{EnvStringSession, EnvBotTokens} {
		if _, ok := os.LookupEnv(name); ok {
			t.Fatalf("%s debe eliminarse del entorno", name)
		}
	}
	if os.Getenv("TELEGRAM_API_ID") != "12345" {
		t.Fatal("ScrubSecretEnv solo debe eliminar secretos")
	}
}
