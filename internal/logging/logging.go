// Package logging define los niveles de log de sgmount y crea su logger.
//
// Además de los niveles de slog hay uno propio, VERBOSE, por debajo de DEBUG:
//
//   - DEBUG: una línea por operación con coste (petición a Telegram, apertura o
//     listado, fallo), suficiente para diagnosticar con el servicio en uso.
//   - VERBOSE: el detalle de cada lectura, búsqueda y consulta a la caché.
//     Son cientos de líneas por segundo durante una reproducción.
package logging

import (
	"context"
	"io"
	"log/slog"
)

// LevelVerbose es el nivel más detallado, por debajo de slog.LevelDebug.
const LevelVerbose = slog.LevelDebug - 4

// Level devuelve el nivel mínimo que se registra. verbose incluye debug.
func Level(debug, verbose bool) slog.Level {
	switch {
	case verbose:
		return LevelVerbose
	case debug:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

// New crea un logger de texto que escribe en w a partir de level.
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: nameVerbose}))
}

// nameVerbose escribe level=VERBOSE en lugar de level=DEBUG-4.
func nameVerbose(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && a.Key == slog.LevelKey {
		if level, ok := a.Value.Any().(slog.Level); ok && level == LevelVerbose {
			a.Value = slog.StringValue("VERBOSE")
		}
	}
	return a
}

// Verbose registra msg en nivel VERBOSE con el logger por defecto.
func Verbose(msg string, args ...any) {
	slog.Log(context.Background(), LevelVerbose, msg, args...)
}
