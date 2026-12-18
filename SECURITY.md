# Política de seguridad

## Versiones con soporte

Solo la última versión publicada (`vX.Y.Z`, imagen `latest`) recibe correcciones de seguridad. La rama `develop` (imagen `develop`) es la de pruebas.

| Versión | Soporte |
| --- | --- |
| Última `vX.Y.Z` | ✅ |
| Anteriores | ❌ Actualiza a la última |

## Cómo informar de una vulnerabilidad

**No abras un issue público** ni publiques detalles hasta que haya una versión corregida.

Usa el aviso privado de GitHub: pestaña **Security → Report a vulnerability** de este repositorio. Incluye, si puedes:

- La versión o el commit afectado.
- Los pasos para reproducirlo y el impacto (qué puede hacer un atacante y desde dónde).
- Una propuesta de corrección, si la tienes.

**Nunca incluyas** sesiones de Telegram (`TELEGRAM_STRING_SESSION`), tokens de bots, `api_hash` ni logs sin revisar: si se han filtrado, revócalos primero (cerrar la sesión desde Telegram, `/revoke` en @BotFather).

El mantenedor (`rapejim`) responderá en cuanto pueda. Cuando haya corrección se publicará una versión nueva y, si procede, un aviso de seguridad.

## Controles automáticos

Se ejecutan en cada push y en cada pull request (`.github/workflows/ci.yml`). Si alguno falla, no se publica la imagen.

| Control | Comando | Qué comprueba |
| --- | --- | --- |
| Dependencias ordenadas y verificadas | `make tidy-check` | `go.mod`/`go.sum` coinciden con lo revisado (`go mod tidy -diff`, `go mod verify`). |
| Tests con detector de carreras | `make test` | `go test -race ./...` |
| Vulnerabilidades conocidas | `make vuln` | `govulncheck`: vulnerabilidades alcanzables en el código, las dependencias y la biblioteca estándar. |
| Análisis estático | `make lint` | `go vet`, `staticcheck` y `gosec`. Las excepciones de `gosec` se justifican en el código con `#nosec`; `G115` (conversiones de enteros) se excluye en el `Makefile`. |
| Secretos en el historial | `make secrets` | `gitleaks` sobre todos los commits. Los valores de ejemplo permitidos están en `.gitleaks.toml`. |
| Actualizaciones | Dependabot | Módulos Go, imágenes base del `Dockerfile` y acciones de GitHub (`.github/dependabot.yml`). |

Además, las acciones de GitHub están fijadas por SHA, el token del workflow es de solo lectura salvo en el job de publicación, y las imágenes se firman con cosign (keyless) e incluyen SBOM y procedencia.

## Ajustes del repositorio en GitHub

Mientras el repositorio sea privado en el plan gratuito, GitHub no permite protección de ramas, reglas de tags, *secret scanning* ni el aviso privado de vulnerabilidades. Por eso el escaneo de secretos se hace con `gitleaks` en la CI y la publicación de releases comprueba en el propio workflow que el tag apunta a un commit de `main`.

Al hacerlo público, activa en **Settings**:

- **Code security → Private vulnerability reporting** (canal de reporte de esta política).
- **Code security → Secret scanning** y **Push protection**.
- **Code security → CodeQL analysis** (*Default setup*).
- **Rules → Rulesets** para `main` y `develop`: pull request obligatoria, el check `ci` obligatorio y sin force-push ni borrado.
- Un ruleset de tags `v*` que solo permita crearlos al propietario.
