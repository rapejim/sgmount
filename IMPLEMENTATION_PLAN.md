# Plan de Implementación: `sgmount` - Montaje Virtual FUSE de Telegram para Plex

## Descripción del Proyecto
`sgmount` es una aplicación escrita en **Go** y contenerizada en **Docker** (compatible con arquitecturas `linux/amd64` y `linux/arm64`) que monta un sistema de archivos virtual **FUSE** reflejando los temas (*forum topics*) de un supergrupo de Telegram. 

- Cada tema se proyecta como una carpeta en el sistema de archivos.
- Dentro de cada carpeta se listan los archivos multimedia (`*.mkv`, configurables) subidos al tema correspondiente.
- Se implementa exclusión de temas por ID y/o por Nombre mediante variables de entorno.
- Las lecturas de los archivos se sirven bajo demanda por bloques (*chunks* de MTProto), permitiendo reproducción fluida y avance rápido (*seeking*) en **Plex Media Server** u otros reproductores.
- El repositorio cuenta con control de versiones en **Git**.

---

## Decisiones Técnicas Confirmadas

1. **Lenguaje:** **Go (Golang 1.27+)**
   - Binario estático compilado con FUSE (`hanwen/go-fuse/v2`).
   - Cliente MTProto nativo en Go: `github.com/gotd/td`.
   - Imágenes Docker ultraligeras y seguras (~25-35 MB) multi-arquitectura (`amd64` y `arm64`).

2. **Userbot con bots ayudantes:**
   - `TELEGRAM_STRING_SESSION` es obligatoria para indexar temas, mensajes y metadatos.
   - `TELEGRAM_BOT_TOKENS` es opcional; los bots pasan una prueba por chat privado y se usan solo para descargar chunks.
   - Los diálogos de ayudantes se mantienen en el archivo; las pruebas `/start` se borran tras verificarse y las copias privadas se eliminan tras `config.BotHelperIdleTimeout` (15 min, fijo) sin actividad (15 minutos por defecto).
   - Herramienta CLI auxiliar (`cmd/auth`) para generar cómodamente la sesión de usuario de forma guiada (teléfono + SMS + 2FA).

3. **Estrategia de Detección de Archivos:**
   - **Escaneo inicial en arranque:** Reconstruye el catálogo y árbol de directorios de temas y archivos.
   - **Polling periódico:** Temporizador configurable mediante `POLL_INTERVAL_MINUTES` (por defecto cada 15 o 30 minutos). Diseñado con *rate limiting* y pausas entre temas para eliminar cualquier riesgo de `FLOOD_WAIT`.

4. **Caché y Protección contra el Escáner de Plex:**
   - Almacenamiento local de metadatos (tamaños, nombres, `file_id`, mensajes).
   - **Chunk Cache & Prefetcher:** Caché LRU de chunks en memoria (`CACHE_SIZE_MB`) para las peticiones de Plex, sin tratamiento especial de los primeros o últimos megabytes, y precarga solo con lectura secuencial.

5. **Compartición en Docker (Plex Media Server):**
   - Configuración en `docker-compose.yml` con permisos FUSE (`/dev/fuse`, `SYS_ADMIN`) y propagación de montajes:
     - `sgmount`: volumen en modo `rshared`.
     - `plex`: volumen en modo `rslave`.

---

## Variables de Entorno

```env
# --- FUSE y Directorios ---
MOUNT_PATH=/mnt/host/media            # Ruta donde se monta el sistema de archivos (carpeta padre en /mnt/host)
CACHE_DIR=/cache                      # Directorio para metadatos y chunks temporales
CACHE_SIZE_MB=1024                    # Tamaño máximo de caché temporal de chunks

# --- Credenciales de Telegram (MTProto) ---
TELEGRAM_API_ID=                      # Obtenido en my.telegram.org
TELEGRAM_API_HASH=                    # Obtenido en my.telegram.org
TELEGRAM_BOT_TOKENS=                  # Uno o varios tokens separados por comas
TELEGRAM_STRING_SESSION=              # String session (si se usa cuenta de usuario)
TELEGRAM_CHAT_ID=                     # ID del supergrupo (ej: -1001234567890)

# --- Filtros de Exclusión e Inclusión ---
EXCLUDE_TOPIC_IDS=1,2                 # IDs de temas a ignorar separados por coma
EXCLUDE_TOPIC_NAMES=General,Normas    # Nombres de temas a ignorar separados por coma
INCLUDE_EXTENSIONS=.mkv               # Extensiones a mostrar (por defecto .mkv)

# --- Sincronización y Rendimiento ---
POLL_INTERVAL_MINUTES=30              # Intervalo de sondeo periódico
PREFETCH_CHUNKS=16                    # Chunks adyacentes a precargar en lectura secuencial
```

---

## Estructura del Repositorio

```
sgmount/
├── .gitignore
├── .dockerignore
├── Dockerfile                        # Multi-stage build para linux/amd64 y linux/arm64
├── docker-compose.yml                # Despliegue conjunto sgmount + Plex Media Server
├── Makefile                          # Comandos make build, make auth, make run, etc.
├── README.md                         # Documentación detallada en español
├── README.IA.MD                      # Especificaciones exhaustivas para mantenimiento por IA
├── IMPLEMENTATION_PLAN.md            # Plan técnico y arquitectura
├── go.mod
├── go.sum
├── cmd/
│   ├── sgmount/
│   │   └── main.go                   # Punto de entrada de la aplicación principal
│   └── auth/
│       └── main.go                   # CLI para generar el TELEGRAM_STRING_SESSION
└── internal/
    ├── config/                       # Lectura y validación de variables de entorno
    ├── model/                        # Estructuras de datos (Topic, FileNode, Chunk, etc.)
    ├── telegram/                     # Cliente MTProto (gotd), autenticación y escaneo de mensajes
    ├── cache/                        # Almacén de metadatos y buffer LRU de chunks
    ├── stream/                       # Lector de rangos (io.ReaderAt) sobre bloques de Telegram
    └── fuse/                         # Implementación del filesystem FUSE (directorios y archivos)
```
