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

### Tabla de Variables de Entorno

| Variable | Por Defecto | Descripción |
| :--- | :--- | :--- |
| `MOUNT_PATH` | `/mnt/telegram` | Ruta interna donde se monta el sistema de archivos FUSE. |
| `CACHE_DIR` | `/cache` | Ruta para guardar `metadata.json`, el progreso temporal de sincronización (`search_progress.json`) y caché temporal. |
| `CACHE_SIZE_MB` | `1024` | Tamaño máximo en MB de la caché de chunks en memoria. |
| `CONTENT_TYPE` | `shows` | `shows` organiza los archivos en carpetas por tema. `movies` deja las películas sueltas en la raíz y agrupa las partes identificadas por `ptX` o `partX` antes de la extensión en una carpeta con el nombre de su tema. |
| `PUID` | `0` | UID que FUSE muestra como propietario de archivos y carpetas (en Unraid suele ser `99`). |
| `PGID` | `0` | GID que FUSE muestra como grupo de archivos y carpetas (en Unraid suele ser `100`). |
| `DEBUG_LOGS` | `false` | Con `true`, muestra trazas detalladas de llamadas MTProto, lecturas FUSE y transferencia de chunks. |
| `TELEGRAM_API_ID` | *(Requerido)* | ID de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_API_HASH` | *(Requerido)* | Hash de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_STRING_SESSION_FILE` | *(Recomendada)* | Ruta, dentro del contenedor, a un fichero con la sesión de usuario (p. ej. `/run/secrets/telegram_session`). Hace falta esta o `TELEGRAM_STRING_SESSION`; si están las dos, gana el fichero y se registra un aviso. |
| `TELEGRAM_STRING_SESSION` | *Alternativa* | Sesión de usuario en una variable de entorno. Funciona, pero es visible con `docker inspect` y se registra un aviso recomendando el fichero. |
| `TELEGRAM_BOT_TOKENS_FILE` | *Opcional* | Ruta a un fichero con los tokens de bots ayudantes, separados por comas o uno por línea. Tiene precedencia sobre `TELEGRAM_BOT_TOKENS`. |
| `TELEGRAM_BOT_TOKENS` | *Opcional* | Tokens de bots ayudantes separados por comas (alternativa menos segura al fichero). El Userbot les envía copias privadas para repartir descargas de chunks. |
| `BOT_HELPER_IDLE_TIMEOUT_MINUTES` | `15` | Minutos sin solicitudes de chunks antes de eliminar las copias de los chats privados con ayudantes. |
| `TELEGRAM_CHAT_ID` | *(Requerido)* | ID del supergrupo / foro de Telegram (ej: `-1001234567890`). |
| `EXCLUDE_TOPIC_IDS` | *Vacío* | IDs numéricos de temas a excluir separados por comas (ej: `1,2`). |
| `EXCLUDE_TOPIC_NAMES` | *Vacío* | Nombres de temas a excluir (ej: `General,Normas,Spam`). |
| `INCLUDE_EXTENSIONS` | `.mkv` | Extensiones permitidas separadas por comas (ej: `.mkv,.mp4`). |
| `POLL_INTERVAL_MINUTES` | `30` | Minutos entre comprobaciones periódicas de nuevos archivos. |
| `CHUNK_SIZE_KB` | `1024` | Tamaño de bloque MTProto (1024 KB = 1 MB). |
| `PREFETCH_CHUNKS` | `8` | Chunks contiguos a precargar en lecturas secuenciales. |
| `READ_FLOOD_WAIT_MAX_SECONDS` | `60` | Segundos que una lectura puede esperar si Telegram limita las descargas (`FLOOD_WAIT`). Si Telegram pide esperar más, la lectura falla con un error de E/S en lugar de dejar el montaje colgado. Con `0` falla en el acto. La precarga nunca espera. |
| `SYNC_FLOOD_WAIT_MAX_SECONDS` | `900` | Segundos que la sincronización puede esperar por `FLOOD_WAIT` en cada petición. Si se superan, la sincronización se interrumpe y el siguiente ciclo continúa donde se quedó. |

---

## Despliegue con Docker Compose (Plex + sgmount)

El archivo `docker-compose.yml` incluido configura tanto `sgmount` como `Plex Media Server`:

```yaml
version: '3.8'

services:
  sgmount:
    build: .
    container_name: sgmount
    restart: unless-stopped
    env_file: .env          # solo configuración no secreta
    environment:
      - TELEGRAM_STRING_SESSION_FILE=/run/secrets/telegram_session
      # - TELEGRAM_BOT_TOKENS_FILE=/run/secrets/telegram_bot_tokens
    secrets:
      - telegram_session
      # - telegram_bot_tokens
    cap_add:
      - SYS_ADMIN
    devices:
      - /dev/fuse:/dev/fuse
    security_opt:
      - apparmor:unconfined
    volumes:
      # Propagación bidireccional rshared obligatoria para FUSE
      - type: bind
        source: /mnt/media/telegram
        target: /mnt/telegram
        bind:
          propagation: rshared
      - ./cache:/cache

  plex:
    image: lscr.io/linuxserver/plex:latest
    container_name: plex
    restart: unless-stopped
    network_mode: host
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Europe/Madrid
      - VERSION=docker
    volumes:
      - ./plex/config:/config
      # Recibe el montaje FUSE del host con propagación rslave
      - type: bind
        source: /mnt/media/telegram
        target: /media/telegram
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

1. **Crear el directorio en el host:**
   ```bash
   sudo mkdir -p /mnt/media/telegram
   sudo chown -R 1000:1000 /mnt/media/telegram
   ```
2. **Guardar la sesión como secret** en `./secrets/telegram_session` con permisos `0600` (ver [Generación de la sesión](#generación-de-la-sesión-de-usuario); si ya la tienes en el `.env`, sigue [Migrar desde la variable de entorno](#migrar-desde-la-variable-de-entorno)).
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

La plantilla usa `rapejim/sgmount:latest` desde Docker Hub (la última release; ver [Versiones e imágenes publicadas](#versiones-e-imágenes-publicadas) para fijar una versión o un digest), habilita FUSE (`/dev/fuse`, `SYS_ADMIN` y `apparmor:unconfined`) y enlaza el Host Path elegido a `/mnt/telegram` con propagación `rshared`. El Host Path inicial es `/mnt/user/telegram`; puedes cambiarlo al instalar. La caché persistente se guarda inicialmente en `/mnt/user/appdata/sgmount/cache`.

Los campos `PUID` y `PGID` determinan el propietario y grupo que FUSE reporta para los archivos y carpetas montados. La plantilla propone `99` (`nobody`) y `100` (`users`), valores habituales en Unraid; cámbialos si tus aplicaciones usan otros IDs. El proceso permanece como root dentro del contenedor para poder crear el montaje FUSE.

Rellena `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` y `TELEGRAM_CHAT_ID` antes de iniciar el contenedor. Para la sesión de usuario, la plantilla monta en solo lectura la carpeta de secretos (`/mnt/user/appdata/sgmount/secrets` → `/secrets`): guarda en ella la sesión en un fichero `telegram_session` con permisos `0600` y pon `/secrets/telegram_session` en *Telegram user session file* (`TELEGRAM_STRING_SESSION_FILE`), dejando vacío *Telegram user session*. Pegar la sesión directamente en *Telegram user session* sigue funcionando, pero es menos seguro (ver [Seguridad de la sesión](#seguridad-de-la-sesión)). Los tokens de bots pueden ir igual en `/secrets/telegram_bot_tokens` con *Helper bot tokens file*. Los bots ayudantes son opcionales. El montaje FUSE aparecerá en la ruta de host indicada y puede compartirse con otros contenedores que monten esa misma ruta con propagación de entrada adecuada.

---

## Generación de la sesión de usuario

La sesión de usuario es obligatoria para indexar el supergrupo. Si la cuenta tiene Telegram Premium también permite acceder a archivos de hasta 4 GB.

`auth` **guarda la sesión en un fichero con permisos `0600`** y no la muestra por pantalla. El destino es, por orden: la opción `-o <ruta>`, la variable `TELEGRAM_STRING_SESSION_FILE` o `./telegram_session`. No sobrescribe un fichero existente salvo con `-force`.

1. Configura `TELEGRAM_API_ID` y `TELEGRAM_API_HASH` (en el entorno, o te los pedirá).
2. Ejecuta el generador interactivo:
   ```bash
   mkdir -p secrets
   go run ./cmd/auth -o secrets/telegram_session   # o: make auth (guarda en ./telegram_session)

   # Con docker (la carpeta de secretos montada en /secrets):
   docker run -it --rm --env-file .env -v "$(pwd)/secrets:/secrets" \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session

   # En Unraid, desde la consola del servidor:
   docker run -it --rm -e TELEGRAM_API_ID=... -e TELEGRAM_API_HASH=... \
     -v /mnt/user/appdata/sgmount/secrets:/secrets \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session
   ```
3. Introduce tu número de teléfono con prefijo internacional (`+34...`), el código recibido y tu contraseña 2FA (si la tienes activa).
4. Apunta `TELEGRAM_STRING_SESSION_FILE` a ese fichero (ruta dentro del contenedor de sgmount).

Si necesitas ver la cadena (por ejemplo, para pegarla en otro sistema), usa `-print`. Solo funciona en una terminal interactiva (con `docker run -it`): si la salida va a un fichero, un pipe o los logs de un contenedor, `auth` se niega antes de iniciar sesión.

---

## Seguridad de la sesión

La sesión de usuario **equivale a tener la cuenta de Telegram abierta**: quien la obtenga puede leer y enviar mensajes, unirse a chats o cambiar ajustes como si fuera tú, sin código ni 2FA. Los tokens de bots dan control total de cada bot.

- **Usa una cuenta de Telegram dedicada** para sgmount, que solo esté en el supergrupo que se monta. Si la sesión se filtra, el daño queda limitado a esa cuenta. Si usas tu cuenta personal, una fuga expone todos tus chats.
- **Guárdala en un fichero, no en una variable de entorno.** Las variables son visibles con `docker inspect`, en `/proc/<pid>/environ` y en las pantallas de configuración del contenedor. Usa `TELEGRAM_STRING_SESSION_FILE` (y `TELEGRAM_BOT_TOKENS_FILE`) con un fichero `0600` propiedad de root, montado en solo lectura (secrets de Docker Compose o la carpeta de secretos de Unraid). sgmount quita los secretos de su entorno al arrancar para que no los hereden procesos hijos, pero no puede borrarlos de `docker inspect`: eso solo lo evita el fichero.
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

El workflow [`ci.yml`](.github/workflows/ci.yml) ejecuta en cada push y pull request la comprobación de módulos, el build, los tests y `govulncheck`. Si pasan, publica imágenes multi-arquitectura (`linux/amd64` y `linux/arm64`) en **Docker Hub** y **GitHub Container Registry (ghcr.io)** y envía una notificación a Telegram. Ninguna imagen se publica sin que la CI haya pasado.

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

