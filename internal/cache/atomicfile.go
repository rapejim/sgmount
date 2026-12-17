package cache

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
)

// Ficheros de caché (SGM-011). metadata.json y search_progress.json contienen
// access_hash, file_reference e IDs de mensaje del grupo: solo debe leerlos el
// usuario del proceso. Se escriben de forma atómica y duradera para que un corte
// de luz no deje un fichero vacío o truncado.

const (
	cacheDirMode  os.FileMode = 0o700
	cacheFileMode os.FileMode = 0o600
)

// maxCacheFileSize limita lo que se lee de un fichero de caché. Una biblioteca
// de 100 000 ficheros ocupa unos 40 MB de metadata.json. Variable para los tests.
var maxCacheFileSize int64 = 512 << 20

// prepareCacheDir crea dir con permisos 0700 o los corrige si ya existe con
// otros más abiertos, junto con los de los ficheros de caché que contiene.
func prepareCacheDir(dir string) {
	if err := os.MkdirAll(dir, cacheDirMode); err != nil {
		slog.Warn("No se pudo crear la carpeta de caché", "dir", dir, "err", err)
		return
	}
	tightenMode(dir, cacheDirMode)
	for _, name := range []string{metadataFileName, searchCheckpointName} {
		tightenMode(filepath.Join(dir, name), cacheFileMode)
		// Temporales de versiones anteriores (0644) o de una escritura
		// interrumpida.
		_ = os.Remove(filepath.Join(dir, name+".tmp"))
		if stale, err := filepath.Glob(filepath.Join(dir, name+".*.tmp")); err == nil {
			for _, path := range stale {
				_ = os.Remove(path)
			}
		}
	}
}

// tightenMode quita a path los permisos que excedan mode.
func tightenMode(path string, mode os.FileMode) {
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	if info.Mode().Perm()&^mode == 0 {
		return
	}
	if err := os.Chmod(path, mode); err != nil {
		slog.Warn("No se pudieron restringir los permisos de la caché", "path", path, "err", err)
	}
}

// writeFileAtomic escribe data en path con permisos 0600: fichero temporal en
// la misma carpeta, fsync, rename y fsync de la carpeta.
func writeFileAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmpName)
		}
	}()
	if err = tmp.Chmod(cacheFileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmpName, path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir) // #nosec G304 -- directorio de caché (CACHE_DIR)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, os.ErrInvalid) {
		return err
	}
	return nil
}

// readCacheFile lee path con un límite de tamaño. Devuelve os.ErrNotExist si
// no existe.
func readCacheFile(path string) ([]byte, error) {
	f, err := os.Open(path) // #nosec G304 -- fichero dentro de CACHE_DIR
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > maxCacheFileSize {
		return nil, fmt.Errorf("%s supera el tamaño máximo de %d MiB", path, maxCacheFileSize>>20)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxCacheFileSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxCacheFileSize {
		return nil, fmt.Errorf("%s supera el tamaño máximo de %d MiB", path, maxCacheFileSize>>20)
	}
	return data, nil
}
