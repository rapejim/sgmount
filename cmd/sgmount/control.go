package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/rapejim/sgmount/internal/config"
)

// controlTimeout acota cada conversación por el socket de control.
const controlTimeout = 5 * time.Second

// controlSocketPath es el socket por el que «sgmount resync» habla con el
// proceso en marcha. Está en la carpeta temporal y no en la de caché porque no
// todos los sistemas de ficheros de red o de Unraid admiten sockets. Depende de
// MOUNT_PATH para que varias instancias en un mismo equipo no se mezclen.
func controlSocketPath() string {
	sum := sha256.Sum256([]byte(config.ResolveMountPath()))
	return filepath.Join(os.TempDir(), fmt.Sprintf("sgmount-%x.sock", sum[:6]))
}

// serveControl atiende las peticiones de «sgmount resync» hasta que se llama a
// stop. Sin socket, sgmount funciona igual pero la orden no está disponible.
func serveControl(requestFull func() (queued bool)) (stop func()) {
	path := controlSocketPath()
	// Un cierre brusco deja el socket anterior en su sitio.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		slog.Warn("La orden «sgmount resync» no estará disponible", "err", err)
		return func() {}
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		slog.Warn("La orden «sgmount resync» no estará disponible", "err", err)
		return func() {}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		slog.Warn("La orden «sgmount resync» no estará disponible", "err", err)
		_ = listener.Close()
		return func() {}
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(time.Second)
				continue
			}
			_ = conn.SetDeadline(time.Now().Add(controlTimeout))
			answer := "Búsqueda completa iniciada."
			if requestFull() {
				answer = "Búsqueda completa en cola: empezará cuando termine la sincronización en curso."
			}
			_, _ = fmt.Fprintln(conn, answer)
			_ = conn.Close()
		}
	}()
	return func() { _ = listener.Close() }
}

// resync es la orden «sgmount resync»: pide una búsqueda completa al proceso en
// marcha y muestra su respuesta.
func resync() int {
	conn, err := net.DialTimeout("unix", controlSocketPath(), controlTimeout)
	if err != nil {
		if os.IsPermission(err) {
			fmt.Fprintln(os.Stderr, "Sin permiso: ejecuta la orden con el mismo usuario que sgmount.")
		} else {
			fmt.Fprintln(os.Stderr, "sgmount no está en marcha o aún no ha conectado con Telegram.")
		}
		return 1
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(controlTimeout))
	answer, err := io.ReadAll(conn)
	if err != nil || len(answer) == 0 {
		fmt.Fprintln(os.Stderr, "sgmount no ha respondido; mira sus logs.")
		return 1
	}
	fmt.Print(string(answer))
	fmt.Println("El progreso se ve en los logs de sgmount.")
	return 0
}
