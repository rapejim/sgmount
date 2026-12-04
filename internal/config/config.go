package config

import (
	"errors"
	"fmt"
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
}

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
		StringSession:     strings.TrimSpace(os.Getenv("TELEGRAM_STRING_SESSION")),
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
	for _, token := range strings.Split(os.Getenv("TELEGRAM_BOT_TOKENS"), ",") {
		if token = strings.TrimSpace(token); token != "" {
			cfg.BotTokens = append(cfg.BotTokens, token)
		}
	}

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
		return nil, errors.New("variable de entorno requerida faltante: TELEGRAM_STRING_SESSION (obligatoria para indexar Telegram)")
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
