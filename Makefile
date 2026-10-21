.PHONY: all build test clean auth docker-build up down logs help

all: build

help:
	@echo "Comandos disponibles:"
	@echo "  make build         - Compila los binarios locales de sgmount y auth"
	@echo "  make test          - Ejecuta los tests unitarios"
	@echo "  make auth          - Ejecuta la herramienta interactiva para generar TELEGRAM_STRING_SESSION"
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
