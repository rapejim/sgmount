package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Config almacena toda la configuración de la aplicación obtenida desde variables de entorno.
type Config struct {
	// Rutas de FUSE y Caché
	MountPath   string
	CacheDir    string
	CacheSizeMB int
	ContentType string
	DebugLogs   bool
	FileUID     uint32
	FileGID     uint32
	// Permisos del montaje (SGM-008). Por defecto 0440/0550: solo leen el
	// propietario (PUID) y el grupo (PGID).
	FileMode uint32
	DirMode  uint32

	// Credenciales de Telegram MTProto
	APIID                int
	APIHash              string
	BotTokens            []string
	StringSession        string
	ChatID               int64
	BotHelperIdleTimeout time.Duration

	// Filtros y Exclusiones
	ExcludeTopicIDs   map[int]bool
	ExcludeTopicNames map[string]bool
	IncludeExtensions map[string]bool

	// Sincronización y Streaming
	PollInterval   time.Duration
	ChunkSize      int // en bytes (normalmente 1024 * 1024 = 1MB)
	PrefetchChunks int

	// Topes de espera por FLOOD_WAIT (SGM-015). Ver LoadFromEnv.
	ReadFloodWaitMax time.Duration
	SyncFloodWaitMax time.Duration

	// Warnings son avisos de configuración que no impiden arrancar. Se
	// registran cuando el logger ya está configurado. Nunca contienen secretos.
	Warnings []string
}

// Variables con secretos (SGM-009). Cada una admite la variante <NOMBRE>_FILE
// con la ruta a un fichero que contiene el valor (Docker secrets, Unraid).
const (
	EnvStringSession = "TELEGRAM_STRING_SESSION"
	EnvBotTokens     = "TELEGRAM_BOT_TOKENS"
	fileSuffix       = "_FILE"
)

// secretEnvVars son las variables que ScrubSecretEnv elimina del entorno.
var secretEnvVars = []string{EnvStringSession, EnvBotTokens}

// Valores por defecto de los topes de FLOOD_WAIT. La lectura es interactiva
// (Plex espera la respuesta), así que su tope es corto; la sincronización corre
// en segundo plano y se reanuda desde su checkpoint, así que admite más.
const (
	DefaultReadFloodWaitMax = 60 * time.Second
	DefaultSyncFloodWaitMax = 15 * time.Minute
)

// LoadFromEnv lee y valida las variables de entorno, asignando valores por defecto seguros.
func LoadFromEnv() (*Config, error) {
	cfg := &Config{
		MountPath:         getEnvOrDefault("MOUNT_PATH", "/mnt/telegram"),
		CacheDir:          getEnvOrDefault("CACHE_DIR", "/cache"),
		CacheSizeMB:       getEnvAsInt("CACHE_SIZE_MB", 1024),
		ContentType:       strings.ToLower(getEnvOrDefault("CONTENT_TYPE", "shows")),
		DebugLogs:         getEnvAsBool("DEBUG_LOGS", false),
		APIHash:           strings.TrimSpace(os.Getenv("TELEGRAM_API_HASH")),
		ExcludeTopicIDs:   make(map[int]bool),
		ExcludeTopicNames: make(map[string]bool),
		IncludeExtensions: make(map[string]bool),
		PrefetchChunks:    getEnvAsInt("PREFETCH_CHUNKS", 8),
		FileUID:           getEnvAsUint32("PUID", 0),
		FileGID:           getEnvAsUint32("PGID", 0),
	}
	idleMinutes := getEnvAsInt("BOT_HELPER_IDLE_TIMEOUT_MINUTES", 15)
	if idleMinutes < 1 {
		idleMinutes = 15
	}
	cfg.BotHelperIdleTimeout = time.Duration(idleMinutes) * time.Minute
	// Un tope de 0 es válido: la lectura falla en el acto ante cualquier FLOOD_WAIT.
	cfg.ReadFloodWaitMax = getEnvAsSeconds("READ_FLOOD_WAIT_MAX_SECONDS", DefaultReadFloodWaitMax)
	cfg.SyncFloodWaitMax = getEnvAsSeconds("SYNC_FLOOD_WAIT_MAX_SECONDS", DefaultSyncFloodWaitMax)

	if err := cfg.loadModes(); err != nil {
		return nil, err
	}

	// Secretos: la sesión da control total de la cuenta de Telegram y los
	// tokens, de cada bot. Se prefieren desde fichero (SGM-009).
	session, warning, err := loadSecret(EnvStringSession)
	if err != nil {
		return nil, err
	}
	cfg.StringSession = session
	cfg.addWarning(warning)
	tokens, warning, err := loadSecret(EnvBotTokens)
	if err != nil {
		return nil, err
	}
	cfg.addWarning(warning)
	cfg.BotTokens = splitTokens(tokens)

	// 1. Validar API_ID
	apiIDStr := os.Getenv("TELEGRAM_API_ID")
	if apiIDStr == "" {
		return nil, errors.New("variable de entorno requerida faltante: TELEGRAM_API_ID")
	}
	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil || apiID <= 0 {
		return nil, fmt.Errorf("TELEGRAM_API_ID inválido: %s", apiIDStr)
	}
	cfg.APIID = apiID

	// 2. Validar API_HASH
	if cfg.APIHash == "" {
		return nil, errors.New("variable de entorno requerida faltante: TELEGRAM_API_HASH")
	}

	// 3. Validar CHAT_ID
	chatIDStr := os.Getenv("TELEGRAM_CHAT_ID")
	if chatIDStr == "" {
		return nil, errors.New("variable de entorno requerida faltante: TELEGRAM_CHAT_ID")
	}
	chatID, err := strconv.ParseInt(chatIDStr, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("TELEGRAM_CHAT_ID inválido: %s", chatIDStr)
	}
	cfg.ChatID = chatID

	// La indexación completa del grupo requiere una sesión de usuario.
	if cfg.StringSession == "" {
		return nil, errors.New("sesión de usuario requerida faltante: define TELEGRAM_STRING_SESSION_FILE (recomendado) o TELEGRAM_STRING_SESSION; es obligatoria para indexar Telegram")
	}

	// 5. Intervalo de Polling
	pollMin := getEnvAsInt("POLL_INTERVAL_MINUTES", 30)
	if pollMin < 1 {
		pollMin = 1
	}
	cfg.PollInterval = time.Duration(pollMin) * time.Minute

	// 6. Tamaño de Chunks MTProto (por defecto 1024 KB = 1 MB)
	chunkKB := getEnvAsInt("CHUNK_SIZE_KB", 1024)
	chunkBytes := chunkKB * 1024
	if chunkKB <= 0 || chunkBytes > 1024*1024 || (1024*1024)%chunkBytes != 0 {
		// Telegram requiere límites de hasta 1 MB que dividan exactamente 1 MB.
		chunkKB = 1024
	}
	cfg.ChunkSize = chunkKB * 1024

	// 7. Parsear EXCLUDE_TOPIC_IDS
	if rawIDs := os.Getenv("EXCLUDE_TOPIC_IDS"); rawIDs != "" {
		for _, part := range strings.Split(rawIDs, ",") {
			part = strings.TrimSpace(part)
			if id, err := strconv.Atoi(part); err == nil {
				cfg.ExcludeTopicIDs[id] = true
			}
		}
	}

	// 8. Parsear EXCLUDE_TOPIC_NAMES
	if rawNames := os.Getenv("EXCLUDE_TOPIC_NAMES"); rawNames != "" {
		for _, name := range strings.Split(rawNames, ",") {
			name = strings.TrimSpace(strings.ToLower(name))
			if name != "" {
				cfg.ExcludeTopicNames[name] = true
			}
		}
	}

	// 9. Parsear INCLUDE_EXTENSIONS
	rawExts := getEnvOrDefault("INCLUDE_EXTENSIONS", ".mkv")
	for _, ext := range strings.Split(rawExts, ",") {
		ext = strings.TrimSpace(strings.ToLower(ext))
		if ext != "" {
			if !strings.HasPrefix(ext, ".") {
				ext = "." + ext
			}
			cfg.IncludeExtensions[ext] = true
		}
	}

	return cfg, nil
}

// HelperConfig devuelve la configuración de un bot ayudante: una copia con
// solo su propio token y sin la sesión del Userbot, que los bots no usan y no
// deben poder filtrar (SGM-009). Los mapas de filtros se comparten porque son
// de solo lectura tras LoadFromEnv.
func (c *Config) HelperConfig(token string) *Config {
	helper := *c
	helper.StringSession = ""
	helper.BotTokens = []string{token}
	helper.Warnings = nil
	return &helper
}

// ScrubSecretEnv elimina del entorno del proceso las variables con secretos,
// una vez leídas por LoadFromEnv, para que no las hereden los procesos hijos
// (p. ej. fusermount). No las borra de /proc/<pid>/environ ni de docker
// inspect, que reflejan el entorno inicial: para eso hay que usar *_FILE.
func ScrubSecretEnv() {
	for _, name := range secretEnvVars {
		_ = os.Unsetenv(name)
	}
}

// loadModes lee FILE_MODE y DIR_MODE (octal). Sin definirlas, el montaje
// solo es legible por PUID y PGID (0440/0550). Si PUID y PGID son 0 (sin
// configurar), se mantiene la lectura para todos (0444/0555), como antes,
// para no dejar a Plex sin acceso, y se avisa.
func (c *Config) loadModes() error {
	defFile, defDir := uint32(0440), uint32(0550)
	_, fileSet := os.LookupEnv("FILE_MODE")
	_, dirSet := os.LookupEnv("DIR_MODE")
	if c.FileUID == 0 && c.FileGID == 0 && !fileSet && !dirSet {
		defFile, defDir = 0444, 0555
		c.addWarning("PUID y PGID son 0: el montaje es legible por cualquier usuario del host. Define PUID/PGID con el usuario de Plex para restringirlo a él (FILE_MODE 0440, DIR_MODE 0550)")
	}
	var err error
	if c.FileMode, err = parseMode("FILE_MODE", defFile); err != nil {
		return err
	}
	if c.DirMode, err = parseMode("DIR_MODE", defDir); err != nil {
		return err
	}
	return nil
}

// parseMode lee un permiso octal (p. ej. 0440 o 440) de la variable name.
// Solo admite bits rwx (1–0777; 0 haría que go-fuse publicara 0644): un valor inválido es un error, no se
// sustituye en silencio.
func parseMode(name string, fallback uint32) (uint32, error) {
	val := strings.TrimSpace(os.Getenv(name))
	if val == "" {
		return fallback, nil
	}
	mode, err := strconv.ParseUint(val, 8, 32)
	if err != nil || mode == 0 || mode > 0777 {
		return 0, fmt.Errorf("%s=%q no es un permiso octal válido (p. ej. 0440)", name, val)
	}
	return uint32(mode), nil
}

func (c *Config) addWarning(warning string) {
	if warning != "" {
		c.Warnings = append(c.Warnings, warning)
	}
}

// loadSecret lee el secreto name desde el fichero indicado en name_FILE o,
// si esa variable no está definida, desde la variable name. Si están las dos
// gana el fichero y se devuelve un aviso. Si solo está la variable, también se
// avisa de que conviene usar el fichero. Ni los errores ni los avisos incluyen
// el valor del secreto.
func loadSecret(name string) (value, warning string, err error) {
	fileVar := name + fileSuffix
	envValue := strings.TrimSpace(os.Getenv(name))
	path := strings.TrimSpace(os.Getenv(fileVar))
	if path == "" {
		if envValue != "" {
			warning = fmt.Sprintf("%s se lee de una variable de entorno, visible con docker inspect y en /proc; se recomienda usar %s con un fichero de permisos 0600", name, fileVar)
		}
		return envValue, warning, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// El error de os incluye la ruta, nunca el contenido.
		if errors.Is(err, fs.ErrPermission) {
			// El contenedor no corre como root (SGM-007): el fichero (0600)
			// debe pertenecer al UID/GID del proceso.
			uid, gid := os.Getuid(), os.Getgid()
			return "", "", fmt.Errorf("no se pudo leer %s: %w (el proceso corre como uid=%d gid=%d; en el host, ejecuta: chown %d:%d sobre el fichero y mantén permisos 0600)", fileVar, err, uid, gid, uid, gid)
		}
		return "", "", fmt.Errorf("no se pudo leer %s: %w", fileVar, err)
	}
	value = strings.TrimSpace(string(data))
	if value == "" {
		return "", "", fmt.Errorf("%s apunta a un fichero vacío: %s", fileVar, path)
	}
	if envValue != "" {
		warning = fmt.Sprintf("%s y %s están definidas; se usa el fichero y se ignora la variable de entorno. Elimina %s de la configuración del contenedor", fileVar, name, name)
	}
	return value, warning, nil
}

// splitTokens separa tokens por comas o saltos de línea.
func splitTokens(raw string) []string {
	var tokens []string
	for _, token := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if token = strings.TrimSpace(token); token != "" {
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// IsTopicExcluded comprueba si un tema debe ser omitido según su ID o su nombre.
func (c *Config) IsTopicExcluded(topicID int, topicName string) bool {
	if c.ExcludeTopicIDs[topicID] {
		return true
	}
	cleanName := strings.ToLower(strings.TrimSpace(topicName))
	return c.ExcludeTopicNames[cleanName]
}

// IsExtensionIncluded comprueba si la extensión del archivo cumple con el filtro configurado.
func (c *Config) IsExtensionIncluded(fileName string) bool {
	ext := strings.ToLower(filepath.Ext(fileName))
	return c.IncludeExtensions[ext]
}

// IncludedExtensions returns configured extensions in stable order.
func (c *Config) IncludedExtensions() []string {
	extensions := make([]string, 0, len(c.IncludeExtensions))
	for extension := range c.IncludeExtensions {
		extensions = append(extensions, extension)
	}
	sort.Strings(extensions)
	return extensions
}

func getEnvOrDefault(key, fallback string) string {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		return val
	}
	return fallback
}

func getEnvAsInt(key string, fallback int) int {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		if i, err := strconv.Atoi(val); err == nil {
			return i
		}
	}
	return fallback
}

// getEnvAsSeconds lee una duración en segundos (>= 0). Un valor ausente,
// inválido o negativo usa fallback.
func getEnvAsSeconds(key string, fallback time.Duration) time.Duration {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		if seconds, err := strconv.Atoi(val); err == nil && seconds >= 0 {
			return time.Duration(seconds) * time.Second
		}
	}
	return fallback
}

func getEnvAsBool(key string, fallback bool) bool {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		if parsed, err := strconv.ParseBool(val); err == nil {
			return parsed
		}
	}
	return fallback
}

func getEnvAsUint32(key string, fallback uint32) uint32 {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		if i, err := strconv.ParseUint(val, 10, 32); err == nil {
			return uint32(i)
		}
	}
	return fallback
}
