# ==============================================================================
# Multi-stage Dockerfile para sgmount (linux/amd64 y linux/arm64)
# ==============================================================================

# --- Etapa 1: Compilación ---
# La versión de Go debe coincidir con la directiva toolchain de go.mod (SGM-005).
# Imágenes base fijadas por digest del índice multi-arch (SGM-003); Dependabot
# propone las actualizaciones de etiqueta y digest.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /app

# Instalar dependencias necesarias de compilación
RUN apk add --no-cache git ca-certificates

# Dependencias primero (capa cacheable): se descargan exactamente las versiones
# de go.mod/go.sum y se verifican sus sumas. Nunca se ejecuta go mod tidy en el
# build (SGM-006): podría cambiar las dependencias respecto a lo revisado en el
# repositorio. Que go.mod/go.sum estén ordenados lo comprueba la CI (make tidy-check).
#
# Caché de módulos y de compilación de Go en cache mounts de BuildKit: no
# forman parte de ninguna capa de la imagen y no cambian los binarios (Go
# produce la misma salida con o sin caché). go mod verify comprueba contra
# go.sum los módulos que ya estuvieran en la caché. En la CI su contenido se
# conserva entre ejecuciones con la caché de GitHub Actions.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

# Código fuente (.dockerignore excluye secretos, .env y ficheros locales)
COPY . .

# Compilar binarios estáticos para la arquitectura objetivo. -mod=readonly hace
# fallar el build si go.mod/go.sum no cubren el código, en lugar de modificarlos.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /bin/sgmount ./cmd/sgmount

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -mod=readonly -trimpath -ldflags="-s -w" -o /bin/auth ./cmd/auth

# --- Etapa 2: Imagen Final Ligera ---
FROM alpine:3.25@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc

# Usuario sin privilegios con el que corre sgmount (SGM-007). Por defecto
# 99:100 (nobody:users de Unraid). Con docker compose, que compila la imagen,
# se puede elegir otro con los build args SGMOUNT_UID y SGMOUNT_GID.
ARG SGMOUNT_UID=99
ARG SGMOUNT_GID=100

# fuse3 aporta fusermount3, el único componente con privilegios: es setuid root
# y solo sabe montar y desmontar FUSE. sgmount lo usa para montar sin ser root.
# user_allow_other permite a un usuario no root montar con allow_other (Plex).
# El setuid se fija y se comprueba explícitamente: sin él no se podría montar.
RUN apk add --no-cache fuse3 ca-certificates tzdata && \
    (grep -q '^#user_allow_other' /etc/fuse.conf && sed -i 's/^#user_allow_other/user_allow_other/' /etc/fuse.conf || echo "user_allow_other" >> /etc/fuse.conf) && \
    grep -q '^user_allow_other' /etc/fuse.conf && \
    chmod 4755 /usr/bin/fusermount3 && test -u /usr/bin/fusermount3

# fusermount3 exige que el UID exista en /etc/passwd. Se reutilizan el grupo y
# el usuario si ya existen (el GID 100 es "users" en Alpine). UID 0 no se admite.
RUN test "${SGMOUNT_UID}" != 0 && \
    group=$(getent group "${SGMOUNT_GID}" | cut -d: -f1) && \
    if [ -z "${group}" ]; then group=sgmount && addgroup -g "${SGMOUNT_GID}" "${group}"; fi && \
    if ! getent passwd "${SGMOUNT_UID}" >/dev/null; then \
        adduser -D -H -h /nonexistent -s /sbin/nologin -u "${SGMOUNT_UID}" -G "${group}" sgmount; \
    fi

# Directorios de montaje y caché, propiedad del usuario del proceso. Si se
# montan carpetas del host encima, esas carpetas deben ser suyas (chown). El
# montaje va en /mnt/host/media: se enlaza la carpeta padre del host en
# /mnt/host (ver README).
RUN mkdir -p /mnt/host/media /cache && \
    chown "${SGMOUNT_UID}:${SGMOUNT_GID}" /mnt/host /mnt/host/media /cache

# Copiar los ejecutables desde la etapa de compilación
COPY --from=builder /bin/sgmount /usr/local/bin/sgmount
COPY --from=builder /bin/auth /usr/local/bin/auth

# Definir variables de entorno por defecto. MOUNT_PATH no se fija aquí: sin
# ella, sgmount usa /mnt/host/media, o /mnt/telegram si una instalación
# anterior la sigue enlazando.
ENV CACHE_DIR=/cache \
    CACHE_SIZE_MB=1024 \
    PUID=0 \
    PGID=0 \
    POLL_INTERVAL_MINUTES=30 \
    PREFETCH_CHUNKS=16

# Sano si MOUNT_PATH es un montaje de sgmount y responde (SGM-021). Si el
# proceso se cuelga, el stat no vuelve y Docker lo marca unhealthy.
HEALTHCHECK --interval=30s --timeout=10s --start-period=30s --retries=3 \
    CMD ["/usr/local/bin/sgmount", "healthcheck"]

# Sin VOLUME para el montaje: un volumen anónimo ocultaría el montaje al host
# si se olvida el bind (SGM-024).
VOLUME ["/cache"]

USER ${SGMOUNT_UID}:${SGMOUNT_GID}

ENTRYPOINT ["/usr/local/bin/sgmount"]
