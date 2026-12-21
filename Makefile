.PHONY: all build test vuln lint secrets tidy-check clean auth docker-build up down logs help

all: build

# Versión fijada de govulncheck. Se ejecuta con el mismo toolchain que
# elige go.mod (directiva toolchain): un govulncheck compilado con un Go más
# antiguo no puede analizar el módulo.
GOVULNCHECK_VERSION := v1.10.0

# Análisis estático y escaneo de secretos, con versiones fijadas.
# Igual que govulncheck, se ejecutan con el toolchain de go.mod.
STATICCHECK_VERSION := v0.8.2
GOSEC_VERSION := v2.30.0
GITLEAKS_VERSION := v8.30.1
# G115 (conversiones de enteros) se excluye: son IDs y tamaños de Telegram
# convertidos a inodos y atributos FUSE, siempre positivos. El resto de
# excepciones se justifican en el código con #nosec.
GOSEC_EXCLUDE := G115

help:
	@echo "Comandos disponibles:"
	@echo "  make build         - Compila los binarios locales de sgmount y auth"
	@echo "  make test          - Ejecuta los tests unitarios"
	@echo "  make vuln          - Busca vulnerabilidades conocidas alcanzables (govulncheck)"
	@echo "  make lint          - Análisis estático (go vet, staticcheck y gosec)"
	@echo "  make secrets       - Busca secretos en todo el historial de git (gitleaks)"
	@echo "  make tidy-check    - Comprueba que go.mod/go.sum están ordenados y verificados"
	@echo "  make auth          - Genera la sesión de usuario en ./telegram_session (0600)"
	@echo "  make docker-build  - Construye la imagen Docker local"
	@echo "  make up            - Inicia los servicios con docker-compose"
	@echo "  make down          - Detiene los servicios"
	@echo "  make logs          - Muestra los logs en tiempo real de sgmount"
	@echo "  make clean         - Limpia binarios generados"

# Versión que muestra sgmount (sgmount version y log de arranque).
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	go build -ldflags="-X main.version=$(VERSION)" -o bin/sgmount ./cmd/sgmount
	go build -o bin/auth ./cmd/auth

test:
	go test -v -race ./...

vuln:
	GOTOOLCHAIN=$$(go env GOVERSION) go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

lint:
	go vet ./...
	GOTOOLCHAIN=$$(go env GOVERSION) go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...
	GOTOOLCHAIN=$$(go env GOVERSION) go run github.com/securego/gosec/v2/cmd/gosec@$(GOSEC_VERSION) -quiet -exclude=$(GOSEC_EXCLUDE) ./...

# Requiere el historial completo (en la CI, checkout con fetch-depth: 0).
# Los valores de ejemplo permitidos están en .gitleaks.toml.
secrets:
	GOTOOLCHAIN=$$(go env GOVERSION) go run github.com/zricethezav/gitleaks/v8@$(GITLEAKS_VERSION) git --no-banner --redact --config .gitleaks.toml .

# Falla si go.mod/go.sum no están ordenados (go mod tidy cambiaría algo) o si
# las dependencias descargadas no coinciden con go.sum. El Dockerfile
# no ejecuta tidy: lo que se compila es exactamente lo revisado en el repo.
tidy-check:
	go mod tidy -diff
	go mod verify

auth:
	go run ./cmd/auth

docker-build:
	docker build -t sgmount:local .

up:
	docker compose up -d

down:
	docker compose down

logs:
	docker compose logs -f sgmount

clean:
	rm -rf bin/
