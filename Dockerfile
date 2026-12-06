# ==============================================================================
# Multi-stage Dockerfile para sgmount (linux/amd64 y linux/arm64)
# ==============================================================================

# --- Etapa 1: Compilación ---
# La versión de Go debe coincidir con la directiva toolchain de go.mod (SGM-005).
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /app

# Instalar dependencias necesarias de compilación
RUN apk add --no-cache git ca-certificates

# Copiar el código fuente completo
COPY . .

# Resolver dependencias y verificar sumas de comprobación
RUN go mod tidy && go mod download

# Compilar binarios estáticos para la arquitectura objetivo
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /bin/sgmount ./cmd/sgmount

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -ldflags="-s -w" -o /bin/auth ./cmd/auth

# --- Etapa 2: Imagen Final Ligera ---
FROM alpine:3.23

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
