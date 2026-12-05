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
   - Genera `TELEGRAM_STRING_SESSION` ejecutando `make auth` (o mediante el contenedor con `docker run`). Es obligatoria para el índice y los metadatos.
   - Opcionalmente, crea bots con `@BotFather` y configura sus tokens separados por comas en `TELEGRAM_BOT_TOKENS`. No hace falta añadirlos al supergrupo; el Userbot comprobará que puede abrir un chat privado con cada uno. Si un bot no está disponible, se omite y se continúa con los demás.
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
| `TELEGRAM_STRING_SESSION` | *(Requerida)* | Sesión de usuario para indexar temas, historial y metadatos. |
| `TELEGRAM_BOT_TOKENS` | *Opcional* | Tokens de bots ayudantes separados por comas. El Userbot les envía copias privadas para repartir descargas de chunks. |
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
    env_file: .env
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
```

### Pasos para iniciar:

1. **Crear el directorio en el host:**
   ```bash
   sudo mkdir -p /mnt/media/telegram
   sudo chown -R 1000:1000 /mnt/media/telegram
   ```
2. **Iniciar los contenedores:**
   ```bash
   docker compose up -d
   ```
3. **Comprobar los logs:**
   ```bash
   docker compose logs -f sgmount
   ```

## Despliegue independiente en Unraid

La plantilla de Community Applications está en [`unraid/sgmount.xml`](unraid/sgmount.xml). Para instalarla, añade la URL sin procesar de ese archivo como repositorio de plantillas en Community Applications y busca `sgmount`:

```text
https://raw.githubusercontent.com/rapejim/sgmount/main/unraid/sgmount.xml
```

La plantilla usa `rapejim/sgmount:latest` desde Docker Hub, habilita FUSE (`/dev/fuse`, `SYS_ADMIN` y `apparmor:unconfined`) y enlaza el Host Path elegido a `/mnt/telegram` con propagación `rshared`. El Host Path inicial es `/mnt/user/telegram`; puedes cambiarlo al instalar. La caché persistente se guarda inicialmente en `/mnt/user/appdata/sgmount/cache`.

Los campos `PUID` y `PGID` determinan el propietario y grupo que FUSE reporta para los archivos y carpetas montados. La plantilla propone `99` (`nobody`) y `100` (`users`), valores habituales en Unraid; cámbialos si tus aplicaciones usan otros IDs. El proceso permanece como root dentro del contenedor para poder crear el montaje FUSE.

Rellena `TELEGRAM_API_ID`, `TELEGRAM_API_HASH`, `TELEGRAM_STRING_SESSION` y `TELEGRAM_CHAT_ID` antes de iniciar el contenedor. Los bots ayudantes son opcionales. El montaje FUSE aparecerá en la ruta de host indicada y puede compartirse con otros contenedores que monten esa misma ruta con propagación de entrada adecuada.

---

## Generación de `TELEGRAM_STRING_SESSION` (Sesión de Usuario)

La sesión de usuario es obligatoria para indexar el supergrupo. Si la cuenta tiene Telegram Premium también permite acceder a archivos de hasta 4 GB:

1. Configura tus variables `TELEGRAM_API_ID` y `TELEGRAM_API_HASH` en el `.env`.
2. Ejecuta el generador interactivo:
   ```bash
   make auth
   # O si usas docker:
   # docker run -it --rm -v $(pwd)/.env:/app/.env --entrypoint /usr/local/bin/auth sgmount
   ```
3. Introduce tu número de teléfono con prefijo internacional (`+34...`), el código recibido y tu contraseña 2FA (si la tienes activa).
4. El programa imprimirá la cadena `TELEGRAM_STRING_SESSION=...`. Cópiala directamente en tu `.env`.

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

El proyecto incluye el workflow [docker-publish.yml](file:///.github/workflows/docker-publish.yml) que compila y publica automáticamente imágenes multi-arquitectura (`linux/amd64` y `linux/arm64`) en **Docker Hub** y **GitHub Container Registry (ghcr.io)** con cada push o tag de versión, enviando una notificación a Telegram al finalizar.

### Secretos a configurar en el repositorio de GitHub:
- `DOCKER_USERNAME`: Usuario de Docker Hub.
- `DOCKER_PASSWORD`: Token de acceso de Docker Hub (PAT).
- `TELEGRAM_TO`: ID de chat o usuario para recibir el informe de compilación.
- `TELEGRAM_TOKEN`: Bot token de Telegram para enviar la notificación.

