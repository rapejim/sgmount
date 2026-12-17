package main

import (
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	fusefs "github.com/rapejim/sgmount/internal/fuse"
)

// Supervisión del montaje (SGM-021).
//
// Si sgmount cae (pánico, OOM, kill -9) sin desmontar, el montaje queda
// colgado en el host y Docker ya no puede arrancar el contenedor: comprueba la
// ruta del bind mount y falla con "transport endpoint is not connected". Como
// PID 1 del contenedor, sgmount se relanza a sí mismo como hijo y, cuando el
// hijo termina, desmonta lo que haya quedado antes de salir. Así el reinicio
// automático del contenedor funciona.
//
// El supervisor no lee la configuración ni los secretos: solo reenvía señales,
// espera al hijo y desmonta MOUNT_PATH si hace falta.

// workerEnv marca el proceso hijo, para que no vuelva a supervisar.
const workerEnv = "SGMOUNT_WORKER"

// superviseIfInit lanza y vigila el proceso hijo cuando sgmount es el PID 1.
// Devuelve supervised=false si el proceso actual debe hacer el trabajo.
func superviseIfInit() (code int, supervised bool) {
	if os.Getpid() != 1 || os.Getenv(workerEnv) == "1" {
		return 0, false
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	exe, err := os.Executable()
	if err != nil {
		logger.Warn("Sin supervisor: no se encontró el ejecutable; se continúa en un solo proceso", "err", err)
		return 0, false
	}
	cmd := exec.Command(exe, os.Args[1:]...) // #nosec G204 G702 -- relanza el propio binario con sus mismos argumentos
	cmd.Env = append(os.Environ(), workerEnv+"=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	// Las señales de parada (docker stop) se reenvían al hijo, que desmonta
	// limpiamente. Se registran antes de lanzarlo para no perder ninguna.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	if err := cmd.Start(); err != nil {
		signal.Stop(sigs)
		logger.Warn("Sin supervisor: no se pudo lanzar el proceso hijo; se continúa en un solo proceso", "err", err)
		return 0, false
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var waitErr error
	for running := true; running; {
		select {
		case sig := <-sigs:
			_ = cmd.Process.Signal(sig)
		case waitErr = <-done:
			running = false
		}
	}
	signal.Stop(sigs)

	code = exitCode(waitErr)
	mountPath := os.Getenv("MOUNT_PATH")
	if strings.TrimSpace(mountPath) == "" {
		mountPath = "/mnt/telegram"
	}
	if fusefs.IsMounted(mountPath) {
		logger.Warn("El proceso terminó sin desmontar FUSE; se desmonta para que el contenedor pueda reiniciarse",
			"mount_path", mountPath, "exit_code", code)
		if err := fusefs.LazyUnmount(mountPath); err != nil {
			logger.Error("No se pudo desmontar FUSE; puede quedar colgado en el host", "mount_path", mountPath, "err", err)
		}
		if code == 0 {
			code = 1
		}
	}
	reapOrphans()
	return code, true
}

// exitCode traduce el resultado de Wait al código de salida del contenedor,
// con la convención 128+señal si el hijo murió por una señal.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exitErr.ExitCode()
	}
	return 1
}

// reapOrphans recoge los procesos huérfanos que el PID 1 hereda (p. ej. un
// fusermount3 del hijo) para no dejar zombis al salir.
func reapOrphans() {
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		var ws syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &ws, syscall.WNOHANG, nil)
		if err != nil || pid == 0 {
			return
		}
	}
}
