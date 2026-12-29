# README.IA.MD - Manual Técnico de Arquitectura y Desarrollo para Agentes IA

Este documento contiene las directrices de ingeniería, arquitectura, dependencias y consideraciones críticas necesarias para que cualquier **Agente de IA** (o desarrollador) pueda mantener, refactorizar, extender o depurar el proyecto **`sgmount`**.

---

## 1. Visión y Propósito del Proyecto

`sgmount` es un puente entre el protocolo MTProto de Telegram y el sistema de archivos virtual POSIX (vía FUSE en Linux), diseñado específicamente para servir bibliotecas multimedia a servidores como **Plex Media Server** o **Jellyfin**.

### El Flujo de Datos
```mermaid
flowchart LR
    subgraph Telegram["Telegram Cloud (MTProto)"]
        Chat[Supergrupo con Temas]
        Doc[Mensajes con Documentos .mkv]
    end

    subgraph sgmount["Contenedor sgmount (Go)"]
        TGClient[telegram.Client (gotd)]
        Poll[Polling Ticker & Sync]
        Meta[(MetadataStore)]
        ChunkCache[(MemoryChunkCache LRU)]
        Stream[stream.FileReader]
        FUSEFS[internal/fuse RootNode/TopicNode/FileNode]
    end

    subgraph Host["Host Linux /dev/fuse"]
        MountPoint["/mnt/media/telegram (rshared)"]
    end

    subgraph PlexContainer["Contenedor Plex Media Server"]
        PlexMount["/data/telegram (rslave)"]
        Scanner["ffprobe / Media Analyzer"]
        Player["Video Player / Direct Stream"]
    end

    Chat --> Poll
    Doc -. MTProto Chunks .-> TGClient
    Poll --> Meta
    TGClient --> ChunkCache
    ChunkCache --> Stream
    Stream --> FUSEFS
    FUSEFS --> MountPoint
    MountPoint --> PlexMount
    PlexMount --> Scanner
    PlexMount --> Player
```

---

## 2. Mapa del Código Fuente y Responsabilidades

```
sgmount/
├── cmd/
│   ├── sgmount/main.go        # Entrypoint principal: arranque de logger, carga de config,
│   │                          # conexión inicial, cold-start scan, montaje FUSE,
│   │                          # y graceful shutdown (SIGINT/SIGTERM).
│   ├── sgmount/sync.go        # librarySync: ciclos, sincronización por cambios y búsqueda completa.
│   ├── sgmount/control.go     # Orden `sgmount resync` y el socket por el que habla con el proceso.
│   └── auth/main.go           # CLI interactivo: flujo de login MTProto (phone + SMS/app + 2FA)
│                              # y guardar la sesión de usuario en un fichero 0600.
├── internal/
│   ├── logging/logging.go     # Logger y niveles: DEBUG (una línea por operación) y VERBOSE (detalle por lectura).
│   ├── model/model.go         # Entidades del dominio: Topic, FileItem y ubicaciones de archivos.
│   ├── config/config.go       # Parsing y validación estricta de variables de entorno.
│   │   └── config_test.go     # Tests unitarios de exclusión de temas y extensiones.
│   ├── cache/cache.go         # Capa de almacenamiento: MemoryChunkCache (LRU de bloques) y
│   │   │                      # MetadataStore (árbol temas/archivos con persistencia JSON
│   │   │                      # e índice de nombres visibles saneados y únicos).
│   │   └── cache_test.go      # Tests de desalojo LRU y serialización/deserialización atómica.
│   ├── fsname/fsname.go       # Saneado (Sanitize) y desduplicado determinista (Assign) de
│   │                          # nombres de entrada FUSE elegidos por terceros.
│   ├── splitzip/              # Índice de zips partidos (.zip.001...): agrupa partes y localiza ficheros Store
│   ├── stream/extents.go      # Lectura de un fichero repartido entre varias partes
│   ├── stream/reader.go       # Implementación de io.ReaderAt: mapeo de offsets arbitrarios a chunks
│   │   │                      # de 1MB, deduplicación de descargas concurrentes y prefetcher
│   │   │                      # (uno por fichero, solo con lectura secuencial).
│   │   ├── limiter.go         # Límite global de descargas simultáneas y resumen periódico.
│   │   └── reader_test.go     # Tests de solapamiento de límites de chunks, EOF y simulación.
│   ├── telegram/client.go     # Adaptador MTProto sobre gotd/td: sesión de usuario y bots ayudantes,
│   │                          # resolución de peer, escaneo de temas y descarga upload.getFile.
│   ├── telegram/changes.go    # Cambios del grupo desde un punto (updates.getChannelDifference).
│   └── fuse/fs.go             # Adaptador FUSE con go-fuse/v2: RootNode (carpetas de temas),
│                              # TopicNode (ficheros .mkv), FileNode y FileHandle (ReadAt).
├── Dockerfile                 # Multi-stage build (golang:1.27.5-alpine -> alpine:3.23 con fuse3).
├── docker-compose.yml         # Ejemplo de despliegue de sgmount + Plex.
└── Makefile                   # Tareas estándar: build, test, vuln, auth, docker-build, up, down.
```

---

## 3. Principios Críticos de Telegram MTProto y Manejo de API

### 3.1. Autenticación y Precedencia
1. **Sesión requerida:** la sesión de usuario es obligatoria para indexar el supergrupo y obtener metadatos. Se lee de `TELEGRAM_STRING_SESSION_FILE` (recomendado) o de `TELEGRAM_STRING_SESSION`.
2. **Bots ayudantes opcionales:** tokens en `TELEGRAM_BOT_TOKENS_FILE` (comas o uno por línea) o en `TELEGRAM_BOT_TOKENS` (comas). Los bots solo reciben copias privadas bajo demanda para descargar chunks.
   - **Secretos:** la sesión da control total de la cuenta. `config.loadSecret` lee `<VAR>_FILE` y, si no está, `<VAR>`; con las dos gana el fichero y se añade un aviso a `Config.Warnings` (que `main` registra al tener logger). Ni errores ni avisos incluyen el valor. Tras cargar, `main` llama a `config.ScrubSecretEnv` para que los procesos hijos (fusermount) no hereden los secretos; esto no los quita de `/proc/<pid>/environ` ni de `docker inspect`. Los ayudantes se crean con `Config.HelperConfig(token)`: copia sin `StringSession` y con solo su token. **Nunca registres `Config` completo ni copies la configuración del Userbot a un ayudante.**
   - **`cmd/auth`:** guarda la sesión en `-o` / `TELEGRAM_STRING_SESSION_FILE` / `./telegram_session` con permisos `0600` (temporal + rename; sin `-force` no sobrescribe) y valida el destino antes del login. `-print` solo se acepta si stdout es una terminal (`isTerminal`).
3. **Límite de tamaño:**
   - User Session normal: **Máximo 2 GB**.
   - User Session Premium: **Hasta 4 GB** por archivo.
4. **Bots ayudantes:** No necesitan estar añadidos al supergrupo ni tener privacidad de grupo desactivada. El Userbot comprueba el chat privado, borra el mensaje de prueba, archiva el diálogo si hace falta y envía copias bajo demanda.
   - **Reenvío gradual (`fetchChunkWithHelper`/`pickHelper`):** cada fichero lo descarga el Userbot hasta `config.BotHelperMinChunks` (16, fijo) chunks (contados mientras el estado del fichero vive, es decir, hasta `config.BotHelperIdleTimeout` (15 min, fijo) sin uso). Después se reenvía en segundo plano (`forwardToHelper`, uno a la vez por fichero) a un solo bot, elegido por `nextHelperFor`: entre los que aún no tienen el fichero, el que tiene copia de menos ficheros en ese momento y, con empate, por turnos (así no se carga siempre el primero de `helperBots`). Se añade otro bot únicamente cuando ningún bot con copia admite más descargas de ese fichero (`helperFileState.busy` frente a `downloadParallelism`) y han pasado `config.BotHelperScaleInterval` (15 s, fijo) desde la última copia (`lastCopyAt`; el primer bot no espera). Dentro de la espera se usa el bot con copia menos ocupado. Mientras llega la copia descarga el Userbot. `PrefetchParallelism(file)` suma lo que admite cada bot con copia de ese fichero o, si no hay ninguno, el Userbot (`downloadParallelism`): 4 chunks a la vez por los servidores de ficheros (`fileServersParallelism`) y 1 por los normales, en pausa o con `FLOOD_WAIT`, donde pedir más no aumenta la velocidad. Si un reenvío falla, ese bot no se usa para el fichero y su copia se borra en el acto. Los fallos al descargar se tratan según su causa. Un error temporal de Telegram con la parte (`-503: Timeout`, 500; `isTransientChunkError`) se reintenta tras 1, 2, 4 y 8 s (`waitTransientRetry`) mientras quepa en `READ_FLOOD_WAIT_MAX_SECONDS`, sin pausar el bot ni reenviar; la precarga no lo reintenta y lo cede con `floodwait.Defer` para que lo reintente la lectura que la espera. Motivo: cuando Telegram no puede servir una parte, falla igual para todos los bots durante 1–2 minutos, y pausar bots solo provocaría reenvíos en cascada. Un `FLOOD_WAIT` de un bot lo pausa solo lo que dura la espera, sin reenvío urgente. Cualquier otro fallo pausa el bot `config.BotHelperErrorPause` (15 s, fijo) (`pauseHelper`/`helperAvailable`) y `retryHelper` pide el chunk a otro bot con copia o reenvía a otro sin esperar el intervalo, pero como mucho una vez por fichero cada `config.BotHelperScaleInterval` (15 s, fijo) (`lastUrgentAt`). Si todos los bots con copia están en pausa y no hay fallo de por medio, no se reenvía. Cada bot hace como mucho `downloadParallelism` `upload.getFile` a la vez (`helperSlot`) y las lecturas pasan por delante de la precarga. El Userbot es el último recurso y, si está en `FLOOD_WAIT` (`floodGate.Remaining`), no se le asigna un chunk mientras llega una copia si hay un bot con copia, aunque esté ocupado. Motivo: si el fallo de un bot cae en el Userbot ya limitado, la lectura agota `READ_FLOOD_WAIT_MAX_SECONDS`. El reenvío es gradual porque `messages.sendMedia` tiene límites mucho más estrictos que `upload.getFile`: reenviar a todos los bots en el primer chunk supondría miles de envíos al analizar una biblioteca. Las copias antiguas se limpian al iniciar y las actuales tras el timeout de inactividad. Cada bot usa su propia referencia para `upload.getFile`.
   - **Borrado verificado:** los IDs de mensajes privados comparten un único espacio en la cuenta del Userbot y el borrado usa `Revoke: true`, así que nunca se borra un ID sin comprobarlo antes (`internal/telegram/helper_cleanup.go`). `sentMessageID` solo acepta el mensaje saliente del chat del bot con el texto enviado (correlado por `random_id` vía `UpdateMessageID`), y `deleteHelperMessages` vuelve a consultar los IDs con `messages.getMessages` y descarta (y registra) los que sean entrantes, de otro chat o con otro texto.
   - **Cancelaciones:** si se cancela `prepareHelperCopies`, sus copias se borran en segundo plano (por ID verificado o, si no se llegó a conocer, por la etiqueta exacta en el historial reciente del bot) y el estado no se queda en caché: las lecturas que esperaban esa preparación la reintentan. Si ningún bot confirma la copia, también se borra al momento.
   - **Al arrancar:** se revisan hasta 10 páginas de 100 mensajes de cada chat de ayudante y se registra cuántas copias huérfanas (p. ej. de un proceso que murió) se eliminan.

### 3.2. Chunks y Descargas (`upload.getFile`)
- Telegram MTProto exige que los bloques solicitados mediante `upload.getFile` cumplan las siguientes restricciones:
  1. El parámetro `offset` debe ser **estrictamente múltiplo del tamaño del chunk**.
  2. El parámetro `limit` (tamaño de chunk) debe ser múltiplo de `4 KB` (4096 bytes) y típicamente una potencia de 2: `128 KB`, `512 KB` o `1024 KB` (`1 MB`).
  3. El tamaño máximo por petición estándar de `upload.getFile` es `1024 KB` (1 MB). sgmount usa siempre 1 MB (`config.ChunkSize`): un tamaño menor solo multiplicaría peticiones y `FLOOD_WAIT`.

### 3.3. Expiración de `FileReference`
> [!IMPORTANT]
> Telegram invalida periódicamente los `FileReference` por motivos de seguridad (normalmente tras varias horas o días). Si `upload.getFile` devuelve el error RPC `FILE_REFERENCE_EXPIRED`, `refreshFileReference` (`internal/telegram/helpers.go`):
> - Solicita de nuevo el mensaje (`channels.getMessages`) con el `MessageID` almacenado en `model.FileItem`.
> - Extrae el nuevo `FileReference` del documento y actualiza el `FileItem`.
> - Reintenta la descarga del bloque.

### 3.4. Mitigación de `FLOOD_WAIT`
- Si la API responde con un error con el prefijo `FLOOD_WAIT_X`, la aplicación extrae `X` (segundos), registra un log de advertencia y espera antes de reintentar, **siempre con un tope** (paquete `internal/floodwait`):
  - **Lecturas FUSE** (`upload.getFile`): el cliente recuerda el `FLOOD_WAIT` activo en una `floodwait.Gate`. Mientras dura, no se lanzan peticiones: se espera si cabe en `READ_FLOOD_WAIT_MAX_SECONDS` (contado desde el inicio de la lectura) o se falla en el acto con `floodwait.ErrExceeded`, que FUSE traduce a `EIO`. Nunca `ENOENT`: `Readdir`, `Lookup` y `Getattr` no dependen de Telegram.
  - **Precarga y bots ayudantes:** nunca esperan (`floodwait.WithoutWait`). Si una precarga lideraba la descarga compartida de un chunk, la lectura en primer plano que la esperaba la reintenta con su propio tope.
  - **Sincronización** (`retryFloodWait`): espera acumulada máxima `SYNC_FLOOD_WAIT_MAX_SECONDS` y 10 intentos por petición; si se superan, el ciclo falla y el siguiente se reanuda desde el checkpoint. Los fallos internos de Telegram (código 500 o -503) se repiten hasta 5 veces, en un minuto como mucho (`serverErrorBackoff`). Un ciclo que falla por otra causa se repite a los 5 minutos como mucho (`failedCycleRetry`); si falla por un `FLOOD_WAIT`, tras el intervalo normal o la espera que pida Telegram, lo que sea mayor (`nextCycleDelay`).
- **Búsqueda de ficheros** (`Client.SearchFiles`): una sola búsqueda (`messages.search`) por extensión, en páginas de 100. Telegram no devuelve más de unos 10.000 resultados por búsqueda, así que un rango con 9.000 o más se divide en dos por fechas (`searchRangeSplitCount`), tantas veces como haga falta. El total llega con la primera página: no hay petición de recuento aparte. La búsqueda de un rango termina con una página incompleta si ya ha llegado el total exacto; si no, con una página vacía, porque parar antes quitaría ficheros del montaje. Los rangos completos se guardan en `search_progress.json` para reanudar.
- **Sincronización por cambios** (`librarySync`, `cmd/sgmount/sync.go`): cada ciclo pide `updates.getChannelDifference` desde `SyncPoint.Point` (el `pts` del canal) y aplica el resultado al índice. `fullSyncReason` decide cuándo toca una búsqueda completa: sin punto, otra configuración (`Config.LibraryKey`), `resync` o cada `fullSyncInterval` (12 h). También se hace si los cambios fallan, salvo por `FLOOD_WAIT`; si siguen fallando, no se repite hasta pasadas 10 veces su duración (`fallbackSearchFactor`), y los cambios se intentan en cada ciclo.
  - Telegram puede contestar con constructores de un layer anterior al de gotd. `layerInvoker` (`internal/telegram/layer.go`) convierte los conocidos y, ante otro, repite la consulta con `initConnection`.
  - El `pts` se pide **antes** de la búsqueda completa y al terminarla se aplican los cambios desde él; pedirlo después perdería lo ocurrido mientras tanto.
  - El punto se guarda en `metadata.json` con la lista a la que corresponde: por separado podrían desajustarse y faltarían ficheros.
  - `publish` es común a los dos caminos, para que den el mismo resultado (`TestChangesMatchFullSync`). Un documento reenviado se ve una vez, en su mensaje más reciente; los demás se guardan en `unpublished_files` y ocupan su lugar si se borra.
  - Solo se guardan los temas con ficheros visibles; los que falten se piden con `messages.getForumTopicsByID`.
- **Servidores de ficheros** (`internal/telegram/fileservers.go`): el Userbot y los bots piden los chunks con `Client.FileDC` de gotd, que conecta a las direcciones `media_only` del centro de datos del fichero (`FileItem.DCID`) o a las normales si la cuenta no tiene ninguna. Motivo: Telegram limita `upload.getFile` por las normales a unos pocos MB/s por cuenta, con `FLOOD_WAIT`. Esos servidores cierran conexiones con carga sostenida y gotd solo reenvía por sí mismo lo que el servidor no llegó a confirmar, así que un chunk sin respuesta se vuelve a pedir hasta 4 veces (`maxConnResends`). Si aun así falla, no se puede conectar o se agota `chunkRequestTimeout`, se usa la conexión principal durante 1 minuto, el doble con cada fallo seguido hasta 1 hora (`fileServers.fail`). `TELEGRAM_MEDIA_SERVERS=false` lo desactiva. El resto de llamadas va siempre por la conexión principal.
- **Límite de descargas:** `stream.Limiter` acota las descargas de chunks de todo el proceso a `MAX_CONCURRENT_DOWNLOADS`. Las lecturas esperan hueco; la precarga no espera, deja libre la cuarta parte de los huecos (`readReserve`, al menos uno), reparte el resto entre los ficheros que precargan (`prefetchWorkers`) y solo se lanza con lectura secuencial (patrón `stream.Access` por `FileHandle`, ventana creciente hasta `PREFETCH_CHUNKS`). Si falla un chunk de la precarga no se lanzan más, pero los que están en curso terminan, porque una lectura puede estar esperándolos. Hay como mucho un prefetcher por fichero y `MAX_CONCURRENT_DOWNLOADS` en total. Una lectura que lleva 10 s o más se registra en WARN mientras sigue en curso (`Lectura atascada`, con el chunk que espera) y al terminar, también si se cancela (`slowReadThreshold`), para diagnosticar atascos sin DEBUG. Cada `upload.getFile` tiene un tiempo máximo de 30 s (`chunkRequestTimeout`, aviso a los 10 s): sin él, una petición sin respuesta bloquearía para siempre el turno de un bot y la lectura, sin dejar rastro. Si se agota, un bot se pausa `config.BotHelperErrorPause` (15 s, fijo) y el chunk lo descarga otro bot con copia o el Userbot sin reenvío urgente; con el Userbot se reintenta como un `-503`.
- **Niveles de log** (`internal/logging`): `slog.Debug` (`DEBUG_LOGS`) es para operaciones con coste o poco frecuentes, a una línea por operación: cada petición MTProto terminada (con `duration` y, en `upload.getFile`, `quien` la hizo), aperturas, listados y fallos. Todo lo que se repite en cada lectura, `Lookup`, consulta a la caché o mensaje va con `logging.Verbose` (`VERBOSE_LOGS`, que incluye DEBUG): una reproducción genera cientos de esas líneas por segundo y taparían lo demás.

---

## 4. Particularidades del Sistema de Archivos FUSE (`go-fuse`)

### 4.1. Por qué `go-fuse` (Hanwen) en Go puro
- `github.com/hanwen/go-fuse/v2` se comunica directamente con `/dev/fuse` a través de llamadas al sistema del kernel de Linux, lo que permite compilar con **`CGO_ENABLED=0`** generando un binario 100% estático sin depender de `libfuse.so` en el runtime de compilación.

### 4.2. Atributos y Permisos
- Carpetas y archivos usan los modos de `DIR_MODE`/`FILE_MODE` (ver 4.3.1). No se implementan métodos de escritura (`Write`, `Create`, `Unlink`) porque Telegram es una fuente de solo lectura.
- `AllowOther: true` en `fuse.MountOptions` es **obligatorio**. Si no se activa, el usuario del contenedor de Plex recibirá errores de `Permission Denied` (EACCES) aunque el archivo tenga permisos `0444`.
- En Linux, para que `AllowOther` funcione, `/etc/fuse.conf` debe contener la directiva `user_allow_other`. Esto está configurado en el `Dockerfile`.

### 4.3. Nombres de Carpetas y Ficheros
- Los títulos de tema (`ForumTopic.Title`) y los nombres de fichero (`DocumentAttributeFilename.FileName`) los elige quien sube el contenido: **nunca se publican tal cual**. Un solo título con `/` haría fallar con `EIO` el listado completo de la raíz, y `.`, `..`, NUL o más de 255 bytes dejarían entradas inaccesibles.
- `MetadataStore` guarda los originales (en memoria y en `metadata.json`; las exclusiones por nombre de `EXCLUDE_TOPIC_NAMES` y los logs siguen usando el título original) y, tras cada cambio, reconstruye un **índice de nombres visibles** (`rebuildNamesLocked`) con `internal/fsname`. `Readdir` y `Lookup` solo usan ese índice (`TopicEntries`, `TopicFileEntries`, `RootFileEntries`, `GetTopicByName`, `GetFileByNameInTopic`, `LookupRootFile`), así que siempre ven el mismo nombre. **No se debe usar `Topic.Title` ni `FileItem.FileName` como nombre de entrada FUSE.**
- Saneado (`fsname.Sanitize`): `/`, NUL, caracteres de control, controles bidireccionales (U+202A–U+202E, U+2066–U+2069, U+200E/F, U+061C) y bytes UTF-8 inválidos pasan a `_`; se recortan los espacios de los extremos; un resultado vacío, `.` o `..` pasa a `topic_<ID>` o `file_<DocumentID>`; se limita a 255 bytes sin cortar UTF-8, conservando la extensión en los ficheros.
- Desduplicado (`fsname.Assign`): en cada grupo de nombres iguales tras sanear conserva el nombre la entrada más antigua (menor ID de tema, o menor ID de mensaje en ficheros) y el resto recibe un sufijo con su ID estable: `Título (ID de tema)` y `nombre (ID de mensaje).ext` (si aun así choca, se añade un contador). En la raíz del modo `movies` los ficheros no pueden tomar el nombre de una carpeta de tema. El resultado depende solo del contenido del índice, no del orden de llegada: los nombres son estables entre sincronizaciones y reinicios, y un duplicado nuevo no renombra el que ya estaba en Plex.
- No hay *path traversal* hacia el host: estos nombres nunca se usan para construir rutas locales.

### 4.3.1. Permisos del montaje
- `Mount` añade `default_permissions`: el kernel aplica propietario y modos. Sin ella (go-fuse no la pone) los modos serían decorativos y `allow_other` dejaría leer a cualquiera.
- Modos configurables `FILE_MODE`/`DIR_MODE` (octal, 1–0777; `config.parseMode` da error si no son válidos). Por defecto 0440/0550; si `PUID` y `PGID` son 0 y no se definen, 0444/0555 con aviso.
- `RootNode.Getattr` pone como propietario de la raíz el UID del proceso (no `PUID`): go-fuse abre `.go-fuse-epoll-hack` en la raíz al montar (`WaitMount`) y con `default_permissions` fallaría con `permission denied` si `PUID` ≠ usuario del proceso. El grupo sigue siendo `PGID`.

### 4.4. Desmontaje en Caso de Cierre Abrupto
- Si el proceso muere sin desmontar, el montaje queda en el host como `Transport endpoint is not connected`. **Docker no arranca un contenedor cuyo bind mount apunta a una ruta así** (`lstat …: transport endpoint is not connected`), así que el código del contenedor no llega a ejecutarse: hay que evitar que quede colgado.
- **Supervisor (`cmd/sgmount/supervisor.go`):** como PID 1, sgmount se relanza a sí mismo como hijo (`SGMOUNT_WORKER=1`), reenvía SIGTERM/SIGINT/SIGHUP y, si el hijo termina dejando `MOUNT_PATH` montado (pánico, OOM, `kill -9` del hijo), lo desmonta con `fusermount3 -u -z` antes de salir. No lee la configuración ni los secretos.
- **Parada con ficheros abiertos:** `server.Unmount()` falla con `EBUSY` si Plex tiene algo abierto; `fusefs.Unmount` recurre entonces al desmontaje perezoso (`-z`), que con `rshared` se propaga al host.
- **Al arrancar:** `fusefs.RecoverStale` desmonta un `MOUNT_PATH` colgado. Solo sirve si el bind mount es de una carpeta padre (Docker no comprueba la ruta colgada).
- **No cubierto:** `kill -9` al PID 1 (`docker kill`, agotar el tiempo de parada) deja el montaje colgado y Docker no arranca. Recuperación manual en el host:
  ```bash
  sudo fusermount3 -uz /mnt/media/telegram || sudo umount -l /mnt/media/telegram
  ```
- **HEALTHCHECK:** `sgmount healthcheck` comprueba que `MOUNT_PATH` es un montaje `fuse.sgmount` y que responde a `stat`.
- Índice de la raíz sin índice plano: `LookupRootFile` y `RootFileEntries` usan un índice perezoso (`rootFallback`) que se invalida en `rebuildNamesLocked`; benchmarks en `internal/cache/lookup_bench_test.go`.

---

## 5. El Escáner de Plex y Estrategia de Caché

### 5.1. Qué hace Plex (`ffprobe`)
Cuando Plex indexa un archivo:
1. Lee los **primeros 2 a 5 MB**: Aquí se encuentra el encabezado EBML de Matroska (.mkv), la pista de vídeo, pistas de audio (AC3, DTS, TrueHD) y subtítulos.
2. Hace un `seek` directo a los **últimos 1 a 2 MB**: En los contenedores MKV bien formados, la tabla de índices (*Cues*) suele residir al final del archivo para permitir el salto rápido en la línea de tiempo.
3. Si la caché responde rápidamente a estas dos peticiones sin descargar todo el cuerpo del archivo, el escaneo de una película de 10 GB tarda menos de 1 segundo.

### 5.2. Jerarquía de Caché
- **Nivel 1: Metadatos (`MetadataStore`)**
  - Mantiene en RAM la lista de temas y archivos para que llamadas como `ls`, `stat` y `readdir` tengan latencia cero y no consulten a Telegram.
  - **Filtrado dinámico de temas vacíos:** `SyncState`, `GetTopics` y `GetTopicByName` omiten estrictamente cualquier tema que no contenga al menos un archivo compatible con el filtro de extensiones (`INCLUDE_EXTENSIONS`). Si un tema se queda sin archivos en un ciclo de polling posterior, se poda de inmediato del árbol en memoria y FUSE deja de listarlo (`ENOENT`).
  - **Zips partidos** (`Config.SplitArchivesEnabled`: `.001` y alguna extensión no numérica en `INCLUDE_EXTENSIONS`): tras cada sincronización completa, `indexArchives` (`cmd/sgmount/archives.go`) analiza con `splitzip.Analyze` los conjuntos sin análisis guardado, en bloques de 64 KB, y `MetadataStore` los guarda en `split_archives` por los Document ID de sus partes. `publishedFilesLocked` sustituye al construir el índice de nombres las partes por `FileItem` virtuales (ID negativo, `Extents` con los tramos de cada parte), que `FileNode` lee con `stream.ExtentReader`. Los `FileItem` virtuales nunca se guardan ni se pasan al cliente de Telegram: las descargas y la caché usan siempre los de las partes. Un zip que no sirve se guarda con `reason` para no repetir el análisis; un fallo de descarga no se guarda y se reintenta en el siguiente ciclo.
  - En modo `movies` los resultados parciales de una búsqueda se añaden a lo ya publicado (`MergeFlatFiles`/`MergeState`), y solo la búsqueda completa retira lo que ya no existe.
  - Se vuelca atómicamente a `metadata.json` en `CACHE_DIR` para que los reinicios del contenedor sean instantáneos (*warm start*), preservando únicamente temas con contenido.
- **Nivel 2: Chunks (`MemoryChunkCache`)**
  - Estructura LRU basada en un mapa concurrente y una lista doblemente enlazada (`container/list`).
  - Límite de memoria controlado por `CACHE_SIZE_MB`.
  - La sincronización mediante `sync.Mutex` y deduplicación por canal (*single-flight*) evita que dos lecturas simultáneas de Plex del mismo chunk provoquen dos descargas duplicadas en paralelo.

---

## 6. Configuración de Docker y Propagación de Volúmenes

Para compartir un sistema de archivos FUSE entre múltiples contenedores Docker en Linux:

1. **Privilegios en el contenedor `sgmount`:**
   ```yaml
   cap_add:
     - SYS_ADMIN
   devices:
     - /dev/fuse:/dev/fuse
   security_opt:
     - apparmor:unconfined
   ```
2. **Propagación `rshared` en `sgmount`:**
   El volumen montado por FUSE debe propagarse hacia el host del sistema. Esto se define con:
   ```yaml
   volumes:
     # carpeta padre exclusiva; el montaje aparece en media/ (MOUNT_PATH por defecto: /mnt/host/media)
     - /mnt/media/sgmount:/mnt/host:rshared
   ```
3. **Propagación `rslave` en `plex`:**
   El contenedor consumidor (Plex) debe recibir los montajes y desmontajes del host:
   ```yaml
   volumes:
     - /mnt/media/sgmount/media:/data/telegram:ro,rslave   # solo lectura
   ```

### 6.1. Versión de Go y vulnerabilidades
- El binario es estático e **incluye la biblioteca estándar del toolchain que lo compila**: un parche de Go atrasado deja vulnerabilidades alcanzables aunque las dependencias estén al día.
- La versión exacta se fija en dos sitios que **deben coincidir**: la directiva `toolchain` de `go.mod` (que usan la CI con `setup-go` y los builds locales con `GOTOOLCHAIN=auto`) y la imagen `golang:<versión>-alpine` del `Dockerfile`. La directiva `go` marca la versión mínima del lenguaje.
- `make vuln` ejecuta `govulncheck` (versión fijada en el `Makefile`) con el mismo toolchain que elige `go.mod`; la CI lo ejecuta tras los tests y falla si hay vulnerabilidades alcanzables. Cuando falle por la biblioteca estándar, sube el parche de Go en `go.mod` y en el `Dockerfile` a la vez; si es por un módulo, actualízalo con `go get`.
- `make lint` (`go vet`, `staticcheck`, `gosec`) y `make secrets` (`gitleaks` sobre todo el historial; la CI hace checkout con `fetch-depth: 0`) también se ejecutan en la CI, con versiones fijadas en el `Makefile`. Un falso positivo de `gosec` se marca en la línea con `// #nosec Gxxx -- motivo`; uno de `gitleaks` se añade a `.gitleaks.toml`. Ver `SECURITY.md`.
- **Build reproducible:** el `Dockerfile` nunca ejecuta `go mod tidy`; descarga y verifica exactamente `go.mod`/`go.sum` (`go mod download && go mod verify`) y compila con `-mod=readonly -trimpath`. Si cambias dependencias, ejecuta `go mod tidy` en local y commitea el resultado: la CI (`make tidy-check`, con `go mod tidy -diff`) falla si `go.mod`/`go.sum` no están ordenados. El `.dockerignore` excluye `.env`, `secrets/` y los ficheros de sesión para que nunca entren en el contexto de build.
- **Cadena de suministro fijada:** las acciones de GitHub se referencian por SHA de commit completo con la versión en comentario (`uses: actions/checkout@<sha> # v5.1.0`) y las imágenes base del `Dockerfile` por digest del índice multi-arch (`alpine:3.23@sha256:...`). No sustituyas un SHA/digest por una etiqueta móvil: las actualizaciones llegan por Dependabot (`.github/dependabot.yml`, ecosistemas `gomod`, `docker` y `github-actions`), que actualiza SHA, digest y comentario a la vez.
- **Caché del build Docker:** el `Dockerfile` usa *cache mounts* de BuildKit (`RUN --mount=type=cache`) para `/go/pkg/mod` y `/root/.cache/go-build`; requiere BuildKit (por defecto en Docker ≥ 23 y en `docker buildx`). No forman parte de la imagen ni cambian los binarios. En la CI, el job `publish` conserva esa caché entre ejecuciones con `actions/cache` + `reproducible-containers/buildkit-cache-dance` (clave `docker-go-<hash de go.sum y Dockerfile>`, **sin `restore-keys`**: restaurar la caché de otro `go.sum` la haría crecer en cada actualización de dependencias hasta agotar el disco del runner) y la de capas con `type=gha`. `publish` libera disco al empezar (borra SDKs preinstalados que no usa) y borra la copia restaurada de la caché tras inyectarla: la extracción final duplica la caché varias veces en disco. Solo `publish` (push a `main`/`develop`/`feature/*`) escribe esas cachés, y GitHub las aísla por rama, por lo que los PR no pueden envenenar la de `develop`/`main`.
- **Publicación y releases:** `publish` solo corre en push a `develop`, `feature/*` y tags `vX.Y.Z`; `main` no publica. Un tag solo publica si lo sube el dueño del repo (`github.actor == github.repository_owner`), tiene formato `vX.Y.Z` exacto y su commit está en `main` (paso *Check release tag*, vía API compare). Las releases generan `X.Y.Z`, `X.Y`, `X` (no en `0.x`) y `latest`. Las imágenes llevan procedencia `mode=max` y SBOM (generador `buildkit-syft-scanner` fijado por digest) y se firman con cosign keyless (`id-token: write` solo en `publish`). No relajes estas condiciones: protegen la publicación aunque el repositorio no tenga reglas de tags.
- **Contenedor sin root:** la imagen corre como `USER 99:100` (build args `SGMOUNT_UID`/`SGMOUNT_GID`) y monta con `fusermount3` setuid (go-fuse sin `DirectMount`); `SYS_ADMIN` es la única capacidad del contenedor. No se usan `no-new-privileges` (impide montar porque anula el setuid) ni montar como root y bajar privilegios (el proceso no puede desmontar al parar y deja el montaje colgado). fusermount3 exige escritura en el punto de montaje (bind `rw`, nunca `ro`) y que el UID exista en `/etc/passwd`. Al arrancar, `internal/runtimeenv` comprueba escritura en `MOUNT_PATH` y `CACHE_DIR` (error con el `chown` exacto) y fija `GOMEMLIMIT` al 80 % del límite de memoria del cgroup si no está definido.
- Dependabot (`.github/dependabot.yml`) propone cada semana, contra `develop`, un PR agrupado por ecosistema: módulos Go, imágenes Docker y GitHub Actions.

---

## 7. Roadmap de Mejoras y Extensiones Futuras

Para expandir las capacidades de `sgmount`, aquí están las áreas de evolución diseñadas para encajar limpiamente en la arquitectura:

1. **Soporte de Eventos en Tiempo Real (MTProto Updates):**
   - Actualmente se utiliza *Cold Start* + *Polling*.
   - Se puede registrar un despachador de eventos `telegram.UpdateHandler` en `internal/telegram/client.go` para capturar `tg.UpdateNewChannelMessage` y añadir archivos al vuelo sin esperar al siguiente ciclo de polling.
2. **Caché Tier 2 en Disco Persistente:**
   - Para instalaciones con discos NVMe o SSD rápidos, extender `cache.MemoryChunkCache` con un almacenamiento en disco (`CACHE_DIR/chunks/file_id_part.bin`) que conserve los primeros y últimos chunks de forma permanente.
3. **Múltiples Chats o Canales:**
   - Ampliar `TELEGRAM_CHAT_ID` para aceptar una lista de IDs separados por comas, creando una carpeta de nivel superior para cada chat antes de los temas.
