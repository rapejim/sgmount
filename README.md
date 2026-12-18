# sgmount: Montaje FUSE de Telegram para Plex Media Server

`sgmount` es una aplicación contenerizada en Docker escrita en **Go** que monta un sistema de archivos virtual **FUSE** reflejando la estructura de temas (*forum topics*) de un supergrupo de Telegram.

Cada tema del chat se proyecta como una carpeta en el sistema de archivos, y dentro se exponen los archivos multimedia (`*.mkv`, `.mp4`, etc.) subidos a ese tema. Los archivos se transmiten **bajo demanda por bloques (chunks)** directamente desde los servidores de Telegram mediante el protocolo MTProto, permitiendo que aplicaciones como **Plex Media Server**, **Jellyfin** o **VLC** puedan reproducir contenido y hacer avance rápido (*seeking*) sin necesidad de descargar el archivo completo previamente.

---

## Características Principales

- 📁 **Estructura automática en árbol:** Cada tema del foro de Telegram que contenga archivos multimedia compatibles se expone como una carpeta. Si un tema no contiene archivos compatibles con el filtro de extensiones, no se creará la carpeta (y si ya estaba creada, se eliminará automáticamente si se queda vacía).
- ⚡ **Streaming por Chunks MTProto:** Soporte para lecturas aleatorias (*seeking* / `io.ReaderAt`) optimizado para reproductores multimedia.
- 🚀 **Buffer LRU & Caché de Metadatos:** Almacenamiento local de cabeceras de vídeo y metadatos para acelerar los análisis de `ffprobe` del escáner de Plex y evitar peticiones repetitivas a Telegram.
- 🛡️ **Prevención de `FLOOD_WAIT`:** Polling periódico espaciado y limitador de velocidad (*throttling*) entre consultas.
- 👥 **Userbot con bots ayudantes:** El Userbot es obligatorio para indexar temas, mensajes y metadatos. Los bots opcionales reciben una copia privada de los ficheros bajo demanda y descargan chunks en paralelo; si no hay ayudantes disponibles, el Userbot descarga como hasta ahora. Los chats privados de ayudantes se mantienen archivados y sgmount borra las pruebas de inicio y las copias que quedan inactivas o cuya preparación se cancela; antes de borrar, comprueba que cada mensaje es suyo (saliente, del chat del bot y con su etiqueta), de modo que nunca toca otros chats privados de la cuenta.
- 🚫 **Filtros de Exclusión flexibles:** Excluye temas por ID o por Nombre mediante expresiones separadas por comas.
- 🐳 **Contenerizado para ARM64 y AMD64:** Diseñado para funcionar en Raspberry Pi, servidores ARM, NAS (Synology, QNAP, Unraid) y servidores Linux x86_64.
- 🔄 **Compartición FUSE entre Contenedores:** Preparado con propagación de volumen `rshared` / `rslave` para Plex.

---

## Requisitos Previos

1. **Credenciales de Telegram API:**
   - Accede a [my.telegram.org](https://my.telegram.org) con tu número de teléfono.
   - Ve a **API Development Tools** y crea una aplicación para obtener tu `api_id` y `api_hash`.
2. **Sesión de usuario y bots ayudantes:**
   - Genera la sesión de usuario con `make auth` (o mediante el contenedor con `docker run`, ver [Generación de la sesión](#generación-de-la-sesión-de-usuario)). Es obligatoria para el índice y los metadatos, y **da control total de la cuenta**: lee antes [Seguridad de la sesión](#seguridad-de-la-sesión).
   - Opcionalmente, crea bots con `@BotFather` y configura sus tokens en un fichero (`TELEGRAM_BOT_TOKENS_FILE`) o separados por comas en `TELEGRAM_BOT_TOKENS`. No hace falta añadirlos al supergrupo; el Userbot comprobará que puede abrir un chat privado con cada uno. Si un bot no está disponible, se omite y se continúa con los demás.
3. **ID del Supergrupo:**
   - El ID numérico del foro/supergrupo donde están los temas (normalmente con formato `-100XXXXXXXXXX`).

---

## Configuración (.env)

Copia el archivo de ejemplo y ajusta tus credenciales:

```bash
cp .env.example .env
nano .env
```

### Variables de entorno

Con las variables básicas basta para la mayoría de instalaciones: el resto tiene valores por defecto pensados para funcionar sin tocarlos.

#### Básicas

| Variable | Por defecto | Descripción |
| :--- | :--- | :--- |
| `TELEGRAM_API_ID` | *(Requerida)* | ID de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_API_HASH` | *(Requerida)* | Hash de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_STRING_SESSION_FILE` | *(Recomendada)* | Ruta, dentro del contenedor, a un fichero con la sesión de usuario (p. ej. `/run/secrets/telegram_session`). Es la forma recomendada; la alternativa en variable (`TELEGRAM_STRING_SESSION`) está en las avanzadas. Si están las dos, gana el fichero y se registra un aviso. |
| `TELEGRAM_CHAT_ID` | *(Requerida)* | ID del supergrupo / foro de Telegram (ej: `-1001234567890`). |
| `TELEGRAM_BOT_TOKENS_FILE` | *Opcional* | Ruta a un fichero con los tokens de bots ayudantes, separados por comas o uno por línea. Tiene precedencia sobre `TELEGRAM_BOT_TOKENS` (avanzadas). Los bots reparten las descargas: el Userbot descarga el principio de cada fichero y, si se sigue leyendo (una reproducción), se lo reenvía a un bot y añade más bots según la demanda. |
| `CONTENT_TYPE` | `shows` | `shows` organiza los archivos en carpetas por tema. `movies` deja las películas sueltas en la raíz y agrupa las partes identificadas por `ptX` o `partX` antes de la extensión en una carpeta con el nombre de su tema. |
| `PUID` | `0` | Propietario de archivos y carpetas del montaje: **el usuario con el que corre Plex** (en Unraid suele ser `99`). Ver [Quién puede leer el montaje](#quién-puede-leer-el-montaje). |
| `PGID` | `0` | Grupo de archivos y carpetas del montaje: el grupo de Plex (en Unraid suele ser `100`). |
| `CACHE_SIZE_MB` | `1024` | Tamaño máximo en MB de la caché de chunks en memoria (64–65536). Más caché sirve los saltos cortos sin pedir nada a Telegram; si la subes, sube también el límite de memoria del contenedor (unas 1,5 veces la caché). |
| `EXCLUDE_TOPIC_IDS` | *Vacío* | IDs numéricos de temas a excluir separados por comas (ej: `1,2`). |
| `EXCLUDE_TOPIC_NAMES` | *Vacío* | Nombres de temas a excluir (ej: `General,Normas,Spam`). |
| `INCLUDE_EXTENSIONS` | `.mkv` | Extensiones permitidas separadas por comas (ej: `.mkv,.mp4`). |
| `POLL_INTERVAL_MINUTES` | `30` | Minutos entre comprobaciones periódicas de nuevos archivos (1–1440). |

#### Avanzadas

Solo hace falta tocarlas para adaptar sgmount a un entorno concreto (rutas, permisos, potencia o memoria del servidor).

| Variable | Por defecto | Descripción |
| :--- | :--- | :--- |
| `TELEGRAM_STRING_SESSION` | *Vacío* | Alternativa menos segura a `TELEGRAM_STRING_SESSION_FILE`: la sesión de usuario en una variable de entorno, visible con `docker inspect`. Funciona, pero se registra un aviso recomendando el fichero. |
| `TELEGRAM_BOT_TOKENS` | *Vacío* | Alternativa menos segura a `TELEGRAM_BOT_TOKENS_FILE`: tokens de bots ayudantes separados por comas. |
| `MOUNT_PATH` | `/mnt/host/media` | Ruta, dentro del contenedor, donde se monta el sistema FUSE. Por defecto es la subcarpeta `media` de la carpeta padre que se enlaza en `/mnt/host` (ver [Montaje colgado](#montaje-colgado-transport-endpoint-is-not-connected)). Si no está definida y el contenedor aún enlaza `/mnt/telegram` (instalaciones anteriores a v0.13), se monta ahí con un aviso. |
| `CACHE_DIR` | `/cache` | Ruta para guardar `metadata.json` y el progreso temporal de sincronización (`search_progress.json`). |
| `FILE_MODE` | `0440` | Permisos (octal) de los archivos del montaje. Con `PUID` y `PGID` a `0` el valor por defecto es `0444`. |
| `DIR_MODE` | `0550` | Permisos (octal) de las carpetas del montaje. Con `PUID` y `PGID` a `0` el valor por defecto es `0555`. |
| `PREFETCH_CHUNKS` | `16` | Máximo de chunks (de 1 MB) contiguos a precargar (0–64). Solo se precarga cuando un descriptor lleva al menos 2 chunks leídos seguidos, y la ventana crece con la racha hasta este valor: las lecturas aleatorias (como las de ffprobe al escanear) no precargan. |
| `MAX_CONCURRENT_DOWNLOADS` | `8` | Máximo de descargas de chunks simultáneas de todo el proceso (1–64). La precarga deja libre la cuarta parte de los huecos (al menos uno) para las lecturas y reparte el resto entre los ficheros que precargan a la vez; con `1` no hay precarga. Cada bot ayudante descarga un chunk a la vez, así que subirlo ayuda sobre todo si añades bots (unas dos veces el número de cuentas). |
| `READ_FLOOD_WAIT_MAX_SECONDS` | `60` | Segundos que una lectura puede esperar si Telegram limita las descargas (`FLOOD_WAIT`). Si Telegram pide esperar más, la lectura falla con un error de E/S en lugar de dejar el montaje colgado. Con `0` falla en el acto (0–3600). La precarga nunca espera. |
| `SYNC_FLOOD_WAIT_MAX_SECONDS` | `900` | Segundos que la sincronización puede esperar por `FLOOD_WAIT` en cada petición. Si se superan, la sincronización se interrumpe y el siguiente ciclo continúa donde se quedó (0–86400). |
| `DEBUG_LOGS` | `false` | Con `true`, muestra trazas detalladas de llamadas MTProto, lecturas FUSE y transferencia de chunks. Sin activarlo, las lecturas que tardan 10 s o más ya se registran en WARN (`Lectura atascada` y `Lectura lenta`), y cada 15 minutos con actividad se registra un `Resumen de descargas de Telegram`. |

Los chunks son siempre de 1 MB (el máximo que admite Telegram por petición) y el reparto entre bots ayudantes usa valores fijos probados con varias reproducciones a la vez. Las variables `CHUNK_SIZE_KB`, `BOT_HELPER_MIN_CHUNKS`, `BOT_HELPER_SCALE_INTERVAL_SECONDS`, `BOT_HELPER_ERROR_PAUSE_SECONDS`, `BOT_HELPER_IDLE_TIMEOUT_MINUTES` y `DISABLE_SUBFOLDERS_FOR_TOPICS` ya no se usan: si siguen definidas, sgmount lo avisa al arrancar y puedes quitarlas.

Si una variable tiene un valor inválido o fuera de rango, sgmount usa el valor por defecto y lo indica con un aviso (`Aviso de configuración`) al arrancar.

---

## Despliegue con Docker Compose (Plex + sgmount)

El archivo `docker-compose.yml` incluido configura tanto `sgmount` como `Plex Media Server`:

```yaml
services:
  sgmount:
    build:
      context: .
      args:                 # usuario sin privilegios del proceso (SGM-007)
        SGMOUNT_UID: "99"
        SGMOUNT_GID: "100"
    container_name: sgmount
    restart: unless-stopped
    env_file: .env          # solo configuración no secreta
    environment:
      - TELEGRAM_STRING_SESSION_FILE=/run/secrets/telegram_session
      # - TELEGRAM_BOT_TOKENS_FILE=/run/secrets/telegram_bot_tokens
    secrets:
      - telegram_session
      # - telegram_bot_tokens
    cap_drop:
      - ALL
    cap_add:
      - SYS_ADMIN
    devices:
      - /dev/fuse:/dev/fuse
    security_opt:
      - apparmor:unconfined
    read_only: true
    tmpfs:
      - /tmp
    pids_limit: 512
    mem_limit: 1536m        # por encima de CACHE_SIZE_MB (caché en RAM)
    volumes:
      # Carpeta padre exclusiva, con propagación rshared obligatoria para
      # FUSE. El montaje aparece en /mnt/media/sgmount/media.
      - type: bind
        source: /mnt/media/sgmount
        target: /mnt/host
        bind:
          propagation: rshared
      - ./cache:/cache

  plex:
    image: lscr.io/linuxserver/plex:1.43.6.11212-fa660d0cd-ls338   # versión fijada
    container_name: plex
    restart: unless-stopped
    ports:
      - "32400:32400/tcp"   # red bridge; network_mode: host si necesitas GDM/DLNA
    environment:
      - PUID=99    # los mismos que sgmount (.env)
      - PGID=100
      - TZ=Europe/Madrid
      - VERSION=docker
    volumes:
      - ./plex/config:/config
      # Recibe el montaje FUSE del host con propagación rslave, en solo lectura
      - type: bind
        source: /mnt/media/sgmount/media
        target: /media/telegram
        read_only: true
        bind:
          propagation: rslave
    depends_on:
      - sgmount

secrets:
  telegram_session:
    file: ./secrets/telegram_session
  # telegram_bot_tokens:
  #   file: ./secrets/telegram_bot_tokens
```

### Pasos para iniciar:

1. **Crear los directorios en el host**, propiedad del usuario del contenedor (`SGMOUNT_UID:SGMOUNT_GID`, por defecto `99:100`; el host no necesita tener ese usuario):
   ```bash
   sudo mkdir -p /mnt/media/sgmount/media ./cache ./secrets
   sudo chown -R 99:100 /mnt/media/sgmount ./cache ./secrets
   ```
2. **Guardar la sesión como secret** en `./secrets/telegram_session` con permisos `0600` y propiedad `99:100` (ver [Generación de la sesión](#generación-de-la-sesión-de-usuario); si ya la tienes en el `.env`, sigue [Migrar desde la variable de entorno](#migrar-desde-la-variable-de-entorno)).
3. **Iniciar los contenedores:**
   ```bash
   docker compose up -d
   ```
4. **Comprobar los logs:**
   ```bash
   docker compose logs -f sgmount
   ```

## Despliegue independiente en Unraid

La plantilla de Community Applications está en [`unraid/sgmount.xml`](unraid/sgmount.xml). Para instalarla, añade la URL sin procesar de ese archivo como repositorio de plantillas en Community Applications y busca `sgmount`:

```text
https://raw.githubusercontent.com/rapejim/sgmount/main/unraid/sgmount.xml
```

La plantilla usa `rapejim/sgmount:latest` desde Docker Hub (la última release; ver [Versiones e imágenes publicadas](#versiones-e-imágenes-publicadas) para fijar una versión o un digest), habilita FUSE (`/dev/fuse`, `SYS_ADMIN` y `apparmor:unconfined`) y enlaza la carpeta padre elegida (*Mount parent folder*) a `/mnt/host` en lectura/escritura con propagación `rshared`. El montaje aparece en su subcarpeta `media`: con el valor inicial, `/mnt/user/sgmount/media`. Esa carpeta padre debe ser exclusiva de sgmount (no uses `/mnt/user` directamente). En el contenedor de Plex, enlaza `/mnt/user/sgmount/media` con *Access Mode* **Read Only - Slave**. La caché persistente se guarda inicialmente en `/mnt/user/appdata/sgmount/cache`.

Los campos `PUID` y `PGID` determinan el propietario y grupo que FUSE reporta para los archivos y carpetas montados. La plantilla propone `99` (`nobody`) y `100` (`users`), valores habituales en Unraid; cámbialos si tus aplicaciones usan otros IDs. El proceso **no** corre como root: usa el usuario sin privilegios `99:100` de la imagen (ver [Seguridad del contenedor](#seguridad-del-contenedor)), así que la carpeta padre del montaje, la de caché y la de secretos del host deben pertenecer a `99:100`.

Rellena `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` y `TELEGRAM_CHAT_ID` antes de iniciar el contenedor. Para la sesión de usuario, la plantilla monta en solo lectura la carpeta de secretos (`/mnt/user/appdata/sgmount/secrets` → `/secrets`): guarda en ella la sesión en un fichero `telegram_session` con permisos `0600` y pon `/secrets/telegram_session` en *Telegram user session file* (`TELEGRAM_STRING_SESSION_FILE`), dejando vacío *Telegram user session*. Pegar la sesión directamente en *Telegram user session* sigue funcionando, pero es menos seguro (ver [Seguridad de la sesión](#seguridad-de-la-sesión)). Los tokens de bots pueden ir igual en `/secrets/telegram_bot_tokens` con *Helper bot tokens file*. Los bots ayudantes son opcionales. El montaje FUSE aparecerá en la subcarpeta `media` de la carpeta padre y puede compartirse con otros contenedores que monten esa ruta con propagación de entrada (`slave`).

---

## Generación de la sesión de usuario

La sesión de usuario es obligatoria para indexar el supergrupo. Si la cuenta tiene Telegram Premium también permite acceder a archivos de hasta 4 GB.

`auth` **guarda la sesión en un fichero con permisos `0600`** y no la muestra por pantalla. El destino es, por orden: la opción `-o <ruta>`, la variable `TELEGRAM_STRING_SESSION_FILE` o `./telegram_session`. No sobrescribe un fichero existente salvo con `-force`.

1. Configura `TELEGRAM_API_ID` y `TELEGRAM_API_HASH` (en el entorno, o te los pedirá).
2. Ejecuta el generador interactivo:
   ```bash
   mkdir -p secrets
   go run ./cmd/auth -o secrets/telegram_session   # o: make auth (guarda en ./telegram_session)

   # Con docker (la carpeta de secretos montada en /secrets). La imagen corre
   # como 99:100, así que la carpeta debe ser suya: sudo chown 99:100 secrets
   docker run -it --rm --env-file .env -v "$(pwd)/secrets:/secrets" \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session

   # En Unraid, desde la consola del servidor (carpeta propiedad de 99:100):
   docker run -it --rm -e TELEGRAM_API_ID=... -e TELEGRAM_API_HASH=... \
     -v /mnt/user/appdata/sgmount/secrets:/secrets \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session
   ```
3. Introduce tu número de teléfono con prefijo internacional (`+34...`), el código recibido y tu contraseña 2FA (si la tienes activa).
4. Apunta `TELEGRAM_STRING_SESSION_FILE` a ese fichero (ruta dentro del contenedor de sgmount).

Si necesitas ver la cadena (por ejemplo, para pegarla en otro sistema), usa `-print`. Solo funciona en una terminal interactiva (con `docker run -it`): si la salida va a un fichero, un pipe o los logs de un contenedor, `auth` se niega antes de iniciar sesión.

---

## Quién puede leer el montaje

El montaje usa `allow_other` para que Plex, en otro contenedor, pueda leerlo, y `default_permissions` para que el kernel aplique propietario y permisos (SGM-008). Por defecto:

- Archivos `0440` y carpetas `0550`, con propietario `PUID` y grupo `PGID`: **solo los leen ese usuario y los miembros de ese grupo**. Cualquier otro usuario del host recibe `Permission denied`.
- La carpeta raíz del montaje tiene como propietario al usuario del proceso de sgmount (`99` por defecto) y como grupo `PGID`; ese usuario puede listar los nombres de la raíz, pero no entrar en las carpetas ni abrir archivos.
- **Plex debe correr con `PUID` como usuario o con `PGID` como grupo.** Por ejemplo, con la imagen de linuxserver, usa en sgmount los mismos `PUID`/`PGID` que en Plex.
- Si `PUID` y `PGID` valen `0` (sin configurar), el montaje sigue siendo legible por todos (`0444`/`0555`), como en versiones anteriores, y sgmount avisa al arrancar.
- `root` del host siempre puede leerlo.

Si necesitas otro reparto, ajusta `FILE_MODE` y `DIR_MODE` (por ejemplo `0444` y `0555` para que lo lea cualquiera, como antes).

## Seguridad del contenedor

sgmount necesita montar un sistema FUSE y compartirlo con el host, lo que exige `/dev/fuse`, la capacidad `SYS_ADMIN` y desactivar AppArmor para el contenedor. Para reducir lo que podría hacer un atacante que comprometiera el proceso (SGM-007):

- **El proceso no es root ni tiene capacidades.** Corre como el usuario `99:100` de la imagen (configurable al compilar con `SGMOUNT_UID`/`SGMOUNT_GID`). El montaje lo hace `fusermount3`, un programa setuid del paquete `fuse3` que solo sabe montar y desmontar FUSE; es el único que aprovecha `SYS_ADMIN`.
- **`cap_drop: ALL` + `cap_add: SYS_ADMIN`**: ninguna otra capacidad.
- **Sistema de ficheros de solo lectura** (`read_only`, con `/tmp` en memoria): sgmount solo escribe en `/cache`.
- **Límites** de procesos (`pids_limit: 512`) y de memoria (`mem_limit: 1536m`). La caché de chunks vive en RAM (`CACHE_SIZE_MB`): si la subes, sube también el límite. sgmount fija `GOMEMLIMIT` al 80 % del límite del contenedor (salvo que definas `GOMEMLIMIT`), para que Go libere memoria antes de que el kernel lo mate por falta de memoria.

**Lo que no se puede endurecer más, y por qué:**

- **`no-new-privileges`**: anula el setuid de `fusermount3`, así que un proceso no root no podría montar. Montar como root y bajar de privilegios después sí funcionaría con esa opción, pero entonces el proceso no puede desmontar al parar y deja el montaje colgado en el host ("Transport endpoint is not connected"). Se prefiere el proceso sin privilegios.
- **AppArmor**: el perfil por defecto de Docker prohíbe `mount`. Un perfil propio que solo permitiera FUSE habría que instalarlo en cada host, y Unraid no usa AppArmor; por eso se mantiene `apparmor:unconfined`.
- **Riesgo residual de `SYS_ADMIN`**: sigue en el conjunto de capacidades del contenedor (lo necesita `fusermount3`). Un atacante que además lograra escalar a root dentro del contenedor tendría una vía más amplia de escape. El proceso en sí no la tiene.

### Migrar una instalación existente (antes corría como root)

Las carpetas y ficheros que el contenedor usa en el host deben pertenecer a `99:100` (o al `SGMOUNT_UID:SGMOUNT_GID` que elijas). Antes de actualizar, con el contenedor parado:

```bash
# Unraid (rutas por defecto de la plantilla)
chown -R 99:100 /mnt/user/sgmount /mnt/user/appdata/sgmount
chmod 600 /mnt/user/appdata/sgmount/secrets/*

# Docker Compose (rutas de docker-compose.yml)
sudo chown -R 99:100 /mnt/media/sgmount ./cache ./secrets
chmod 600 ./secrets/*
```

En Unraid, además, edita el contenedor (las plantillas ya instaladas no se actualizan solas):

1. En la ruta del montaje, cambia *Access Mode* a **Read/Write - Shared**. Antes era *Read Only - Shared*, que como root funcionaba, pero `fusermount3` exige permiso de escritura en el punto de montaje y sin él no monta.
2. Sustituye *Extra Parameters* por el de la plantilla actual:

```text
--cap-drop ALL --cap-add SYS_ADMIN --device /dev/fuse:/dev/fuse --security-opt apparmor:unconfined --read-only --tmpfs /tmp --pids-limit 512 --memory 1536m
```

Si falta algún permiso, sgmount no arranca y el log indica la carpeta o el fichero y la orden `chown` exacta. `/dev/fuse` en el host debe tener permisos `crw-rw-rw-` (lo habitual).

### Montaje colgado ("Transport endpoint is not connected")

Si sgmount termina sin desmontar, el montaje queda colgado en el host y **Docker no puede volver a arrancar el contenedor** (`lstat …: transport endpoint is not connected`). sgmount lo evita en los casos habituales:

- **Caída del proceso** (error interno, falta de memoria): el proceso principal del contenedor vigila al que hace el trabajo y desmonta antes de salir, así que el reinicio automático funciona.
- **Parada con Plex usando el montaje**: si el desmontaje normal falla porque hay ficheros abiertos, se hace un desmontaje perezoso.
- **HEALTHCHECK**: la imagen comprueba que el montaje existe y responde; Docker y Unraid muestran el contenedor como `unhealthy` si no.

- **Contenedor matado de golpe** (`docker kill`, o una parada que supera el tiempo de espera de Docker, 10 s por defecto): por eso se enlaza la **carpeta padre** del montaje en `/mnt/host` y se monta en su subcarpeta (`MOUNT_PATH=/mnt/host/media`, el valor por defecto). Docker no comprueba la ruta colgada al arrancar y sgmount la desmonta él mismo.

La carpeta padre debe ser exclusiva de sgmount (no uses `/mnt/user` en Unraid): el contenedor tiene acceso de escritura a todo su contenido.

Si enlazas directamente el punto de montaje (como en versiones anteriores, en `/mnt/telegram`), un `docker kill` lo deja colgado y hay que desmontarlo a mano en el host antes de arrancar de nuevo:

```bash
sudo fusermount3 -uz /mnt/media/telegram || sudo umount -l /mnt/media/telegram
```

### Migrar a la carpeta padre (desde v0.12 o anteriores)

Hasta v0.12, el punto de montaje por defecto era `/mnt/telegram` y se enlazaba directamente. Desde v0.13 es `/mnt/host/media` y se enlaza la carpeta padre. Si actualizas sin cambiar nada, sgmount detecta que `/mnt/telegram` sigue enlazada, monta ahí como antes y avisa al arrancar. Para migrar, con los contenedores parados:

1. Crea una carpeta padre exclusiva de sgmount, propiedad de `99:100` (p. ej. `/mnt/media/sgmount` o, en Unraid, `/mnt/user/sgmount`).
2. En sgmount, sustituye el enlace de `/mnt/telegram` por uno de esa carpeta a `/mnt/host` (`rshared`; en Unraid, *Read/Write - Shared*) y quita `MOUNT_PATH` si la tenías definida.
3. En Plex, apunta su enlace a la subcarpeta `media` de esa carpeta (p. ej. `/mnt/media/sgmount/media`), en solo lectura con propagación `rslave` (en Unraid, *Read Only - Slave*). La ruta dentro de Plex no cambia, así que la biblioteca sigue igual.
4. Quita del `.env` o de la plantilla las variables que ya no se usan (sgmount las lista al arrancar): `CHUNK_SIZE_KB`, `BOT_HELPER_MIN_CHUNKS`, `BOT_HELPER_SCALE_INTERVAL_SECONDS`, `BOT_HELPER_ERROR_PAUSE_SECONDS`, `BOT_HELPER_IDLE_TIMEOUT_MINUTES` y `DISABLE_SUBFOLDERS_FOR_TOPICS`.

## Seguridad de la sesión

La sesión de usuario **equivale a tener la cuenta de Telegram abierta**: quien la obtenga puede leer y enviar mensajes, unirse a chats o cambiar ajustes como si fuera tú, sin código ni 2FA. Los tokens de bots dan control total de cada bot.

- **Usa una cuenta de Telegram dedicada** para sgmount, que solo esté en el supergrupo que se monta. Si la sesión se filtra, el daño queda limitado a esa cuenta. Si usas tu cuenta personal, una fuga expone todos tus chats.
- **Guárdala en un fichero, no en una variable de entorno.** Las variables son visibles con `docker inspect`, en `/proc/<pid>/environ` y en las pantallas de configuración del contenedor. Usa `TELEGRAM_STRING_SESSION_FILE` (y `TELEGRAM_BOT_TOKENS_FILE`) con un fichero `0600` propiedad del usuario del contenedor (`99:100` por defecto), montado en solo lectura (secrets de Docker Compose o la carpeta de secretos de Unraid). sgmount quita los secretos de su entorno al arrancar para que no los hereden procesos hijos, pero no puede borrarlos de `docker inspect`: eso solo lo evita el fichero.
- **No la pegues en chats, issues ni capturas**, y no la incluyas en copias de seguridad sin cifrar. `/secrets/` y `telegram_session` están en `.gitignore`.
- **Los bots ayudantes no reciben la sesión** del Userbot: cada uno solo conoce su propio token.

### Revocar la sesión

Si sospechas que la sesión se ha filtrado (o dejas de usar sgmount):

1. En Telegram, en un dispositivo con la misma cuenta: **Ajustes → Dispositivos** (*Settings → Devices*). Localiza la sesión de sgmount (aparece con el nombre de tu aplicación de my.telegram.org) y pulsa **Cerrar sesión**. Con *Cerrar todas las demás sesiones* se revocan todas menos la actual.
2. Genera una nueva con `auth` (con `-force` para sustituir el fichero) y reinicia el contenedor.
3. Si se filtró también un token de bot, revócalo en `@BotFather` con `/revoke` y actualiza el fichero de tokens.

### Migrar desde la variable de entorno

La variable `TELEGRAM_STRING_SESSION` sigue funcionando, así que puedes migrar cuando quieras. **No hace falta regenerar la sesión**: basta con moverla a un fichero.

**Docker Compose:**
1. En el directorio del `docker-compose.yml`:
   ```bash
   mkdir -p secrets
   (umask 077; grep '^TELEGRAM_STRING_SESSION=' .env | cut -d= -f2- > secrets/telegram_session)
   chmod 600 secrets/telegram_session
   ```
   Con bots ayudantes, haz lo mismo con `TELEGRAM_BOT_TOKENS` en `secrets/telegram_bot_tokens` y descomenta sus líneas en el `docker-compose.yml`.
2. Elimina `TELEGRAM_STRING_SESSION` (y `TELEGRAM_BOT_TOKENS`) del `.env`. Si se te olvida, sgmount usará el fichero y avisará en los logs.
3. `docker compose up -d` y comprueba en `docker compose logs sgmount` que no aparece ningún *Aviso de configuración* sobre la sesión.

**Unraid:**
1. Actualiza la plantilla (o edita el contenedor) para que aparezcan *Secrets folder*, *Telegram user session file* y *Helper bot tokens file*.
2. Desde la consola del servidor, crea el fichero sin que la sesión quede en el historial de la shell:
   ```bash
   mkdir -p /mnt/user/appdata/sgmount/secrets
   (umask 077; cat > /mnt/user/appdata/sgmount/secrets/telegram_session)
   # pega la sesión, pulsa Intro y después Ctrl+D
   chmod 600 /mnt/user/appdata/sgmount/secrets/telegram_session
   ```
3. En el contenedor: *Telegram user session file* = `/secrets/telegram_session` y **vacía** *Telegram user session*. Aplica y revisa los logs.

Si la sesión ha estado alguna vez en logs, capturas o copias de seguridad sin cifrar, revócala y genera una nueva (ver arriba).

---

## Configuración en Plex Media Server

Una vez los contenedores estén corriendo:
1. Accede al panel web de Plex (`http://IP-DE-TU-SERVIDOR:32400/web`).
2. Añade una nueva biblioteca de tipo **Películas** o **Series de TV**.
3. Selecciona la carpeta de contenido: `/media/telegram`.
4. Observarás que cada tema del chat de Telegram aparece como una subcarpeta con sus archivos `.mkv`.
5. **Recomendaciones para reducir el tráfico con Telegram:** cada fichero que Plex analiza se descarga en parte desde Telegram, y un tráfico alto provoca límites de peticiones (`FLOOD_WAIT`). Conviene desactivar o limitar las tareas de Plex que más leen:
   - En *Ajustes → Biblioteca*: desactiva *"Actualizar mi biblioteca periódicamente"* o usa un intervalo largo, y desactiva *"Generar miniaturas de vista previa de vídeo"* y la generación de miniaturas de capítulos.
   - En *Ajustes → Biblioteca* y en las *Tareas programadas*: desactiva la detección de intros y de créditos y el análisis profundo de medios.

### Plex analiza contenido no confiable

Plex procesa con `ffprobe` (y al reproducir, con su transcodificador) los ficheros que suben los miembros del grupo de Telegram: es entrada no confiable. Un fichero malicioso podría aprovechar un fallo de esas herramientas. Para reducir el riesgo:

- Restringe quién puede subir ficheros al grupo (solo administradores o miembros de confianza).
- Mantén Plex actualizado, pero con una versión fijada que actualices a propósito (el `docker-compose.yml` de ejemplo no usa `latest`).
- Monta la biblioteca en Plex en solo lectura y, si no necesitas el descubrimiento en la red local, usa red `bridge` con solo el puerto 32400 publicado, como en el ejemplo.

### Nombres de carpetas y ficheros

Los títulos de los temas y los nombres de los ficheros se publican **saneados** para que un nombre extraño subido al grupo no rompa el listado de Plex:

- `/`, caracteres de control e invisibles se sustituyen por `_` (p. ej. el tema `Serie/Temporada 1` aparece como `Serie_Temporada 1`). Los nombres de más de 255 bytes se recortan conservando la extensión, y los que quedan vacíos o son `.` o `..` aparecen como `topic_<ID>` o `file_<ID>`.
- Si dos temas tienen el mismo título, o dos ficheros el mismo nombre en una carpeta, el más antiguo conserva el nombre y los demás llevan su ID entre paréntesis: `Duplicado (1234)`, `Pelicula (5678).mkv`. Estos nombres no cambian entre sincronizaciones.

### Qué ve Plex cuando Telegram limita las descargas (`FLOOD_WAIT`)

- **Los ficheros nunca desaparecen.** El listado de carpetas y los atributos (nombre, tamaño, fecha) se sirven desde la caché de metadatos de `sgmount`, sin consultar a Telegram. Un `FLOOD_WAIT` no hace que Plex retire elementos de la biblioteca.
- **Las lecturas esperan como mucho `READ_FLOOD_WAIT_MAX_SECONDS`** (60 s por defecto). Si Telegram pide esperar más, la lectura falla con un error de E/S (`EIO`), y en los logs de `sgmount` aparece el aviso *"Lectura FUSE fallida por FLOOD_WAIT de Telegram"*. Mientras dura el límite, las lecturas nuevas fallan en el acto en lugar de acumularse bloqueadas.
- **Efecto en Plex:** un elemento escaneado durante el límite puede quedar sin analizar (sin duración, códecs ni miniaturas), o una reproducción puede mostrar un error puntual. Se corrige cuando el límite expira: en el elemento, usa *"Analizar"* (o vuelve a escanear la biblioteca).

---

## Integración Continua y Publicación Automática (GitHub Actions)

El workflow [`ci.yml`](.github/workflows/ci.yml) ejecuta en cada push y pull request la comprobación de módulos, el build, los tests, `govulncheck`, el análisis estático (`go vet`, `staticcheck`, `gosec`) y la búsqueda de secretos en el historial (`gitleaks`). Si pasan, publica imágenes multi-arquitectura (`linux/amd64` y `linux/arm64`) en **Docker Hub** y **GitHub Container Registry (ghcr.io)** y envía una notificación a Telegram. Ninguna imagen se publica sin que la CI haya pasado.

Los controles de seguridad y cómo informar de una vulnerabilidad están en [`SECURITY.md`](SECURITY.md).

### Versiones e imágenes publicadas

| Origen | Etiquetas de imagen |
|---|---|
| Tag de release `vX.Y.Z` | `X.Y.Z`, `X.Y`, `X` (no en `0.x`) y `latest` |
| Push a `develop` | `develop` |
| Push a `feature/*` | nombre de la rama normalizado (p. ej. `feature-nueva-cosa`) |

`main` solo recibe código estable y no publica por sí misma: `latest` cambia únicamente al crear una release. Las versiones siguen [SemVer](https://semver.org/lang/es/): *patch* (`0.9.1`) para correcciones y *minor* (`0.10.0`) para cambios sustanciales.

Para producción se recomienda fijar una versión, o mejor un digest, en lugar de `latest`:

```yaml
image: rapejim/sgmount:0.9.0
# o, inmutable:
image: rapejim/sgmount@sha256:<digest>
```

En Unraid, edita el campo *Repository* del contenedor (p. ej. `rapejim/sgmount:0.9.0`). El digest de una versión se obtiene con `docker buildx imagetools inspect rapejim/sgmount:0.9.0`.

**Crear una release:** con el código ya en `main`, crea y sube el tag (`git tag v0.9.0 <commit de main> && git push origin v0.9.0`). Por seguridad, la publicación solo se hace si el tag tiene el formato `vX.Y.Z` exacto, lo ha subido el dueño del repositorio y apunta a un commit que está en `main`; si no, la CI se ejecuta pero no publica.

### Verificar la imagen (firma, procedencia y SBOM)

Cada imagen publicada va firmada con [cosign](https://docs.sigstore.dev/) en modo *keyless*: la firma la emite el propio workflow de GitHub mediante OIDC y queda registrada en el registro público de transparencia de Sigstore, así que una imagen subida con credenciales robadas de Docker Hub no pasaría la verificación. Para comprobarla:

```bash
cosign verify rapejim/sgmount:0.9.0 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/rapejim/sgmount/\.github/workflows/ci\.yml@refs/(tags/v[0-9]+\.[0-9]+\.[0-9]+|heads/develop|heads/feature/.+)$'
```

Para aceptar solo releases, usa `@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$` como final de la expresión.

Las imágenes llevan además atestaciones de **procedencia** (commit, workflow, `Dockerfile` e imágenes base con las que se construyó) y **SBOM** (lista de paquetes de Alpine y módulos de Go que contiene), consultables con:

```bash
docker buildx imagetools inspect rapejim/sgmount:0.9.0 --format '{{ json .Provenance }}'
docker buildx imagetools inspect rapejim/sgmount:0.9.0 --format '{{ json .SBOM }}'
```

### Secretos a configurar en el repositorio de GitHub:
- `DOCKER_USERNAME`: Usuario de Docker Hub.
- `DOCKER_PASSWORD`: Token de acceso de Docker Hub (PAT).
- `TELEGRAM_TO`: ID de chat o usuario para recibir el informe de compilación.
- `TELEGRAM_TOKEN`: Bot token de Telegram para enviar la notificación.

