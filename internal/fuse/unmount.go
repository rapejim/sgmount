package fuse

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// Recuperación de montajes colgados (SGM-021).
//
// Si el proceso termina sin desmontar (caída, kill -9, OOM) o el desmontaje
// falla porque Plex tiene ficheros abiertos, el montaje queda en el host como
// "Transport endpoint is not connected". Docker no arranca un contenedor cuyo
// bind mount apunta a una ruta así, de modo que el servicio no se recupera
// solo. Estas funciones evitan dejarlo colgado y lo limpian cuando se puede.

// fsType es el tipo con el que aparece el montaje en /proc/self/mountinfo.
const fsType = "fuse.sgmount"

// IsStale indica si path es un montaje FUSE cuyo proceso ya no existe.
func IsStale(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, syscall.ENOTCONN)
}

// IsMounted indica si hay un montaje de sgmount en path, según
// /proc/self/mountinfo.
func IsMounted(path string) bool {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	return mountedIn(bufio.NewScanner(f), filepath.Clean(path))
}

// mountedIn busca en líneas con formato mountinfo un montaje fuse.sgmount en
// path. Formato: "id padre mayor:menor raíz punto opciones [campos] - tipo ...".
func mountedIn(sc *bufio.Scanner, path string) bool {
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 5 || unescapeMountinfo(fields[4]) != path {
			continue
		}
		for i := 5; i+1 < len(fields); i++ {
			if fields[i] == "-" {
				if fields[i+1] == fsType {
					return true
				}
				break
			}
		}
	}
	return false
}

// unescapeMountinfo deshace los escapes octales (\040 para el espacio, etc.)
// del kernel en las rutas de mountinfo.
func unescapeMountinfo(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			var c byte
			if _, err := fmt.Sscanf(s[i+1:i+4], "%03o", &c); err == nil {
				b.WriteByte(c)
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// LazyUnmount desmonta path de forma perezosa: lo quita del árbol de montajes
// aunque haya ficheros abiertos, que siguen funcionando hasta que se cierran.
// Con propagación rshared el desmontaje llega también al host.
func LazyUnmount(path string) error {
	// Como root (fuera de contenedor) basta la llamada al sistema.
	if err := syscall.Unmount(path, syscall.MNT_DETACH); err == nil {
		return nil
	}
	bin, err := exec.LookPath("fusermount3")
	if err != nil {
		if bin, err = exec.LookPath("fusermount"); err != nil {
			return fmt.Errorf("no se encontró fusermount3 para desmontar %s: %w", path, err)
		}
	}
	out, err := exec.Command(bin, "-u", "-z", path).CombinedOutput() // #nosec G204 -- fusermount3 con argumentos separados, sin shell
	if err != nil {
		return fmt.Errorf("%s -u -z %s: %w: %s", bin, path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// RecoverStale limpia un montaje colgado en path antes de montar. Devuelve
// true si había uno y se desmontó.
func RecoverStale(path string) (bool, error) {
	if !IsStale(path) {
		return false, nil
	}
	slog.Warn("El punto de montaje está colgado de una ejecución anterior; se desmonta", "mount_path", path)
	if err := LazyUnmount(path); err != nil {
		return true, err
	}
	if _, err := os.Stat(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return true, fmt.Errorf("el punto de montaje %s sigue inaccesible tras desmontarlo: %w", path, err)
	}
	return true, nil
}

// Unmount desmonta el servidor al terminar. Si el desmontaje normal falla
// (normalmente porque hay ficheros abiertos, p. ej. por Plex), recurre al
// desmontaje perezoso para no dejar el montaje colgado en el host.
func Unmount(server *fuse.Server, path string) {
	err := server.Unmount()
	if err == nil {
		return
	}
	slog.Warn("No se pudo desmontar FUSE (¿ficheros abiertos?); desmontaje perezoso", "mount_path", path, "err", err)
	if err := LazyUnmount(path); err != nil {
		slog.Error("No se pudo desmontar FUSE; el montaje puede quedar colgado en el host", "mount_path", path, "err", err)
	}
}
