package config

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// Puntos de montaje dentro del contenedor.
const (
	// DefaultMountPath es el punto de montaje por defecto: una subcarpeta de
	// /mnt/host, donde se enlaza la carpeta padre del host. Así, si el
	// contenedor muere sin desmontar (docker kill), Docker no comprueba la
	// ruta colgada al arrancar y sgmount la desmonta él mismo (SGM-021).
	DefaultMountPath = "/mnt/host/media"
	// LegacyMountPath es el punto de montaje por defecto hasta v0.12.
	LegacyMountPath = "/mnt/telegram"
)

// mountinfoPath es el fichero con los montajes del proceso (variable en tests).
var mountinfoPath = "/proc/self/mountinfo"

// ResolveMountPath devuelve el punto de montaje: MOUNT_PATH si está definida.
// Si no, DefaultMountPath, salvo que LegacyMountPath esté enlazada desde el
// host (una instalación anterior sin MOUNT_PATH que aún no se ha migrado):
// entonces se sigue usando LegacyMountPath y legacy es true, para no dejar a
// Plex sin biblioteca tras actualizar.
func ResolveMountPath() (path string, legacy bool) {
	if value := strings.TrimSpace(os.Getenv("MOUNT_PATH")); value != "" {
		return value, false
	}
	if isMountPoint(LegacyMountPath) {
		return LegacyMountPath, true
	}
	return DefaultMountPath, false
}

// isMountPoint indica si path es un punto de montaje según mountinfo.
func isMountPoint(path string) bool {
	f, err := os.Open(mountinfoPath)
	if err != nil {
		return false
	}
	defer f.Close()
	path = filepath.Clean(path)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 5 && unescapeMountinfo(fields[4]) == path {
			return true
		}
	}
	return false
}

// unescapeMountinfo deshace los escapes octales (\040, …) de mountinfo.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			c := 0
			ok := true
			for _, d := range s[i+1 : i+4] {
				if d < '0' || d > '7' {
					ok = false
					break
				}
				c = c*8 + int(d-'0')
			}
			if ok && c < 256 {
				b.WriteByte(byte(c))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
