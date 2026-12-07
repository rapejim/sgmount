# ==============================================================================
# Multi-stage Dockerfile para sgmount (linux/amd64 y linux/arm64)
# ==============================================================================

# --- Etapa 1: Compilación ---
# La versión de Go debe coincidir con la directiva toolchain de go.mod (SGM-005).
# Imágenes base fijadas por digest del índice multi-arch (SGM-003); Dependabot
# propone las actualizaciones de etiqueta y digest.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder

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
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

# Instalar fuse3, certificados SSL y zona horaria
RUN apk add --no-cache fuse3 ca-certificates tzdata && \
    sed -i 's/#user_allow_other/user_allow_other/' /etc/fuse.conf || echo "user_allow_other" >> /etc/fuse.conf

# Crear directorios para montaje y caché
RUN mkdir -p /mnt/telegram /cache

# Copiar los ejecutables desde la etapa de compilación
COPY --from=builder /bin/sgmount /usr/local/bin/sgmount
COPY --from=builder /bin/auth /usr/local/bin/auth

# Definir variables de entorno por defecto
ENV MOUNT_PATH=/mnt/telegram \
    CACHE_DIR=/cache \
    CACHE_SIZE_MB=1024 \
    PUID=0 \
    PGID=0 \
    POLL_INTERVAL_MINUTES=30 \
    CHUNK_SIZE_KB=1024 \
    PREFETCH_CHUNKS=8

VOLUME ["/mnt/telegram", "/cache"]

ENTRYPOINT ["/usr/local/bin/sgmount"]
