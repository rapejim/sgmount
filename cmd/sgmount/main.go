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
	// 1. Cargar Configuración desde Entorno
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("Fallo crítico cargando configuración", "err", err)
		os.Exit(1)
	}

	// 2. Configurar Logger Estructurado
	logLevel := slog.LevelInfo
	if cfg.DebugLogs {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	slog.SetDefault(logger)
	slog.Info("Iniciando sgmount (Telegram Supergroup FUSE Mount)...", "debug_logs", cfg.DebugLogs)

	// 3. Inicializar Almacén de Metadatos y Caché LRU de Chunks
	metaStore := cache.NewMetadataStore(cfg.CacheDir)
	if err := metaStore.LoadFromDisk(); err != nil {
		slog.Warn("No se pudo cargar la caché de metadatos previa", "err", err)
	}
	cachedTopics := len(metaStore.GetTopics())
	cachedRootFiles := len(metaStore.GetFilesAtRoot())
	chunkCache := cache.NewMemoryChunkCache(cfg.CacheSizeMB)
	if cfg.DisableSubfoldersForTopics && cachedRootFiles > 0 {
		slog.Info("Se reutilizarán los metadatos locales al iniciar", "ficheros_en_raiz", cachedRootFiles)
	} else if cachedTopics > 0 {
		slog.Info("Se reutilizarán los metadatos locales al iniciar", "temas_con_contenido", cachedTopics)
	} else if cfg.DisableSubfoldersForTopics {
		slog.Info("No hay archivos en caché; el montaje se actualizará al completar la primera sincronización")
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
		cfg.DisableSubfoldersForTopics,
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
		slog.Info("Ejecutando sincronización inicial de archivos...")
		if err := syncTelegramData(ctx, tgClient, metaStore, cfg.DisableSubfoldersForTopics); err != nil && ctx.Err() == nil {
			slog.Warn("Error durante sincronización inicial", "err", err)
		}

		pollTimer := time.NewTimer(cfg.PollInterval)
		defer pollTimer.Stop()
		for {
			select {
			case <-pollTimer.C:
				slog.Info("Ejecutando polling periódico de actualización...", "interval", cfg.PollInterval)
				if err := syncTelegramData(ctx, tgClient, metaStore, cfg.DisableSubfoldersForTopics); err != nil {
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

func syncTelegramData(ctx context.Context, client *telegram.Client, store *cache.MetadataStore, disableSubfolders bool) error {
	syncStarted := time.Now()
	extensions := client.IncludedExtensions()
	slog.Debug("Comenzando sincronización de metadatos", "flat_mode", disableSubfolders, "extensions", extensions)
	if disableSubfolders {
		filesByID := make(map[int64]*model.FileItem)
		for _, extension := range extensions {
			select {
			case <-ctx.Done():
				return ctx.Err()
			default:
			}
			files, err := client.SearchFilesByExtension(ctx, extension)
			if err != nil {
				return err
			}
			slog.Debug("Resultados de búsqueda por extensión", "extension", extension, "files", len(files))
			for _, file := range files {
				if _, exists := filesByID[file.ID]; exists {
					continue
				}
				file.TopicID = 0
				filesByID[file.ID] = file
			}
			select {
			case <-time.After(600 * time.Millisecond):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		files := make([]*model.FileItem, 0, len(filesByID))
		for _, file := range filesByID {
			files = append(files, file)
		}
		store.SyncFlatFiles(files)
		slog.Info("Sincronización plana completada", "total_archivos", len(files), "duration", time.Since(syncStarted))
		if err := store.SaveToDisk(); err != nil {
			return err
		}
		slog.Debug("Caché de metadatos guardada", "total_duration", time.Since(syncStarted))
		return nil
	}

	topics, err := client.FetchTopics(ctx)
	if err != nil {
		return fmt.Errorf("fallo obteniendo temas: %w", err)
	}

	slog.Info("Temas descubiertos en Telegram", "total_candidatos", len(topics))
	slog.Debug("Temas disponibles para asociar archivos", "topic_ids", len(topics))

	topicsByID := make(map[int]*model.Topic, len(topics))
	for _, topic := range topics {
		topicsByID[topic.ID] = topic
	}
	topicFilesMap := make(map[int][]*model.FileItem)
	seenFiles := make(map[int64]map[int]bool)
	var totalFiles int
	slog.Info("Buscando mensajes con documentos por extensión", "extensiones", extensions)

	for _, extension := range extensions {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		files, searchErr := client.SearchFilesByExtension(ctx, extension)
		if searchErr != nil {
			return searchErr
		}
		slog.Debug("Resultados de búsqueda por extensión", "extension", extension, "files", len(files))
		for _, file := range files {
			if _, topicExists := topicsByID[file.TopicID]; !topicExists {
				slog.Debug("Mensaje encontrado sin tema incluido", "extension", extension, "topic_id", file.TopicID, "message_id", file.MessageID)
				continue
			}
			if seenFiles[file.ID] == nil {
				seenFiles[file.ID] = make(map[int]bool)
			}
			if seenFiles[file.ID][file.TopicID] {
				continue
			}
			seenFiles[file.ID][file.TopicID] = true
			topicFilesMap[file.TopicID] = append(topicFilesMap[file.TopicID], file)
			totalFiles++
		}
		// Pausa breve entre búsquedas para no saturar rate limits de Telegram.
		select {
		case <-time.After(600 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	validTopics := make([]*model.Topic, 0, len(topicFilesMap))
	for _, topic := range topics {
		if len(topicFilesMap[topic.ID]) > 0 {
			validTopics = append(validTopics, topic)
		}
	}
	// Actualización atómica: solo temas con al menos un archivo compatible
	store.SyncState(validTopics, topicFilesMap)
	slog.Info("Sincronización completada exitosamente", "temas_con_contenido", len(validTopics), "total_archivos", totalFiles, "duration", time.Since(syncStarted))
	if err := store.SaveToDisk(); err != nil {
		slog.Warn("No se pudo guardar la caché de metadatos", "err", err)
	} else {
		slog.Debug("Caché de metadatos guardada", "total_duration", time.Since(syncStarted))
	}
	return nil
}
