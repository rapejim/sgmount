package config

import (
	"os"
	"strings"
)

// DefaultMountPath es el punto de montaje por defecto: una subcarpeta de
// /mnt/host, donde se enlaza la carpeta padre del host. Así, si el contenedor
// muere sin desmontar (docker kill), Docker no comprueba la ruta colgada al
// arrancar y sgmount la desmonta él mismo.
const DefaultMountPath = "/mnt/host/media"

// ResolveMountPath devuelve el punto de montaje: MOUNT_PATH si está definida
// o, si no, DefaultMountPath. Lo usan también el supervisor y el healthcheck,
// que no cargan la configuración completa.
func ResolveMountPath() string {
	if value := strings.TrimSpace(os.Getenv("MOUNT_PATH")); value != "" {
		return value
	}
	return DefaultMountPath
}
