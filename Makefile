.PHONY: all build test vuln tidy-check clean auth docker-build up down logs help

all: build

# Versión fijada de govulncheck (SGM-005). Se ejecuta con el mismo toolchain que
# elige go.mod (directiva toolchain): un govulncheck compilado con un Go más
# antiguo no puede analizar el módulo.
GOVULNCHECK_VERSION := v1.10.0

help:
	@echo "Comandos disponibles:"
	@echo "  make build         - Compila los binarios locales de sgmount y auth"
	@echo "  make test          - Ejecuta los tests unitarios"
	@echo "  make vuln          - Busca vulnerabilidades conocidas alcanzables (govulncheck)"
	@echo "  make tidy-check    - Comprueba que go.mod/go.sum están ordenados y verificados"
	@echo "  make auth          - Genera la sesión de usuario en ./telegram_session (0600)"
	@echo "  make docker-build  - Construye la imagen Docker local"
	@echo "  make up            - Inicia los servicios con docker-compose"
	@echo "  make down          - Detiene los servicios"
	@echo "  make logs          - Muestra los logs en tiempo real de sgmount"
	@echo "  make clean         - Limpia binarios generados"

build:
	go build -o bin/sgmount ./cmd/sgmount
	go build -o bin/auth ./cmd/auth

test:
	go test -v -race ./...

vuln:
	GOTOOLCHAIN=$$(go env GOVERSION) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# Falla si go.mod/go.sum no están ordenados (go mod tidy cambiaría algo) o si
# las dependencias descargadas no coinciden con go.sum (SGM-006). El Dockerfile
# no ejecuta tidy: lo que se compila es exactamente lo revisado en el repo.
tidy-check:
	go mod tidy -diff
	go mod verify

auth:
	go run ./cmd/auth

docker-build:
	docker compose build

up:
	docker compose up -d

down:
	docker compose down

logs:
	docker compose logs -f sgmount

clean:
	rm -rf bin/
