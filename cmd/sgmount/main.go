package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rapejim/sgmount/internal/cache"
	"github.com/rapejim/sgmount/internal/config"
	fusefs "github.com/rapejim/sgmount/internal/fuse"
	"github.com/rapejim/sgmount/internal/model"
	"github.com/rapejim/sgmount/internal/telegram"
)

func main() {
	// 1. Configurar Logger Estructurado
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	slog.Info("Iniciando sgmount (Telegram Supergroup FUSE Mount)...")

	// 2. Cargar Configuración desde Entorno
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("Fallo crítico cargando configuración", "err", err)
		os.Exit(1)
	}

	// 3. Inicializar Almacén de Metadatos y Caché LRU de Chunks
	metaStore := cache.NewMetadataStore(cfg.CacheDir)
	if err := metaStore.LoadFromDisk(); err != nil {
		slog.Warn("No se pudo cargar la caché de metadatos previa", "err", err)
	}
	cachedTopics := len(metaStore.GetTopics())
	chunkCache := cache.NewMemoryChunkCache(cfg.CacheSizeMB)
	if cachedTopics > 0 {
		slog.Info("Se reutilizarán los metadatos locales al iniciar", "temas_con_contenido", cachedTopics)
	} else {
		slog.Info("No hay temas en caché; el montaje se actualizará al completar la primera sincronización")
	}

	// Montar antes de conectar y sincronizar con Telegram. Si hay caché, FUSE
	// sirve ese estado mientras la actualización de red se ejecuta en segundo plano.
	tgClient := telegram.NewClient(cfg)
	rootNode := fusefs.NewRootNode(
		metaStore,
		chunkCache,
		cfg.ChunkSize,
		cfg.PrefetchChunks,
		tgClient.FetchChunk,
	)
	server, err := fusefs.Mount(cfg.MountPath, rootNode)
	if err != nil {
		slog.Error("Fallo al montar FUSE", "mount_path", cfg.MountPath, "err", err)
		os.Exit(1)
	}
	defer func() {
		slog.Info("Desmontando FUSE...")
		_ = server.Unmount()
	}()

	// 4. Inicializar Cliente Telegram MTProto
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Manejo de señales de terminación para desmontaje limpio
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	// Iniciar conexión Telegram en una goroutine
	readyChan := make(chan struct{})
	go func() {
		err := tgClient.Start(ctx, func(clientCtx context.Context) error {
			close(readyChan)
			<-clientCtx.Done()
			return nil
		})
		if err != nil && ctx.Err() == nil {
			slog.Error("Error en conexión MTProto de Telegram", "err", err)
			cancel()
		}
	}()

	slog.Info("Esperando conexión y autenticación con Telegram...")
	select {
	case <-readyChan:
		slog.Info("Conexión con Telegram lista")
	case <-ctx.Done():
		slog.Error("Se canceló la conexión con Telegram antes de estar lista")
		return
	case <-time.After(30 * time.Second):
		slog.Error("Tiempo de espera agotado conectando con Telegram")
		return
	case <-sigChan:
		slog.Info("Interrupción recibida antes de conectar")
		return
	}

	// 5. Sincronización inicial y polling en segundo plano. El montaje ya está
	// disponible, por lo que los datos de caché no esperan a este trabajo.
	var syncWG sync.WaitGroup
	syncWG.Add(1)
	go func() {
		defer syncWG.Done()
		slog.Info("Ejecutando sincronización inicial de temas y archivos...")
		if err := syncTelegramData(ctx, tgClient, metaStore); err != nil && ctx.Err() == nil {
			slog.Warn("Error durante sincronización inicial", "err", err)
		}

		pollTimer := time.NewTimer(cfg.PollInterval)
		defer pollTimer.Stop()
		for {
			select {
			case <-pollTimer.C:
				slog.Info("Ejecutando polling periódico de actualización...", "interval", cfg.PollInterval)
				if err := syncTelegramData(ctx, tgClient, metaStore); err != nil {
					slog.Error("Error en sincronización periódica", "err", err)
				}
				// El siguiente ciclo se programa al terminar la sincronización para
				// evitar que un tick acumulado durante un FLOOD_WAIT la reinicie enseguida.
				pollTimer.Reset(cfg.PollInterval)
			case <-ctx.Done():
				return
			}
		}
	}()

	slog.Info("sgmount en funcionamiento. Presione Ctrl+C o envíe SIGTERM para detener.")

	// Esperar señal de terminación o error
	select {
	case sig := <-sigChan:
		slog.Info("Señal recibida, cerrando limpiamente...", "signal", sig.String())
	case <-ctx.Done():
		slog.Info("Contexto finalizado")
	}

	cancel()
	syncWG.Wait()

	// Guardar estado final de metadatos a disco
	_ = metaStore.SaveToDisk()
	slog.Info("sgmount finalizado correctamente.")
}

func syncTelegramData(ctx context.Context, client *telegram.Client, store *cache.MetadataStore) error {
	topics, err := client.FetchTopics(ctx)
	if err != nil {
		return fmt.Errorf("fallo obteniendo temas: %w", err)
	}

	slog.Info("Temas descubiertos en Telegram", "total_candidatos", len(topics))

	validTopics := make([]*model.Topic, 0)
	topicFilesMap := make(map[int][]*model.FileItem)
	var totalFiles int
	slog.Info("Iniciando procesamiento de temas", "total_temas", len(topics))

	for i, t := range topics {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		slog.Info("Procesando tema", "tema_numero", i+1, "total_temas", len(topics), "topic_id", t.ID, "title", t.Title)

		var files []*model.FileItem
		for {
			files, err = client.FetchFilesInTopic(ctx, t.ID, t.Title)
			if err == nil {
				break
			}
			wait, isFloodWait := telegram.FloodWaitDuration(err)
			if !isFloodWait {
				slog.Warn("Fallo obteniendo archivos del tema", "topic_id", t.ID, "title", t.Title, "err", err)
				break
			}
			wait += 5 * time.Second
			slog.Warn("Telegram FLOOD_WAIT recibido; se reintentará el mismo tema", "topic_id", t.ID, "title", t.Title, "espera", wait)
			select {
			case <-time.After(wait):
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		if err != nil {
			continue
		}

		if len(files) > 0 {
			validTopics = append(validTopics, t)
			topicFilesMap[t.ID] = files
			totalFiles += len(files)
			slog.Debug("Tema sincronizado con archivos compatibles", "topic", t.Title, "ficheros", len(files))
		} else {
			slog.Debug("Tema omitido por no contener archivos compatibles con el filtro", "topic", t.Title, "id", t.ID)
		}

		// Pausa de cortesía para evitar saturar rate limits de Telegram
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Actualización atómica: solo temas con al menos un archivo compatible
	store.SyncState(validTopics, topicFilesMap)
	slog.Info("Sincronización completada exitosamente", "temas_con_contenido", len(validTopics), "total_archivos", totalFiles)
	_ = store.SaveToDisk()
	return nil
}
