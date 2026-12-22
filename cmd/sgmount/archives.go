package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/splitzip"
	"github.com/rapejim/sgmount/internal/telegram"
)

const (
	// archivesPerSave es cada cuántos zips analizados se guarda el progreso.
	archivesPerSave = 25
	// archiveMaxFailures detiene el análisis hasta el siguiente ciclo tras
	// tantos fallos de descarga seguidos.
	archiveMaxFailures = 3
)

// archivePause separa el análisis de un zip del siguiente: usa la misma cuenta
// que las lecturas y no debe agotar su límite de peticiones.
var archivePause = 500 * time.Millisecond

// syncLibrary sincroniza el índice con Telegram y después analiza los zips
// partidos nuevos.
func syncLibrary(ctx context.Context, client *telegram.Client, store *cache.MetadataStore, cfg *config.Config) error {
	if err := syncTelegramData(ctx, client, store, cfg.ContentType); err != nil {
		return err
	}
	if !cfg.SplitArchivesEnabled() {
		return nil
	}
	return indexArchives(ctx, store, client.FetchChunk)
}

// indexArchives analiza los zips partidos que aún no tienen análisis guardado y
// los publica según termina cada uno. Los que fallan por la descarga se
// reintentan en el siguiente ciclo.
func indexArchives(ctx context.Context, store *cache.MetadataStore, fetch splitzip.Fetcher) error {
	store.PruneArchives()
	var pending []splitzip.Set
	for _, set := range store.ArchiveSets() {
		if !store.HasArchive(set.Key()) {
			pending = append(pending, set)
		}
	}
	if len(pending) == 0 {
		return nil
	}

	started := time.Now()
	slog.Info("Analizando zips partidos nuevos", "zips", len(pending))
	done, failures := 0, 0
	for i, set := range pending {
		if i > 0 {
			select {
			case <-time.After(archivePause):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		archive, err := splitzip.Analyze(ctx, set, fetch)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failures++
			slog.Warn("No se pudo leer el índice de un zip partido; se reintentará en el próximo ciclo", "zip", set.Name, "err", err)
			if failures >= archiveMaxFailures || errors.Is(err, floodwait.ErrExceeded) {
				break
			}
			continue
		}
		failures = 0
		if archive.Reason != "" {
			slog.Warn("Zip partido con contenido que no se puede mostrar", "zip", set.Name, "motivo", archive.Reason)
		}
		store.AddArchive(archive)
		done++
		if done%archivesPerSave == 0 {
			if err := store.SaveToDisk(); err != nil {
				return err
			}
			slog.Info("Análisis de zips partidos en curso", "analizados", done, "total", len(pending))
		}
	}
	slog.Info("Análisis de zips partidos terminado", "analizados", done, "pendientes", len(pending)-done, "duration", time.Since(started).Round(time.Second))
	return store.SaveToDisk()
}
