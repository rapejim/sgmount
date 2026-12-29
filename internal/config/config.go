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
	// VerboseLogs añade a DebugLogs el detalle de cada lectura; lo incluye.
	VerboseLogs bool
	FileUID     uint32
	FileGID     uint32
	// Permisos del montaje. Por defecto 0440/0550: solo leen el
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
	// BotHelperMinChunks son los chunks de un fichero que descarga el Userbot
	// antes de reenviarlo a los bots ayudantes.
	BotHelperMinChunks int
	// BotHelperScaleInterval es la espera mínima, por fichero, entre añadir un
	// bot ayudante y el siguiente.
	BotHelperScaleInterval time.Duration
	// BotHelperErrorPause es cuánto se deja de usar un bot ayudante tras un
	// fallo al descargar. No se aplica a los errores temporales de Telegram
	// con una parte ("-503: Timeout") ni a FLOOD_WAIT.
	BotHelperErrorPause time.Duration

	// Filtros y Exclusiones
	ExcludeTopicIDs   map[int]bool
	ExcludeTopicNames map[string]bool
	IncludeExtensions map[string]bool

	// Sincronización y Streaming
	PollInterval   time.Duration
	ChunkSize      int // en bytes (normalmente 1024 * 1024 = 1MB)
	PrefetchChunks int
	// MaxDownloads es el máximo de descargas de chunks simultáneas de todo el
	// proceso.
	MaxDownloads int
	// MediaServers descarga los chunks por los servidores de Telegram dedicados
	// a ficheros (media_only), que no tienen el límite de velocidad de los
	// normales.
	MediaServers bool

	// Topes de espera por FLOOD_WAIT. Ver LoadFromEnv.
	ReadFloodWaitMax time.Duration
	SyncFloodWaitMax time.Duration

	// Warnings son avisos de configuración que no impiden arrancar. Se
	// registran cuando el logger ya está configurado. Nunca contienen secretos.
	Warnings []string
}

// Variables con secretos. Cada una admite la variante <NOMBRE>_FILE
// con la ruta a un fichero que contiene el valor (Docker secrets, Unraid).
const (
	EnvStringSession = "TELEGRAM_STRING_SESSION"
	EnvBotTokens     = "TELEGRAM_BOT_TOKENS" // #nosec G101 -- nombre de la variable, no un secreto
	fileSuffix       = "_FILE"
)

// Valores fijos, no configurables: funcionan bien con varias reproducciones a
// la vez, y menos variables simplifican la configuración.
const (
	// ChunkSize es el tamaño de cada petición upload.getFile: 1 MB, el máximo
	// que admite Telegram. Uno menor solo multiplica peticiones y FLOOD_WAIT.
	ChunkSize = 1024 * 1024
	// BotHelperMinChunks son los chunks de un fichero que descarga el Userbot
	// antes de reenviarlo a un bot ayudante: las lecturas cortas (análisis de
	// Plex) no reenvían nada.
	BotHelperMinChunks = 16
	// BotHelperScaleInterval es la espera mínima, por fichero, entre añadir un
	// bot ayudante y el siguiente.
	BotHelperScaleInterval = 15 * time.Second
	// BotHelperErrorPause es cuánto se deja de usar un bot tras un fallo.
	BotHelperErrorPause = 15 * time.Second
	// BotHelperIdleTimeout es el tiempo sin uso tras el que se borran las
	// copias de un fichero en los chats de los bots.
	BotHelperIdleTimeout = 15 * time.Minute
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

// DefaultCacheDir es la carpeta de caché por defecto.
const DefaultCacheDir = "/cache"

// LoadFromEnv lee y valida las variables de entorno, asignando valores por defecto seguros.
func LoadFromEnv() (*Config, error) {
	cfg := &Config{
		CacheDir:          getEnvOrDefault("CACHE_DIR", DefaultCacheDir),
		APIHash:           strings.TrimSpace(os.Getenv("TELEGRAM_API_HASH")),
		ExcludeTopicIDs:   make(map[int]bool),
		ExcludeTopicNames: make(map[string]bool),
		IncludeExtensions: make(map[string]bool),
	}
	// Un valor inválido o fuera de rango usa el valor por defecto y deja un
	// aviso en el log, en lugar de sustituirse en silencio.
	cfg.MountPath = ResolveMountPath()
	cfg.warnIfDefaultPath("MOUNT_PATH", DefaultMountPath)
	cfg.warnIfDefaultPath("CACHE_DIR", DefaultCacheDir)
	cfg.CacheSizeMB = cfg.intEnv("CACHE_SIZE_MB", 1024, 64, 65536)
	cfg.PrefetchChunks = cfg.intEnv("PREFETCH_CHUNKS", 16, 0, 64)
	cfg.MaxDownloads = cfg.intEnv("MAX_CONCURRENT_DOWNLOADS", 8, 1, 64)
	cfg.MediaServers = cfg.boolEnv("TELEGRAM_MEDIA_SERVERS", true)
	cfg.DebugLogs = cfg.boolEnv("DEBUG_LOGS", false)
	cfg.VerboseLogs = cfg.boolEnv("VERBOSE_LOGS", false)
	cfg.FileUID = cfg.uint32Env("PUID")
	cfg.FileGID = cfg.uint32Env("PGID")
	cfg.ContentType = strings.ToLower(getEnvOrDefault("CONTENT_TYPE", "shows"))
	if cfg.ContentType != "shows" && cfg.ContentType != "movies" {
		cfg.addWarning(fmt.Sprintf("CONTENT_TYPE=%q no es válido (shows o movies); se usa shows", os.Getenv("CONTENT_TYPE")))
		cfg.ContentType = "shows"
	} else if cfg.ContentType == "shows" {
		cfg.warnIfSet("CONTENT_TYPE")
	}
	cfg.BotHelperIdleTimeout = BotHelperIdleTimeout
	cfg.BotHelperMinChunks = BotHelperMinChunks
	cfg.BotHelperScaleInterval = BotHelperScaleInterval
	cfg.BotHelperErrorPause = BotHelperErrorPause
	// Un tope de 0 es válido: la lectura falla en el acto ante cualquier FLOOD_WAIT.
	cfg.ReadFloodWaitMax = time.Duration(cfg.intEnv("READ_FLOOD_WAIT_MAX_SECONDS", int(DefaultReadFloodWaitMax/time.Second), 0, 3600)) * time.Second
	cfg.SyncFloodWaitMax = time.Duration(cfg.intEnv("SYNC_FLOOD_WAIT_MAX_SECONDS", int(DefaultSyncFloodWaitMax/time.Second), 0, 86400)) * time.Second

	if err := cfg.loadModes(); err != nil {
		return nil, err
	}

	// Secretos: la sesión da control total de la cuenta de Telegram y los
	// tokens, de cada bot. Se prefieren desde fichero.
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
	cfg.PollInterval = time.Duration(cfg.intEnv("POLL_INTERVAL_MINUTES", 30, 1, 1440)) * time.Minute

	// 6. Tamaño de chunk: el máximo que admite upload.getFile por petición.
	cfg.ChunkSize = ChunkSize

	// 7. Parsear EXCLUDE_TOPIC_IDS
	if rawIDs := os.Getenv("EXCLUDE_TOPIC_IDS"); rawIDs != "" {
		for _, part := range strings.Split(rawIDs, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if id, err := strconv.Atoi(part); err == nil {
				cfg.ExcludeTopicIDs[id] = true
			} else {
				cfg.addWarning(fmt.Sprintf("EXCLUDE_TOPIC_IDS: %q no es un ID de tema válido; se ignora", part))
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
	if len(cfg.IncludeExtensions) == 1 && cfg.IncludeExtensions[".mkv"] {
		cfg.warnIfSet("INCLUDE_EXTENSIONS")
	}

	return cfg, nil
}

// HelperConfig devuelve la configuración de un bot ayudante: una copia con
// solo su propio token y sin la sesión del Userbot, que los bots no usan y no
// deben poder filtrar. Los mapas de filtros se comparten porque son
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
// configurar), se mantiene la lectura para todos (0444/0555)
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
	// El valor por defecto depende de PUID y PGID: 0444/0555 si son 0.
	natFile, natDir := uint32(0440), uint32(0550)
	if c.FileUID == 0 && c.FileGID == 0 {
		natFile, natDir = 0444, 0555
	}
	if c.FileMode == natFile {
		c.warnIfSet("FILE_MODE")
	}
	if c.DirMode == natDir {
		c.warnIfSet("DIR_MODE")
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

// warnIfSet avisa de que la variable key está definida con su valor por
// defecto: sobra, o el usuario quería poner otro valor y se equivocó.
func (c *Config) warnIfSet(key string) {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return
	}
	c.addWarning(fmt.Sprintf("%s=%q es el valor por defecto: no hace falta definirla (revísala si querías otro valor)", key, val))
}

// warnIfDefaultPath avisa si la ruta de key, ya normalizada, es la de por defecto.
func (c *Config) warnIfDefaultPath(key, def string) {
	if val := strings.TrimSpace(os.Getenv(key)); val != "" && filepath.Clean(val) == def {
		c.warnIfSet(key)
	}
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
	data, err := os.ReadFile(path) // #nosec G304 G703 -- ruta del secreto elegida por el administrador (*_FILE)
	if err != nil {
		// El error de os incluye la ruta, nunca el contenido.
		if errors.Is(err, fs.ErrPermission) {
			// El contenedor no corre como root: el fichero (0600)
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

// SplitArchivesEnabled indica si se muestra el contenido de los zips partidos
// en lugar de sus partes: hace falta incluir las partes (.001) y la extensión de
// algún fichero de su interior (p. ej. .mkv).
func (c *Config) SplitArchivesEnabled() bool {
	if !c.IncludeExtensions[".001"] {
		return false
	}
	for ext := range c.IncludeExtensions {
		if !isPartExtension(ext) {
			return true
		}
	}
	return false
}

// IsArchiveEntryIncluded comprueba si se muestra un fichero del interior de un
// zip partido.
func (c *Config) IsArchiveEntryIncluded(fileName string) bool {
	return !isPartExtension(filepath.Ext(fileName)) && c.IsExtensionIncluded(fileName)
}

// isPartExtension indica una extensión numérica, como .001.
func isPartExtension(ext string) bool {
	return len(ext) > 1 && strings.Trim(ext[1:], "0123456789") == ""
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

// intEnv lee un entero en [min, max]. Ausente usa fallback; inválido o fuera
// de rango, fallback con un aviso.
func (c *Config) intEnv(key string, fallback, min, max int) int {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	i, err := strconv.Atoi(val)
	if err != nil || i < min || i > max {
		c.addWarning(fmt.Sprintf("%s=%q no es válido (entero entre %d y %d); se usa %d", key, val, min, max, fallback))
		return fallback
	}
	if i == fallback {
		c.warnIfSet(key)
	}
	return i
}

func (c *Config) boolEnv(key string, fallback bool) bool {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(val)
	if err != nil {
		c.addWarning(fmt.Sprintf("%s=%q no es válido (true o false); se usa %t", key, val, fallback))
		return fallback
	}
	if parsed == fallback {
		c.warnIfSet(key)
	}
	return parsed
}

func (c *Config) uint32Env(key string) uint32 {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return 0
	}
	i, err := strconv.ParseUint(val, 10, 32)
	if err != nil {
		c.addWarning(fmt.Sprintf("%s=%q no es un ID numérico válido; se usa 0", key, val))
		return 0
	}
	if i == 0 {
		c.warnIfSet(key)
	}
	return uint32(i)
}

// LibraryKey identifica lo que decide qué ficheros forman la biblioteca. Si
// cambia, el índice guardado no sirve de base y hay que rehacerlo.
func (c *Config) LibraryKey() string {
	topicIDs := make([]int, 0, len(c.ExcludeTopicIDs))
	for id := range c.ExcludeTopicIDs {
		topicIDs = append(topicIDs, id)
	}
	sort.Ints(topicIDs)
	topicNames := make([]string, 0, len(c.ExcludeTopicNames))
	for name := range c.ExcludeTopicNames {
		topicNames = append(topicNames, name)
	}
	sort.Strings(topicNames)
	return fmt.Sprintf("%d|%s|%q|%v|%q", c.ChatID, c.ContentType, c.IncludedExtensions(), topicIDs, topicNames)
}
