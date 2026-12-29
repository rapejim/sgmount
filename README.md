# sgmount: Montaje FUSE de supergrupos de Telegram

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/banner-dark.svg">
  <img src="assets/banner-light.svg" alt="sgmount: tu supergrupo de Telegram, montado como carpetas y archivos" width="100%">
</picture>

`sgmount` es una aplicación contenerizada en Docker escrita en **Go** que monta un sistema de archivos virtual **FUSE** reflejando la estructura de temas (*forum topics*) de un supergrupo de Telegram.

Cada tema del chat se proyecta como una carpeta en el sistema de archivos, y dentro se exponen los archivos multimedia (`*.mkv`, `.mp4`, etc.) subidos a ese tema. Los archivos se transmiten **bajo demanda por bloques (chunks)** directamente desde los servidores de Telegram mediante el protocolo MTProto, permitiendo que aplicaciones como **Plex Media Server**, **Jellyfin** o **VLC** puedan reproducir contenido y hacer avance rápido (*seeking*) sin necesidad de descargar el archivo completo previamente.

## Índice

**Puesta en marcha**

1. [Características principales](#características-principales)
2. [Requisitos previos](#requisitos-previos)
3. [Configuración (.env)](#configuración-env)
4. [Generación de la sesión de usuario](#generación-de-la-sesión-de-usuario)
5. [Despliegue con Docker Compose (ejemplo con Plex)](#despliegue-con-docker-compose-ejemplo-con-plex)
6. [Despliegue en Unraid](#despliegue-en-unraid)
7. [Configuración en Plex Media Server](#configuración-en-plex-media-server)

**Información ampliada**

- [Bots ayudantes](#bots-ayudantes)
- [Variables avanzadas](#variables-avanzadas)
- [Quién puede leer el montaje](#quién-puede-leer-el-montaje)
- [Seguridad de la sesión](#seguridad-de-la-sesión)
- [Seguridad del contenedor](#seguridad-del-contenedor)
- [sgmount y Plex en detalle](#sgmount-y-plex-en-detalle)
- [Usar sgmount sin Docker](#usar-sgmount-sin-docker)
- [Versiones e imágenes publicadas](#versiones-e-imágenes-publicadas)
- [Desarrollo](#desarrollo)
- [Licencia](#licencia)

---

## Características principales

- 📁 **Estructura automática en árbol:** cada tema del foro que contenga archivos multimedia compatibles se expone como una carpeta (o, con `CONTENT_TYPE=movies`, como películas sueltas). Los temas sin archivos compatibles no aparecen, y una carpeta que se queda vacía se elimina sola. Los nombres se [sanean](#nombres-de-carpetas-y-ficheros) para que Plex los lea sin problemas.
- ⚡ **Streaming por chunks MTProto:** lecturas aleatorias (*seeking*) optimizadas para reproductores multimedia, con precarga cuando se reproduce de forma secuencial.
- 🚀 **Caché de chunks y de metadatos:** los listados y atributos se sirven desde caché local, así que el escáner de Plex no genera peticiones repetidas a Telegram y los ficheros [no desaparecen](#qué-ve-plex-cuando-telegram-limita-las-descargas-flood_wait) aunque Telegram limite las descargas.
- 🛡️ **Prevención de `FLOOD_WAIT`:** sincronización que solo pide [los cambios](#cómo-se-actualiza-la-biblioteca), límite de descargas simultáneas y esperas acotadas para no dejar el montaje colgado.
- 👥 **Bots ayudantes opcionales:** reparten las descargas de las reproducciones entre varias cuentas para esquivar los límites de Telegram. Ver [Bots ayudantes](#bots-ayudantes).
- 📦 **Zips partidos sin extraer:** muestra los ficheros guardados sin comprimir en zips partidos (`.zip.001`, `.zip.002`...) como si fueran ficheros normales. Ver [Ficheros dentro de zips partidos](#ficheros-dentro-de-zips-partidos).
- 🚫 **Filtros de exclusión:** excluye temas por ID o por nombre.
- 🔒 **Endurecido:** proceso sin root ni capacidades, sistema de ficheros de solo lectura y secretos en ficheros. Ver [Seguridad del contenedor](#seguridad-del-contenedor).
- 🐳 **ARM64 y AMD64:** funciona en Raspberry Pi, NAS (Synology, QNAP, Unraid) y servidores Linux x86_64.
- 🔄 **Compartición FUSE entre contenedores:** propagación de volumen `rshared` / `rslave` para que Plex (u otro contenedor) vea el montaje.

---

## Requisitos previos

1. **Docker** en un host Linux con `/dev/fuse` (lo habitual en cualquier distribución, NAS o Unraid).
2. **Credenciales de Telegram API:**
   - Accede a [my.telegram.org](https://my.telegram.org) con tu número de teléfono.
   - Ve a **API Development Tools** y crea una aplicación para obtener tu `api_id` y `api_hash`.
3. **Una cuenta de Telegram para sgmount (el *Userbot*)**, miembro del supergrupo. Se recomienda una **cuenta dedicada**: su sesión da control total de la cuenta (ver [Seguridad de la sesión](#seguridad-de-la-sesión)). Con ella generarás la [sesión de usuario](#generación-de-la-sesión-de-usuario).
4. **El ID del supergrupo** (foro con temas), normalmente con formato `-100XXXXXXXXXX`.
5. *Opcional:* uno o varios **bots** creados con `@BotFather` para acelerar las reproducciones. No hace falta añadirlos al supergrupo. Ver [Bots ayudantes](#bots-ayudantes).

---

## Configuración (.env)

Copia el archivo de ejemplo y ajusta tus credenciales:

```bash
cp .env.example .env
nano .env
```

Con las variables de esta tabla basta para la mayoría de instalaciones. Las demás tienen valores por defecto pensados para funcionar sin tocarlos y están en [Variables avanzadas](#variables-avanzadas). **Define solo las que cambies:** si una variable está definida con su valor por defecto, sgmount avisa al arrancar (no hace falta definirla, o quizá querías poner otro valor). Si una tiene un valor inválido o fuera de rango, sgmount usa el valor por defecto y lo indica con un `Aviso de configuración`.

| Variable | Por defecto | Descripción |
| :--- | :--- | :--- |
| `TELEGRAM_API_ID` | *(Requerida)* | ID de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_API_HASH` | *(Requerida)* | Hash de aplicación obtenido en my.telegram.org. |
| `TELEGRAM_STRING_SESSION_FILE` | *(Requerida)* | Ruta, dentro del contenedor, al fichero con la sesión de usuario (p. ej. `/run/secrets/telegram_session`). Si tu plataforma no admite ficheros de secretos, ver [Usar la sesión en una variable de entorno](#usar-la-sesión-en-una-variable-de-entorno). |
| `TELEGRAM_CHAT_ID` | *(Requerida)* | ID del supergrupo / foro de Telegram (ej: `-1001234567890`). |
| `TELEGRAM_BOT_TOKENS_FILE` | *Opcional* | Ruta a un fichero con los tokens de [bots ayudantes](#bots-ayudantes), separados por comas o uno por línea. |
| `CONTENT_TYPE` | `shows` | `shows` organiza los archivos en carpetas por tema. `movies` deja las películas sueltas en la raíz y agrupa las partes identificadas por `ptX` o `partX` antes de la extensión en una carpeta con el nombre de su tema. |
| `PUID` | `0` | Propietario de archivos y carpetas del montaje: **el usuario con el que corre Plex** (en Unraid suele ser `99`). Ver [Quién puede leer el montaje](#quién-puede-leer-el-montaje). |
| `PGID` | `0` | Grupo de archivos y carpetas del montaje: el grupo de Plex (en Unraid suele ser `100`). |
| `CACHE_SIZE_MB` | `1024` | Tamaño máximo en MB de la caché de chunks en memoria (64–65536). Más caché sirve los saltos cortos sin pedir nada a Telegram; si la subes, sube también el límite de memoria del contenedor (unas 1,5 veces la caché). |
| `EXCLUDE_TOPIC_IDS` | *Vacío* | IDs numéricos de temas a excluir separados por comas (ej: `1,2`). |
| `EXCLUDE_TOPIC_NAMES` | *Vacío* | Nombres de temas a excluir (ej: `General,Normas,Spam`). |
| `INCLUDE_EXTENSIONS` | `.mkv` | Extensiones permitidas separadas por comas (ej: `.mkv,.mp4`). Para ver directamente los ficheros guardados en zips partidos, ver [Ficheros dentro de zips partidos](#ficheros-dentro-de-zips-partidos). |
| `POLL_INTERVAL_MINUTES` | `5` | Minutos entre comprobaciones de cambios en el grupo (1–1440). Ver [Cómo se actualiza la biblioteca](#cómo-se-actualiza-la-biblioteca). |

> Hay más variables (rutas, permisos, precarga, descargas simultáneas, esperas por `FLOOD_WAIT` y trazas de depuración) en [Variables avanzadas](#variables-avanzadas). No suele hacer falta tocarlas.

---

## Generación de la sesión de usuario

La sesión de usuario es obligatoria para indexar el supergrupo. Si la cuenta tiene Telegram Premium también permite acceder a archivos de hasta 4 GB.

`auth` **guarda la sesión en un fichero con permisos `0600`** y no la muestra por pantalla. El destino es, por orden: la opción `-o <ruta>`, la variable `TELEGRAM_STRING_SESSION_FILE` o `./telegram_session`. No sobrescribe un fichero existente salvo con `-force`.

1. Ten a mano `TELEGRAM_API_ID` y `TELEGRAM_API_HASH` (en el entorno o en el `.env`; si no, te los pedirá).
2. Ejecuta el generador interactivo con la imagen de sgmount. La imagen corre como `99:100`, así que la carpeta de secretos debe ser suya:
   ```bash
   mkdir -p secrets && sudo chown 99:100 secrets
   docker run -it --rm --env-file .env -v "$(pwd)/secrets:/secrets" \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session

   # En Unraid, desde la consola del servidor (carpeta propiedad de 99:100):
   docker run -it --rm -e TELEGRAM_API_ID=... -e TELEGRAM_API_HASH=... \
     -v /mnt/user/appdata/sgmount/secrets:/secrets \
     --entrypoint /usr/local/bin/auth rapejim/sgmount -o /secrets/telegram_session

   # Desde el código fuente, con Go instalado:
   go run ./cmd/auth -o secrets/telegram_session   # o: make auth (guarda en ./telegram_session)
   ```
3. Introduce tu número de teléfono con prefijo internacional (`+34...`), el código recibido y tu contraseña 2FA (si la tienes activa).
4. Apunta `TELEGRAM_STRING_SESSION_FILE` a ese fichero (ruta dentro del contenedor de sgmount). En el [ejemplo de Docker Compose](#despliegue-con-docker-compose-ejemplo-con-plex) ya está hecho.

Si necesitas ver la cadena (por ejemplo, para pegarla en otro sistema), usa `-print`. Solo funciona en una terminal interactiva (con `docker run -it`): si la salida va a un fichero, un pipe o los logs de un contenedor, `auth` se niega antes de iniciar sesión.

---

## Despliegue con Docker Compose (ejemplo con Plex)

Este es **un ejemplo** de `docker-compose.yml` con sgmount y la imagen oficial de Plex ([`plexinc/pms-docker`](https://github.com/plexinc/pms-docker)). Adapta las rutas y la zona horaria a tu instalación; si ya tienes Plex funcionando, basta con añadir el servicio `sgmount` y el volumen de la biblioteca a tu Plex. El [`docker-compose.yml`](docker-compose.yml) del repositorio es este mismo ejemplo, con comentarios.

```yaml
services:
  sgmount:
    image: rapejim/sgmount:latest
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
      - /mnt/media/sgmount:/mnt/host:rshared
      - ./cache:/cache

  plex:
    image: plexinc/pms-docker:latest
    container_name: plex
    restart: unless-stopped
    ports:
      - "32400:32400/tcp"   # red bridge; network_mode: host si necesitas GDM/DLNA
    environment:
      - TZ=Europe/Madrid
      - PLEX_UID=99         # los mismos que PUID/PGID de sgmount (.env)
      - PLEX_GID=100
      # - PLEX_CLAIM=claim-xxxx   # https://www.plex.tv/claim, solo en el primer arranque
      # - ADVERTISE_IP=http://IP-DE-TU-SERVIDOR:32400/
    hostname: plex
    volumes:
      - ./plex/config:/config
      - ./plex/transcode:/transcode
      # Recibe el montaje FUSE del host con propagación rslave, en solo lectura
      - /mnt/media/sgmount/media:/data/telegram:ro,rslave
    depends_on:
      - sgmount

secrets:
  telegram_session:
    file: ./secrets/telegram_session
  # telegram_bot_tokens:
  #   file: ./secrets/telegram_bot_tokens
```

### Pasos para iniciar

1. **Crear los directorios en el host**, propiedad del usuario del contenedor de sgmount (`99:100`; el host no necesita tener ese usuario):
   ```bash
   sudo mkdir -p /mnt/media/sgmount/media ./cache ./secrets
   sudo chown -R 99:100 /mnt/media/sgmount ./cache ./secrets
   ```
2. **Guardar la sesión como secret** en `./secrets/telegram_session` con permisos `0600` y propiedad `99:100` (ver [Generación de la sesión](#generación-de-la-sesión-de-usuario)).
3. *Opcional:* guardar los tokens de los bots en `./secrets/telegram_bot_tokens` (mismos permisos) y descomentar las líneas `telegram_bot_tokens` (ver [Bots ayudantes](#bots-ayudantes)).
4. **Iniciar los contenedores:**
   ```bash
   docker compose up -d
   ```
5. **Comprobar los logs:**
   ```bash
   docker compose logs -f sgmount
   ```

Si falta algún permiso, sgmount no arranca y el log indica la carpeta o el fichero y la orden `chown` exacta. La carpeta padre (`/mnt/media/sgmount`) debe ser exclusiva de sgmount: el porqué está en [Montaje colgado](#montaje-colgado-transport-endpoint-is-not-connected).

---

## Despliegue en Unraid

sgmount está en **Community Applications**. En la pestaña *Apps* de Unraid, busca `sgmount`, pulsa *Install* y rellena la plantilla. Ten preparadas antes las carpetas (paso 1) y la sesión (paso 3), porque el contenedor las necesita para arrancar.

1. **Carpetas:** la plantilla enlaza la carpeta padre elegida (*Mount parent folder*) a `/mnt/host` en lectura/escritura con propagación `rshared`, y el montaje aparece en su subcarpeta `media`: con el valor inicial, `/mnt/user/sgmount/media`. Esa carpeta padre debe ser exclusiva de sgmount (no uses `/mnt/user` directamente). Para que la subcarpeta tenga otro nombre, pon en *Mount path (inside the container)*, en la vista avanzada, una ruta como `/mnt/host/telegram`. La caché se guarda en `/mnt/user/appdata/sgmount/cache`. El proceso corre como `99:100`, así que la carpeta padre, la de caché y la de secretos deben pertenecer a `99:100`.
2. **Credenciales:** rellena `TELEGRAM_API_ID`, `TELEGRAM_API_HASH` y `TELEGRAM_CHAT_ID`.
3. **Sesión:** la plantilla monta en solo lectura la carpeta de secretos (`/mnt/user/appdata/sgmount/secrets` → `/secrets`). Guarda en ella la sesión en un fichero `telegram_session` con permisos `0600` (ver [Generación de la sesión](#generación-de-la-sesión-de-usuario)) y pon `/secrets/telegram_session` en *Telegram user session file*.
4. *Opcional:* guarda los tokens de los [bots ayudantes](#bots-ayudantes) en `/secrets/telegram_bot_tokens` y pon esa ruta en *Helper bot tokens file*.
5. **`PUID` y `PGID`:** propietario y grupo que FUSE reporta para los archivos montados. La plantilla propone `99` (`nobody`) y `100` (`users`), los habituales en Unraid; cámbialos si la aplicación que lee el montaje (Plex, Jellyfin...) usa otros.
6. **Plex, Jellyfin u otra aplicación:** en su contenedor, enlaza `/mnt/user/sgmount/media` con *Access Mode* **Read Only - Slave**.

La [plantilla](unraid/sgmount.xml) usa `rapejim/sgmount:latest` (la última release; ver [Versiones e imágenes publicadas](#versiones-e-imágenes-publicadas)) y ya incluye lo necesario para FUSE (`/dev/fuse`, `SYS_ADMIN` y `apparmor:unconfined`).

---

## Configuración en Plex Media Server

Una vez los contenedores estén corriendo:

1. Accede al panel web de Plex (`http://IP-DE-TU-SERVIDOR:32400/web`).
2. Añade una nueva biblioteca de tipo **Películas** o **Series de TV**.
3. Selecciona la carpeta de contenido: la ruta donde montaste la biblioteca en Plex (`/data/telegram` en el ejemplo de Docker Compose).
4. Cada tema del chat de Telegram aparece como una subcarpeta con sus archivos (o, con `CONTENT_TYPE=movies`, las películas sueltas).
5. **Reduce el tráfico con Telegram:** cada fichero que Plex analiza se descarga en parte desde Telegram, y un tráfico alto provoca límites de peticiones (`FLOOD_WAIT`). Conviene desactivar o limitar las tareas de Plex que más leen:
   - En *Ajustes → Biblioteca*: desactiva *"Actualizar mi biblioteca periódicamente"* o usa un intervalo largo, y desactiva *"Generar miniaturas de vista previa de vídeo"* y la generación de miniaturas de capítulos.
   - En *Ajustes → Biblioteca* y en las *Tareas programadas*: desactiva la detección de intros y de créditos y el análisis profundo de medios.

Qué ocurre cuando Telegram limita las descargas, y otras particularidades, en [sgmount y Plex en detalle](#sgmount-y-plex-en-detalle).

---
---

# Información ampliada

Lo que sigue no hace falta para poner sgmount en marcha: amplía cómo funciona por dentro, las opciones avanzadas y los detalles de seguridad.

## Bots ayudantes

### Para qué sirven

Telegram limita las descargas **por cuenta**: cuando una cuenta pide demasiados chunks, responde con `FLOOD_WAIT` y la obliga a esperar (normalmente entre 10 y 15 s). Sin bots, todas las lecturas (el escáner de Plex y todas las reproducciones a la vez) salen del Userbot y comparten su límite.

Cada bot ayudante es una cuenta más, con su propio límite. Con bots:

- **Las reproducciones no compiten con el Userbot.** Mientras ves una película, el Userbot queda libre para el análisis de la biblioteca y las sincronizaciones.
- **Varias reproducciones a la vez** se reparten entre los bots en lugar de turnarse en una sola cuenta.
- **Un `FLOOD_WAIT` del Userbot no detiene la reproducción:** si dura 10 s o más, el chunk lo descarga un bot (si ninguno tenía aún el fichero, se le reenvía en ese momento).
- **Un fallo de un bot no se nota:** el chunk lo descarga otro bot con copia o, como último recurso, el Userbot.

Los bots no pueden sustituir al Userbot: la API de bots no permite leer el historial de un grupo, así que el índice de temas y ficheros siempre lo hace el Userbot.

### Cómo funcionan

1. **El Userbot descarga el principio de cada fichero** (los primeros 16 chunks, 16 MB). El análisis de Plex (`ffprobe`) lee menos que eso, así que escanear la biblioteca no implica a los bots.
2. **Si se sigue leyendo** (una reproducción), el Userbot **reenvía el fichero al chat privado de un bot**. Mientras llega la copia, el Userbot sigue descargando para que la lectura no espere; en cuanto llega, descarga el bot.
3. **Si todos los bots con copia están ocupados** con ese fichero, se añade otro bot, como mucho uno cada 15 s por fichero. Cada bot descarga hasta 4 chunks a la vez por los servidores de ficheros de Telegram, o uno si solo puede usar los normales.
4. **Tras 15 minutos sin leer el fichero**, sgmount borra las copias de los chats de los bots.

Los chats privados con los bots se mantienen **archivados**, para no ensuciar la lista de chats de la cuenta. sgmount solo borra mensajes que son suyos (salientes, del chat del bot y con su etiqueta), así que nunca toca otros chats ni mensajes. Los bots no reciben la sesión del Userbot: cada uno solo conoce su propio token.

Ante un fallo, sgmount actúa según la causa: un error temporal de Telegram (`-503`) se reintenta con espera creciente; un `FLOOD_WAIT` de un bot lo deja fuera solo lo que dura la espera; cualquier otro error lo aparta 15 s y el chunk se pide a otro bot.

### Crear y configurar los bots

1. En Telegram, abre `@BotFather`, envía `/newbot` y sigue los pasos. Repite por cada bot y guarda los tokens.
2. Guárdalos en un fichero, separados por comas o uno por línea, con permisos `0600` y propiedad `99:100` (en Docker Compose, `./secrets/telegram_bot_tokens`; en Unraid, `/mnt/user/appdata/sgmount/secrets/telegram_bot_tokens`).
3. Apunta `TELEGRAM_BOT_TOKENS_FILE` a ese fichero (en el ejemplo de Docker Compose, descomenta las líneas `telegram_bot_tokens`) y reinicia.

No hace falta añadir los bots al supergrupo. Al arrancar, el Userbot abre un chat privado con cada bot y le envía un `/start` de prueba para comprobar que el bot recibe sus mensajes (después lo borra). En los logs aparece `Bot ayudante disponible` por cada bot y `Descarga asistida por bots activada` con el total; si un bot no está disponible, se omite y se continúa con los demás. Durante una reproducción verás `Fichero solicitado: se reenvía a un bot ayudante para descargarlo`.

### Cuántos bots

- Para una casa con **una o dos reproducciones simultáneas, 2–4 bots** suelen bastar. Más bots solo ayudan si hay más reproducciones a la vez.
- Si sueles tener **varias reproducciones a la vez**, sube [`MAX_CONCURRENT_DOWNLOADS`](#variables-avanzadas): el valor por defecto (8) se reparte entre todas, y cada una aprovecha hasta 4 descargas por cuenta.
- Los tokens dan control total de cada bot: trátalos como la sesión (ver [Seguridad de la sesión](#seguridad-de-la-sesión)). Si uno se filtra, revócalo en `@BotFather` con `/revoke`.

---

## Variables avanzadas

Solo hace falta tocarlas para adaptar sgmount a un entorno concreto (rutas, permisos, potencia o memoria del servidor). Las básicas están en [Configuración (.env)](#configuración-env).

| Variable | Por defecto | Descripción |
| :--- | :--- | :--- |
| `TELEGRAM_STRING_SESSION` | *Vacío* | Alternativa menos segura a `TELEGRAM_STRING_SESSION_FILE`: la sesión de usuario en una variable de entorno, visible con `docker inspect`. Funciona, pero se registra un aviso recomendando el fichero. Ver [Usar la sesión en una variable de entorno](#usar-la-sesión-en-una-variable-de-entorno). |
| `TELEGRAM_BOT_TOKENS` | *Vacío* | Alternativa menos segura a `TELEGRAM_BOT_TOKENS_FILE`: tokens de bots ayudantes separados por comas. |
| `MOUNT_PATH` | `/mnt/host/media` | Ruta, dentro del contenedor, donde se monta el sistema FUSE. Por defecto es la subcarpeta `media` de la carpeta padre que se enlaza en `/mnt/host` (ver [Montaje colgado](#montaje-colgado-transport-endpoint-is-not-connected)). |
| `CACHE_DIR` | `/cache` | Ruta para guardar `metadata.json` (la lista de ficheros y el punto hasta el que está al día) y el progreso de una búsqueda completa sin terminar (`search_progress.json`). |
| `FILE_MODE` | `0440` | Permisos (octal) de los archivos del montaje. Con `PUID` y `PGID` a `0` el valor por defecto es `0444`. |
| `DIR_MODE` | `0550` | Permisos (octal) de las carpetas del montaje. Con `PUID` y `PGID` a `0` el valor por defecto es `0555`. |
| `PREFETCH_CHUNKS` | `16` | Máximo de chunks (de 1 MB) contiguos a precargar (0–64). Solo se precarga cuando un descriptor lleva al menos 2 chunks leídos seguidos, y la ventana crece con la racha hasta este valor: las lecturas aleatorias (como las de ffprobe al escanear) no precargan. |
| `MAX_CONCURRENT_DOWNLOADS` | `8` | Máximo de descargas de chunks simultáneas de todo el proceso (1–64). La precarga deja libre la cuarta parte de los huecos (al menos uno) para las lecturas y reparte el resto entre los ficheros que precargan a la vez; con `1` no hay precarga. Cada cuenta (Userbot o bot) precarga hasta 4 chunks de un fichero a la vez por los servidores de ficheros, o uno por los normales, así que subirlo ayuda sobre todo con varias reproducciones simultáneas. |
| `TELEGRAM_MEDIA_SERVERS` | `true` | Descarga por los servidores que Telegram dedica a ficheros, sin el límite de velocidad de los normales. Si tu cuenta no tiene ninguno donde está el fichero, o fallan, se usan los normales. Con `false` se usan siempre los normales. |
| `READ_FLOOD_WAIT_MAX_SECONDS` | `60` | Segundos que una lectura puede esperar si Telegram limita las descargas (`FLOOD_WAIT`). Si Telegram pide esperar más, la lectura falla con un error de E/S en lugar de dejar el montaje colgado. Con `0` falla en el acto (0–3600). La precarga nunca espera. |
| `SYNC_FLOOD_WAIT_MAX_SECONDS` | `900` | Segundos que la sincronización puede esperar por `FLOOD_WAIT` en cada petición. Si se superan, la sincronización se interrumpe y el siguiente ciclo continúa donde se quedó (0–86400). |
| `DEBUG_LOGS` | `false` | Con `true`, registra cada petición a Telegram con su duración y la cuenta que la hace, los ficheros que se abren, las carpetas que se listan y los fallos. Sin activarlo, las lecturas que tardan 10 s o más ya se registran en WARN (`Lectura atascada` y `Lectura lenta`), y cada 15 minutos con actividad se registra un `Resumen de descargas de Telegram`. |
| `VERBOSE_LOGS` | `false` | Con `true`, añade a lo anterior el detalle de cada lectura, búsqueda y consulta a la caché (no hace falta activar también `DEBUG_LOGS`). Genera cientos de líneas por segundo durante una reproducción: actívalo solo para casos puntuales. |

Los chunks son siempre de 1 MB (el máximo que admite Telegram por petición) y el reparto entre bots ayudantes usa valores fijos probados con varias reproducciones a la vez.

---

## Quién puede leer el montaje

El montaje usa `allow_other` para que Plex, en otro contenedor, pueda leerlo, y `default_permissions` para que el kernel aplique propietario y permisos. Por defecto:

- Archivos `0440` y carpetas `0550`, con propietario `PUID` y grupo `PGID`: **solo los leen ese usuario y los miembros de ese grupo**. Cualquier otro usuario del host recibe `Permission denied`.
- La carpeta raíz del montaje tiene como propietario al usuario del proceso de sgmount (`99`) y como grupo `PGID`; ese usuario puede listar los nombres de la raíz, pero no entrar en las carpetas ni abrir archivos.
- **Plex debe correr con `PUID` como usuario o con `PGID` como grupo.** Con la imagen oficial de Plex son `PLEX_UID`/`PLEX_GID`; con la de linuxserver, `PUID`/`PGID`.
- Si `PUID` y `PGID` valen `0` (sin configurar), el montaje es legible por todos (`0444`/`0555`) y sgmount avisa al arrancar.
- `root` del host siempre puede leerlo.

Si necesitas otro reparto, ajusta `FILE_MODE` y `DIR_MODE` (por ejemplo `0444` y `0555` para que lo lea cualquiera).

---

## Seguridad de la sesión

La sesión de usuario **equivale a tener la cuenta de Telegram abierta**: quien la obtenga puede leer y enviar mensajes, unirse a chats o cambiar ajustes como si fuera tú, sin código ni 2FA. Los tokens de bots dan control total de cada bot.

- **Usa una cuenta de Telegram dedicada** para sgmount, que solo esté en el supergrupo que se monta. Si la sesión se filtra, el daño queda limitado a esa cuenta. Si usas tu cuenta personal, una fuga expone todos tus chats.
- **Guárdala en un fichero, no en una variable de entorno.** Las variables son visibles con `docker inspect`, en `/proc/<pid>/environ` y en las pantallas de configuración del contenedor. Usa `TELEGRAM_STRING_SESSION_FILE` (y `TELEGRAM_BOT_TOKENS_FILE`) con un fichero `0600` propiedad del usuario del contenedor (`99:100`), montado en solo lectura (secrets de Docker Compose o la carpeta de secretos de Unraid). sgmount quita los secretos de su entorno al arrancar para que no los hereden procesos hijos, pero no puede borrarlos de `docker inspect`: eso solo lo evita el fichero.
- **No la pegues en chats, issues ni capturas**, y no la incluyas en copias de seguridad sin cifrar. `/secrets/` y `telegram_session` están en `.gitignore`.
- **Los bots ayudantes no reciben la sesión** del Userbot: cada uno solo conoce su propio token.

### Revocar la sesión

Si sospechas que la sesión se ha filtrado (o dejas de usar sgmount):

1. En Telegram, en un dispositivo con la misma cuenta: **Ajustes → Dispositivos** (*Settings → Devices*). Localiza la sesión de sgmount (aparece con el nombre de tu aplicación de my.telegram.org) y pulsa **Cerrar sesión**. Con *Cerrar todas las demás sesiones* se revocan todas menos la actual.
2. Genera una nueva con `auth` (con `-force` para sustituir el fichero) y reinicia el contenedor.
3. Si se filtró también un token de bot, revócalo en `@BotFather` con `/revoke` y actualiza el fichero de tokens.

### Usar la sesión en una variable de entorno

La forma recomendada es el fichero (`TELEGRAM_STRING_SESSION_FILE`). Si tu plataforma no permite montar ficheros de secretos, puedes pasar la sesión en `TELEGRAM_STRING_SESSION` (y los tokens en `TELEGRAM_BOT_TOKENS`, separados por comas), sabiendo que queda visible con `docker inspect` y en la configuración del contenedor. Cada arranque lo recuerda con un *Aviso de configuración*.

- **El fichero tiene prioridad.** Si están definidas `TELEGRAM_STRING_SESSION_FILE` y `TELEGRAM_STRING_SESSION`, sgmount usa el fichero, ignora la variable y avisa en los logs. Para usar la variable, deja vacía o elimina la del fichero. Lo mismo ocurre con `TELEGRAM_BOT_TOKENS_FILE` y `TELEGRAM_BOT_TOKENS`.
- **Para obtener la cadena**, genera la sesión con `auth -print` en una terminal interactiva (ver [Generación de la sesión](#generación-de-la-sesión-de-usuario)) o copia el contenido del fichero de sesión.

**Docker Compose:**
1. Añade la sesión al `.env` (y los tokens, si usas bots ayudantes):
   ```bash
   TELEGRAM_STRING_SESSION=<sesión>
   TELEGRAM_BOT_TOKENS=<token1>,<token2>
   ```
2. En el `docker-compose.yml`, quita `TELEGRAM_STRING_SESSION_FILE` y `TELEGRAM_BOT_TOKENS_FILE` de `environment`, y las secciones `secrets` del servicio y del final del fichero.
3. Protege el `.env`: `chmod 600 .env`. No lo subas a ningún repositorio.

**Unraid:** pega la sesión en *Telegram user session* (y los tokens en *Helper bot tokens*) y deja **vacíos** *Telegram user session file* y *Helper bot tokens file*. Ambos campos están en la vista avanzada de la plantilla.

Si la sesión ha estado alguna vez en logs, capturas o copias de seguridad sin cifrar, revócala y genera una nueva (ver [Revocar la sesión](#revocar-la-sesión)).

---

## Seguridad del contenedor

sgmount necesita montar un sistema FUSE y compartirlo con el host, lo que exige `/dev/fuse`, la capacidad `SYS_ADMIN` y desactivar AppArmor para el contenedor. Para reducir lo que podría hacer un atacante que comprometiera el proceso:

- **El proceso no es root ni tiene capacidades.** Corre como el usuario `99:100` de la imagen (ver [Compilar la imagen](#compilar-la-imagen) para usar otro). El montaje lo hace `fusermount3`, un programa setuid del paquete `fuse3` que solo sabe montar y desmontar FUSE; es el único que aprovecha `SYS_ADMIN`.
- **`cap_drop: ALL` + `cap_add: SYS_ADMIN`**: ninguna otra capacidad.
- **Sistema de ficheros de solo lectura** (`read_only`, con `/tmp` en memoria): sgmount solo escribe en `/cache`, y en `/tmp` el socket de la orden `sgmount resync`.
- **Límites** de procesos (`pids_limit: 512`) y de memoria (`mem_limit: 1536m`). La caché de chunks vive en RAM (`CACHE_SIZE_MB`): si la subes, sube también el límite. sgmount fija `GOMEMLIMIT` al 80 % del límite del contenedor (salvo que definas `GOMEMLIMIT`), para que Go libere memoria antes de que el kernel lo mate por falta de memoria.

**Lo que no se puede endurecer más, y por qué:**

- **`no-new-privileges`**: anula el setuid de `fusermount3`, así que un proceso no root no podría montar. Montar como root y bajar de privilegios después sí funcionaría con esa opción, pero entonces el proceso no puede desmontar al parar y deja el montaje colgado en el host ("Transport endpoint is not connected"). Se prefiere el proceso sin privilegios.
- **AppArmor**: el perfil por defecto de Docker prohíbe `mount`. Un perfil propio que solo permitiera FUSE habría que instalarlo en cada host, y Unraid no usa AppArmor; por eso se mantiene `apparmor:unconfined`.
- **Riesgo residual de `SYS_ADMIN`**: sigue en el conjunto de capacidades del contenedor (lo necesita `fusermount3`). Un atacante que además lograra escalar a root dentro del contenedor tendría una vía más amplia de escape. El proceso en sí no la tiene.

Si falta algún permiso, sgmount no arranca y el log indica la carpeta o el fichero y la orden `chown` exacta. `/dev/fuse` en el host debe tener permisos `crw-rw-rw-` (lo habitual).

### Montaje colgado ("Transport endpoint is not connected")

Si sgmount termina sin desmontar, el montaje queda colgado en el host y **Docker no puede volver a arrancar el contenedor** (`lstat …: transport endpoint is not connected`). sgmount lo evita en los casos habituales:

- **Caída del proceso** (error interno, falta de memoria): el proceso principal del contenedor vigila al que hace el trabajo y desmonta antes de salir, así que el reinicio automático funciona.
- **Parada con Plex usando el montaje**: si el desmontaje normal falla porque hay ficheros abiertos, se hace un desmontaje perezoso.
- **HEALTHCHECK**: la imagen comprueba que el montaje existe y responde; Docker y Unraid muestran el contenedor como `unhealthy` si no.
- **Contenedor matado de golpe** (`docker kill`, o una parada que supera el tiempo de espera de Docker, 10 s por defecto): por eso se enlaza la **carpeta padre** del montaje en `/mnt/host` y se monta en su subcarpeta (`MOUNT_PATH=/mnt/host/media`, el valor por defecto). Docker no comprueba la ruta colgada al arrancar y sgmount la desmonta él mismo.

La carpeta padre debe ser exclusiva de sgmount (no uses `/mnt/user` en Unraid): el contenedor tiene acceso de escritura a todo su contenido.

Si en lugar de la carpeta padre enlazas directamente el punto de montaje, un `docker kill` lo deja colgado y hay que desmontarlo a mano en el host antes de arrancar de nuevo, por ejemplo:

```bash
sudo fusermount3 -uz /ruta/del/montaje || sudo umount -l /ruta/del/montaje
```

---

## sgmount y Plex en detalle

### Cómo se actualiza la biblioteca

La primera vez, sgmount recorre todo el grupo. Después, cada `POLL_INTERVAL_MINUTES` pide a Telegram solo lo que ha cambiado: ficheros nuevos, editados y borrados, y temas renombrados o eliminados. Si no hay novedades, es una sola petición.

El punto hasta el que está al día se guarda en `metadata.json`, así que reiniciar o recrear el contenedor no obliga a recorrer el grupo otra vez mientras conserves la carpeta de caché.

La búsqueda completa se repite:

- cada 12 horas, como repaso;
- si cambias el grupo, el tipo de contenido, las extensiones o los temas excluidos;
- si Telegram ya no puede dar los cambios porque hay demasiados acumulados;
- si no se pueden obtener los cambios por otro motivo; si el fallo continúa, espera entre una búsqueda y otra unas 10 veces lo que tardó, y sigue probando los cambios en cada ciclo;
- cuando la pides tú.

Para pedirla, con el contenedor en marcha:

```bash
docker exec sgmount sgmount resync
```

Desde la consola del contenedor basta con `sgmount resync`. El montaje sigue funcionando mientras tanto. Si ya hay una sincronización en curso, la búsqueda completa espera a que termine.

### Qué ve Plex cuando Telegram limita las descargas (`FLOOD_WAIT`)

- **Los ficheros nunca desaparecen.** El listado de carpetas y los atributos (nombre, tamaño, fecha) se sirven desde la caché de metadatos de `sgmount`, sin consultar a Telegram. Un `FLOOD_WAIT` no hace que Plex retire elementos de la biblioteca.
- **Las lecturas esperan como mucho `READ_FLOOD_WAIT_MAX_SECONDS`** (60 s por defecto). Si Telegram pide esperar más, la lectura falla con un error de E/S (`EIO`), y en los logs de `sgmount` aparece el aviso *"Lectura FUSE fallida por FLOOD_WAIT de Telegram"*. Mientras dura el límite, las lecturas nuevas fallan en el acto en lugar de acumularse bloqueadas.
- **Con [bots ayudantes](#bots-ayudantes)**, si el Userbot recibe un `FLOOD_WAIT` de 10 s o más, la lectura no lo espera: el chunk lo descarga un bot (si ninguno tiene aún el fichero, se le reenvía en ese momento). Los `FLOOD_WAIT` más cortos los espera el Userbot.
- **Efecto en Plex:** un elemento escaneado durante el límite puede quedar sin analizar (sin duración, códecs ni miniaturas), o una reproducción puede mostrar un error puntual. Se corrige cuando el límite expira: en el elemento, usa *"Analizar"* (o vuelve a escanear la biblioteca).

### Nombres de carpetas y ficheros

Los títulos de los temas y los nombres de los ficheros se publican **saneados** para que un nombre extraño subido al grupo no rompa el listado de Plex:

- `/`, caracteres de control e invisibles se sustituyen por `_` (p. ej. el tema `Serie/Temporada 1` aparece como `Serie_Temporada 1`). Los nombres de más de 255 bytes se recortan conservando la extensión, y los que quedan vacíos o son `.` o `..` aparecen como `topic_<ID>` o `file_<ID>`.
- Si dos temas tienen el mismo título, o dos ficheros el mismo nombre en una carpeta, el más antiguo conserva el nombre y los demás llevan su ID entre paréntesis: `Duplicado (1234)`, `Pelicula (5678).mkv`. Estos nombres no cambian entre sincronizaciones.

### Ficheros dentro de zips partidos

Un fichero que supera el tamaño máximo de Telegram se puede subir en un zip partido (`Pelicula.zip.001`, `Pelicula.zip.002`...). Si el zip está **sin comprimir y sin contraseña**, sgmount muestra los ficheros de su interior en lugar de las partes, y se leen como cualquier otro, sin extraer nada. Sirve para cualquier tipo de fichero (vídeo, música, documentos, subtítulos...), y Plex analiza y reproduce los vídeos y la música con normalidad.

Se activa al incluir las extensiones de los ficheros que quieres ver y las de **todas** las partes que pueda haber:

```env
INCLUDE_EXTENSIONS=.mkv,.001,.002,.003
```

Solo con las extensiones de las partes (`.001,.002`) se ven las partes tal cual, por si quieres extraerlas con 7-Zip desde el montaje.

- **Qué se muestra:** los ficheros del zip cuya extensión esté en `INCLUDE_EXTENSIONS`; el resto se ignora. Si no hay ninguno, se siguen viendo las partes.
- **Nombres:** cada fichero se ve con el nombre que tiene dentro del zip, sin sus carpetas: en la carpeta del tema con `CONTENT_TYPE=shows` y en la raíz con `movies`.
- **Índice:** tras cada sincronización, sgmount lee el índice de los zips nuevos (unas pocas peticiones pequeñas por zip) y lo guarda en `metadata.json`. En una biblioteca grande, la primera vez los ficheros van apareciendo poco a poco; hasta entonces se ven las partes.
- **Zips comprimidos, con contraseña o a los que les falta una parte:** se siguen viendo las partes, y el motivo aparece una vez en los logs (`Zip partido con contenido que no se puede mostrar`). Cuando llega la parte que falta, el zip se analiza de nuevo. Si un zip mezcla ficheros comprimidos y sin comprimir, solo se muestran los que están sin comprimir.
- Para crear un zip así con 7-Zip: `7z a -tzip -mx=0 -v2000m Pelicula.zip Pelicula.mkv`.

No se admiten otros formatos partidos (`.z01`, `.rar`, `.7z.001`).

### Plex analiza contenido no confiable

Plex procesa con `ffprobe` (y al reproducir, con su transcodificador) los ficheros que suben los miembros del grupo de Telegram: es entrada no confiable. Un fichero malicioso podría aprovechar un fallo de esas herramientas. Para reducir el riesgo:

- Restringe quién puede subir ficheros al grupo (solo administradores o miembros de confianza).
- Mantén Plex actualizado.
- Monta la biblioteca en Plex en solo lectura y, si no necesitas el descubrimiento en la red local, usa red `bridge` con solo el puerto 32400 publicado, como en el ejemplo.

---

## Usar sgmount sin Docker

La forma recomendada de usar sgmount es la imagen Docker: ya trae `fusermount3`, corre sin privilegios y se recupera sola de un montaje colgado. Para probarlo o usarlo directamente en un host Linux, cada [release](https://github.com/rapejim/sgmount/releases) incluye binarios estáticos para `linux/amd64` y `linux/arm64` (`sgmount_<versión>_linux_<arquitectura>.tar.gz`, con `sgmount` y `auth`).

Necesitas `fusermount3` (paquete `fuse3`) y, para que otros usuarios como el de Plex puedan leer el montaje, la línea `user_allow_other` en `/etc/fuse.conf`.

```bash
tar xzf sgmount_<versión>_linux_amd64.tar.gz
cd sgmount_<versión>_linux_amd64

# Sesión de usuario (pide teléfono, código y 2FA)
TELEGRAM_API_ID=... TELEGRAM_API_HASH=... ./auth -o ./telegram_session

# sgmount lee la configuración del entorno: carga el .env y ajusta las rutas
sudo mkdir -p /srv/sgmount/media /srv/sgmount/cache
sudo chown "$USER" /srv/sgmount/media /srv/sgmount/cache
set -a; . ./.env; set +a
export TELEGRAM_STRING_SESSION_FILE="$PWD/telegram_session"
export MOUNT_PATH=/srv/sgmount/media CACHE_DIR=/srv/sgmount/cache
export PUID=$(id -u <usuario de Plex>) PGID=$(id -g <usuario de Plex>)
./sgmount
```

`MOUNT_PATH` y `CACHE_DIR` deben pertenecer al usuario que ejecuta sgmount (no hace falta ser root), y el usuario de Plex debe poder llegar hasta `MOUNT_PATH` (por eso no conviene dentro de un `home` privado). Con `Ctrl+C` sgmount desmonta y termina. Si el proceso muere de golpe (`kill -9`), el montaje queda colgado: desmóntalo con `fusermount3 -uz <MOUNT_PATH>` o arranca sgmount de nuevo, que lo hace al iniciar. `./sgmount version` muestra la versión.

Para verificar la descarga, comprueba la firma de `SHA256SUMS` y las sumas de los paquetes:

```bash
cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/rapejim/sgmount/\.github/workflows/ci\.yml@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$'
sha256sum --check --ignore-missing SHA256SUMS
```

---

## Versiones e imágenes publicadas

Las imágenes son multi-arquitectura (`linux/amd64` y `linux/arm64`) y se publican en **Docker Hub** (`rapejim/sgmount`) y **GitHub Container Registry** (`ghcr.io/rapejim/sgmount`).

| Origen | Etiquetas de imagen |
|---|---|
| Tag de release `vX.Y.Z` | `X.Y.Z`, `X.Y`, `X` (no en `0.x`) y `latest` |
| Push a `develop` | `develop` |
| Push a `feature/*` | nombre de la rama normalizado (p. ej. `feature-nueva-cosa`) |

Cada tag de release crea además una [release de GitHub](https://github.com/rapejim/sgmount/releases) con binarios para [usar sgmount sin Docker](#usar-sgmount-sin-docker). `latest` cambia únicamente al crear una release. Las versiones siguen [SemVer](https://semver.org/lang/es/).

Los ejemplos usan `latest`. Si prefieres controlar cuándo actualizas, fija una versión o un digest:

```yaml
image: rapejim/sgmount:1.1.0
# o, inmutable:
image: rapejim/sgmount@sha256:<digest>
```

En Unraid, edita el campo *Repository* del contenedor (p. ej. `rapejim/sgmount:1.1.0`). El digest de una versión se obtiene con `docker buildx imagetools inspect rapejim/sgmount:1.1.0`.

### Verificar la imagen (firma, procedencia y SBOM)

Cada imagen publicada va firmada con [cosign](https://docs.sigstore.dev/) en modo *keyless*: la firma la emite el propio workflow de GitHub mediante OIDC y queda registrada en el registro público de transparencia de Sigstore, así que una imagen subida con credenciales robadas de Docker Hub no pasaría la verificación. Para comprobarla:

```bash
cosign verify rapejim/sgmount:latest \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/rapejim/sgmount/\.github/workflows/ci\.yml@refs/(tags/v[0-9]+\.[0-9]+\.[0-9]+|heads/develop|heads/feature/.+)$'
```

Para aceptar solo releases, usa `@refs/tags/v[0-9]+\.[0-9]+\.[0-9]+$` como final de la expresión.

Las imágenes llevan además atestaciones de **procedencia** (commit, workflow, `Dockerfile` e imágenes base con las que se construyó) y **SBOM** (lista de paquetes de Alpine y módulos de Go que contiene), consultables con:

```bash
docker buildx imagetools inspect rapejim/sgmount:latest --format '{{ json .Provenance }}'
docker buildx imagetools inspect rapejim/sgmount:latest --format '{{ json .SBOM }}'
```

Los controles de seguridad y cómo informar de una vulnerabilidad están en [`SECURITY.md`](SECURITY.md).

---

## Desarrollo

### Compilar la imagen

Para usar una imagen compilada por ti en lugar de la publicada, compílala con `make docker-build` (etiqueta `sgmount:local`) o sustituye `image:` por `build:` en el servicio `sgmount`. El usuario sin privilegios del proceso es `99:100` por defecto y se puede cambiar al compilar:

```yaml
    build:
      context: .
      args:
        SGMOUNT_UID: "1000"
        SGMOUNT_GID: "1000"
```

Las carpetas de montaje y caché y los ficheros de secretos del host deben pertenecer entonces a ese `UID:GID`.

### Integración continua y publicación (GitHub Actions)

El workflow [`ci.yml`](.github/workflows/ci.yml) ejecuta en cada push y pull request la comprobación de módulos, el build, los tests, `govulncheck`, el análisis estático (`go vet`, `staticcheck`, `gosec`) y la búsqueda de secretos en el historial (`gitleaks`). Si pasan, publica las imágenes (ver [Versiones e imágenes publicadas](#versiones-e-imágenes-publicadas)), con un tag de release crea la release de GitHub con los binarios, y envía una notificación a Telegram. Ninguna imagen se publica sin que la CI haya pasado.

`main` solo recibe código estable y no publica por sí misma. **Crear una release:** con el código ya en `main`, crea y sube el tag (`git tag v1.0.0 <commit de main> && git push origin v1.0.0`). Por seguridad, la publicación solo se hace si el tag tiene el formato `vX.Y.Z` exacto, lo ha subido el dueño del repositorio y apunta a un commit que está en `main`; si no, la CI se ejecuta pero no publica.

Secretos a configurar en el repositorio de GitHub:

- `DOCKER_USERNAME`: Usuario de Docker Hub.
- `DOCKER_PASSWORD`: Token de acceso de Docker Hub (PAT).
- `TELEGRAM_TO`: ID de chat o usuario para recibir el informe de compilación.
- `TELEGRAM_TOKEN`: Bot token de Telegram para enviar la notificación.

---

## Licencia

sgmount se distribuye bajo la [licencia MIT](LICENSE).
