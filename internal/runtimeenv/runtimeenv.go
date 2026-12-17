// Package runtimeenv agrupa comprobaciones del entorno de ejecución del
// contenedor (SGM-007): permisos de las carpetas que sgmount necesita escribir
// y ajuste del límite de memoria de Go al límite del contenedor.
package runtimeenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
)

// wOK es el modo de access(2) para comprobar permiso de escritura.
const wOK = 0x2

// PermissionHint devuelve el texto que explica cómo dar acceso a path al
// usuario con el que corre el proceso. El contenedor no es root (SGM-007), así
// que las carpetas y ficheros del host deben pertenecer a su UID/GID.
func PermissionHint(path string) string {
	uid, gid := os.Getuid(), os.Getgid()
	return fmt.Sprintf("el proceso corre como uid=%d gid=%d; en el host, ejecuta: chown %d:%d <ruta del host que se monta en %s>", uid, gid, uid, gid, path)
}

// CheckWritableDir comprueba que path existe, es un directorio y el proceso
// puede escribir en él. what describe la carpeta en el mensaje de error.
func CheckWritableDir(what, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("la carpeta de %s %s no existe", what, path)
		}
		if errors.Is(err, fs.ErrPermission) {
			return fmt.Errorf("sin acceso a la carpeta de %s %s: %s", what, path, PermissionHint(path))
		}
		return fmt.Errorf("no se pudo comprobar la carpeta de %s %s: %w", what, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%s (%s) no es un directorio", path, what)
	}
	if err := syscall.Access(path, wOK); err != nil {
		if errors.Is(err, syscall.EROFS) {
			// Un volumen en solo lectura: el chown no lo arregla. fusermount3
			// exige escritura en el punto de montaje cuando no se es root.
			return fmt.Errorf("la carpeta de %s %s está montada en solo lectura; móntala en lectura/escritura (Unraid: Access Mode \"Read/Write - Shared\" en la carpeta de montaje; compose: sin :ro)", what, path)
		}
		return fmt.Errorf("sin permiso de escritura en la carpeta de %s %s: %s", what, path, PermissionHint(path))
	}
	return nil
}

// Rutas de los ficheros de cgroup con el límite de memoria del contenedor.
var (
	cgroupV2MemoryMax = "/sys/fs/cgroup/memory.max"
	cgroupV1MemoryMax = "/sys/fs/cgroup/memory/memory.limit_in_bytes"
)

// memoryLimitShare es la fracción del límite del contenedor que se fija como
// límite blando de Go: el resto queda para memoria fuera del heap (pilas,
// buffers de FUSE y del runtime).
const memoryLimitShare = 0.8

// unlimitedV1 se usa para descartar el "sin límite" de cgroup v1, que es un
// número enorme cercano a math.MaxInt64 en lugar de "max".
const unlimitedV1 = int64(1) << 60

// containerMemoryLimit devuelve el límite de memoria del contenedor en bytes,
// o 0 si no hay límite o no se puede leer.
func containerMemoryLimit() int64 {
	for _, path := range []string{cgroupV2MemoryMax, cgroupV1MemoryMax} {
		data, err := os.ReadFile(path) // #nosec G304 -- rutas fijas de cgroup
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(data))
		if raw == "" || raw == "max" {
			return 0
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || n >= unlimitedV1 {
			return 0
		}
		return n
	}
	return 0
}

// ApplyMemoryLimit fija el límite blando de memoria de Go al 80 % del límite
// del contenedor, salvo que GOMEMLIMIT ya esté definido. Así el recolector
// libera memoria antes de que el kernel mate el proceso por OOM, y solo hay
// que configurar un valor (el límite del contenedor). Devuelve el límite
// aplicado en bytes, o 0 si no se cambió nada.
func ApplyMemoryLimit() int64 {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" {
		return 0
	}
	limit := containerMemoryLimit()
	if limit == 0 {
		return 0
	}
	soft := int64(float64(limit) * memoryLimitShare)
	debug.SetMemoryLimit(soft)
	return soft
}
