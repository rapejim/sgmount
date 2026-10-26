package telegram

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"

	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/model"
)

func logTelegramRequest[T any](method string, attributes []any, request func() (T, error)) (T, error) {
	started := time.Now()
	startFields := append([]any{"method", method}, attributes...)
	slog.Debug("Iniciando petición MTProto", startFields...)

	result, err := request()
	finishFields := append([]any{"method", method, "duration", time.Since(started)}, attributes...)
	if err != nil {
		finishFields = append(finishFields, "err", err)
		slog.Debug("Petición MTProto fallida", finishFields...)
		return result, err
	}
	finishFields = append(finishFields, "result_type", fmt.Sprintf("%T", result))
	slog.Debug("Petición MTProto completada", finishFields...)
	return result, nil
}

// Client envuelve el cliente MTProto de gotd para operaciones con temas, mensajes y streaming.
type Client struct {
	cfg        *config.Config
	client     *telegram.Client
	rawAPI     *tg.Client
	downloader *downloader.Downloader
	peer       tg.InputPeerClass
	channel    *tg.InputChannel
}

// NewClient inicializa la conexión con Telegram según la configuración.
func NewClient(cfg *config.Config) *Client {
	return &Client{
		cfg: cfg,
	}
}

// IncludedExtensions exposes the configured document extensions for indexing.
func (c *Client) IncludedExtensions() []string {
	return c.cfg.IncludedExtensions()
}

// Start arranca la conexión MTProto, autentica (bot o sesión) e inicializa el peer del canal.
func (c *Client) Start(ctx context.Context, onReady func(ctx context.Context) error) error {
	opts := telegram.Options{}

	authMethod := c.cfg.ActiveAuthMethod()

	if authMethod == model.AuthModeSession && c.cfg.StringSession != "" {
		sessionBytes, err := base64.StdEncoding.DecodeString(c.cfg.StringSession)
		if err == nil {
			storage := &session.StorageMemory{}
			_ = storage.StoreSession(ctx, sessionBytes)
			opts.SessionStorage = storage
		} else {
			slog.Warn("No se pudo decodificar TELEGRAM_STRING_SESSION como Base64. Se intentará conexión estándar.", "err", err)
		}
	}

	client := telegram.NewClient(c.cfg.APIID, c.cfg.APIHash, opts)
	c.client = client

	return client.Run(ctx, func(ctx context.Context) error {
		slog.Debug("Cliente MTProto conectado; iniciando autenticación y resolución del chat")
		c.rawAPI = tg.NewClient(client)
		c.downloader = downloader.NewDownloader()

		// 1. Autenticación según modo activo
		if err := c.authenticate(ctx); err != nil {
			return fmt.Errorf("fallo de autenticación en Telegram: %w", err)
		}

		// 2. Resolver el chat / supergrupo
		if err := c.resolvePeer(ctx); err != nil {
			return fmt.Errorf("fallo resolviendo chat ID %d: %w", c.cfg.ChatID, err)
		}

		slog.Info("Conexión con Telegram MTProto establecida exitosamente",
			"auth_mode", authMethod,
			"chat_id", c.cfg.ChatID,
		)

		return onReady(ctx)
	})
}

func (c *Client) authenticate(ctx context.Context) error {
	status, err := logTelegramRequest("auth.status", []any{"auth_mode", c.cfg.ActiveAuthMethod()}, func() (*auth.Status, error) {
		return c.client.Auth().Status(ctx)
	})
	if err != nil {
		return err
	}

	authMethod := c.cfg.ActiveAuthMethod()

	if status.Authorized {
		user, err := logTelegramRequest("users.getUsers.self", nil, func() (*tg.User, error) {
			return c.client.Self(ctx)
		})
		if err == nil {
			slog.Info("Sesión autorizada preexistente activa", "username", user.Username, "user_id", user.ID)
			return nil
		}
	}

	if authMethod == model.AuthModeBot {
		slog.Info("Autenticando con Bot Token...")
		if _, err := logTelegramRequest("auth.importBotAuthorization", []any{"auth_mode", authMethod}, func() (*tg.AuthAuthorization, error) {
			return c.client.Auth().Bot(ctx, c.cfg.BotToken)
		}); err != nil {
			return fmt.Errorf("error al iniciar sesión con bot token: %w", err)
		}
		slog.Info("Autenticado como Bot correctamente")
		return nil
	}

	if authMethod == model.AuthModeSession {
		if !status.Authorized {
			return errors.New("TELEGRAM_STRING_SESSION no es válida o la sesión ha expirado en Telegram. Ejecute 'make auth' para regenerarla")
		}
		return nil
	}

	return errors.New("no se pudo determinar un método de autenticación válido")
}

func (c *Client) resolvePeer(ctx context.Context) error {
	rawID := c.cfg.ChatID
	var channelID int64
	if rawID < 0 {
		strID := fmt.Sprintf("%d", rawID)
		if strings.HasPrefix(strID, "-100") {
			strID = strings.TrimPrefix(strID, "-100")
			fmt.Sscanf(strID, "%d", &channelID)
		} else {
			channelID = -rawID
		}
	} else {
		channelID = rawID
	}

	// 1. Intentar consultar directamente el canal
	chats, err := logTelegramRequest("channels.getChannels", []any{"channel_id", channelID}, func() (tg.MessagesChatsClass, error) {
		return c.rawAPI.ChannelsGetChannels(ctx, []tg.InputChannelClass{
			&tg.InputChannel{ChannelID: channelID, AccessHash: 0},
		})
	})
	if err == nil {
		for _, chat := range chats.GetChats() {
			if ch, ok := chat.(*tg.Channel); ok && ch.ID == channelID {
				c.channel = &tg.InputChannel{
					ChannelID:  ch.ID,
					AccessHash: ch.AccessHash,
				}
				c.peer = &tg.InputPeerChannel{
					ChannelID:  ch.ID,
					AccessHash: ch.AccessHash,
				}
				return nil
			}
		}
	}

	// 2. Si falla con access hash 0, resolver a través de los diálogos
	dialogs, dErr := logTelegramRequest("messages.getDialogs", []any{"limit", 100}, func() (tg.MessagesDialogsClass, error) {
		return c.rawAPI.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			Limit: 100, OffsetPeer: &tg.InputPeerEmpty{},
		})
	})
	if dErr == nil {
		if slice, ok := dialogs.AsModified(); ok {
			for _, chat := range slice.GetChats() {
				if ch, ok := chat.(*tg.Channel); ok && ch.ID == channelID {
					c.channel = &tg.InputChannel{
						ChannelID:  ch.ID,
						AccessHash: ch.AccessHash,
					}
					c.peer = &tg.InputPeerChannel{
						ChannelID:  ch.ID,
						AccessHash: ch.AccessHash,
					}
					return nil
				}
			}
		}
	}

	return fmt.Errorf("no se pudo resolver el supergrupo con ID %d: asegúrese de que el bot/usuario pertenece al chat", c.cfg.ChatID)
}

// FetchTopics obtiene la lista de temas del foro del supergrupo.
func (c *Client) FetchTopics(ctx context.Context) ([]*model.Topic, error) {
	if c.channel == nil {
		return nil, errors.New("canal de Telegram no inicializado")
	}

	var topics []*model.Topic
	// Telegram limita cada respuesta a 100 temas. El cursor está compuesto por
	// el tema, su mensaje más reciente y la fecha de ese mensaje.
	const pageSize = 100
	offsetTopic, offsetID, offsetDate := 0, 0, 0
	page := 0
	seenCursors := make(map[[3]int]struct{})
	seenTopics := make(map[int]struct{})
	for {
		cursor := [3]int{offsetTopic, offsetID, offsetDate}
		if _, exists := seenCursors[cursor]; exists {
			return nil, fmt.Errorf("paginación de temas de foro estancada en cursor %v", cursor)
		}
		seenCursors[cursor] = struct{}{}
		slog.Debug("Solicitando página de temas de Telegram", "pagina", page+1, "offset_topic", offsetTopic, "offset_id", offsetID, "offset_date", offsetDate, "limit", pageSize)

		topicsRes, err := logTelegramRequest("channels.getForumTopics", []any{"page", page + 1, "offset_topic", offsetTopic, "offset_id", offsetID, "offset_date", offsetDate, "limit", pageSize}, func() (*tg.MessagesForumTopics, error) {
			return c.rawAPI.ChannelsGetForumTopics(ctx, &tg.ChannelsGetForumTopicsRequest{
				Channel: c.channel, OffsetDate: offsetDate, OffsetID: offsetID,
				OffsetTopic: offsetTopic, Limit: pageSize,
			})
		})
		if err != nil {
			return nil, fmt.Errorf("error obteniendo temas de foro (offset_topic=%d): %w", offsetTopic, err)
		}
		if len(topicsRes.Topics) == 0 {
			break
		}
		page++

		var lastTopic *tg.ForumTopic
		for _, rawTopic := range topicsRes.Topics {
			if t, ok := rawTopic.(*tg.ForumTopic); ok {
				lastTopic = t
				if _, duplicate := seenTopics[t.ID]; duplicate {
					continue
				}
				seenTopics[t.ID] = struct{}{}

				// Comprobar exclusiones configuradas
				if c.cfg.IsTopicExcluded(t.ID, t.Title) {
					slog.Debug("Tema excluido según configuración", "id", t.ID, "title", t.Title)
					continue
				}

				topics = append(topics, &model.Topic{
					ID:        t.ID,
					Title:     t.Title,
					IconColor: t.IconColor,
					CreatedAt: time.Unix(int64(t.Date), 0),
					UpdatedAt: time.Unix(int64(t.Date), 0),
				})
			}
		}
		if lastTopic == nil {
			break
		}
		slog.Info("Progreso de descubrimiento de temas", "pagina", page, "temas_descubiertos", len(seenTopics), "temas_en_pagina", len(topicsRes.Topics), "total_telegram", topicsRes.Count)

		// Busca la fecha del mensaje más reciente del último tema de la página.
		// La API devuelve los mensajes referenciados por top_message junto a temas.
		offsetTopic = lastTopic.ID
		offsetID = lastTopic.TopMessage
		offsetDate = lastTopic.Date
		for _, rawMessage := range topicsRes.Messages {
			if message, ok := rawMessage.(*tg.Message); ok && message.ID == lastTopic.TopMessage {
				offsetDate = message.Date
				break
			}
		}
		// Count no se usa como condición de fin: el servidor puede devolver un
		// total aproximado. Se sigue paginando hasta recibir una página vacía.
	}

	return topics, nil
}

// FloodWaitDuration returns the server-requested delay when err is a Telegram
// FLOOD_WAIT error. Other errors are deliberately not treated as rate limits.
func FloodWaitDuration(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	const marker = "FLOOD_WAIT"
	message := err.Error()
	index := strings.Index(message, marker)
	if index < 0 {
		return 0, false
	}
	remainder := strings.TrimSpace(message[index+len(marker):])
	if strings.HasPrefix(remainder, "_") {
		remainder = remainder[1:]
	} else if strings.HasPrefix(remainder, "(") {
		remainder = remainder[1:]
	} else {
		return 0, false
	}
	seconds, scanErr := strconv.ParseInt(strings.TrimSpace(remainder), 10, 64)
	if scanErr != nil || seconds < 0 {
		// The parenthesized form has a trailing ')'; parse only the leading digits.
		var value int64
		if _, scanErr := fmt.Sscanf(remainder, "%d", &value); scanErr != nil || value < 0 {
			return 0, false
		}
		seconds = value
	}
	return time.Duration(seconds) * time.Second, true
}

func retryFloodWait[T any](ctx context.Context, topicID int, topicTitle string, operation func() (T, error)) (T, error) {
	for {
		result, err := operation()
		if err == nil {
			return result, nil
		}
		wait, isFloodWait := FloodWaitDuration(err)
		if !isFloodWait {
			return result, err
		}
		wait += 1 * time.Second
		slog.Warn("Telegram FLOOD_WAIT recibido; se reintentará la misma petición", "topic_id", topicID, "title", topicTitle, "espera", wait)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			var zero T
			return zero, ctx.Err()
		}
	}
}

// FetchFilesInTopic escanea el historial de mensajes de un tema y extrae los archivos multimedia compatibles.
func (c *Client) FetchFilesInTopic(ctx context.Context, topicID int, topicTitle string) ([]*model.FileItem, error) {
	if c.peer == nil {
		return nil, errors.New("peer no configurado")
	}

	var files []*model.FileItem
	offsetID := 0
	limit := 100

	for {
		// Obtener historial para el hilo del tema (reply_to_msg_id = topicID)
		messagesRes, err := retryFloodWait(ctx, topicID, topicTitle, func() (tg.MessagesMessagesClass, error) {
			return logTelegramRequest("messages.getReplies", []any{"topic_id", topicID, "offset_id", offsetID, "limit", limit}, func() (tg.MessagesMessagesClass, error) {
				return c.rawAPI.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
					Peer: c.peer, MsgID: topicID, OffsetID: offsetID, Limit: limit,
				})
			})
		})
		if err != nil {
			// Si falla GetReplies, intentar GetHistory como fallback
			slog.Debug("messages.getReplies falló; se probará messages.getHistory", "topic_id", topicID, "offset_id", offsetID, "err", err)
			historyRes, hErr := retryFloodWait(ctx, topicID, topicTitle, func() (tg.MessagesMessagesClass, error) {
				return logTelegramRequest("messages.getHistory", []any{"topic_id", topicID, "offset_id", offsetID, "limit", limit}, func() (tg.MessagesMessagesClass, error) {
					return c.rawAPI.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
						Peer: c.peer, OffsetID: offsetID, Limit: limit,
					})
				})
			})
			if hErr != nil {
				slog.Warn("También falló la recuperación del historial del tema", "topic_id", topicID, "err", hErr)
				return nil, fmt.Errorf("error obteniendo mensajes para tema %d: %w", topicID, err)
			}
			messagesRes = historyRes
		}

		var msgs []tg.MessageClass
		switch r := messagesRes.(type) {
		case *tg.MessagesMessages:
			msgs = r.Messages
		case *tg.MessagesMessagesSlice:
			msgs = r.Messages
		case *tg.MessagesChannelMessages:
			msgs = r.Messages
		default:
			break
		}

		if len(msgs) == 0 {
			break
		}
		slog.Debug("Página de mensajes del tema recibida", "topic_id", topicID, "messages", len(msgs), "offset_id", offsetID)

		for _, msgClass := range msgs {
			msg, ok := msgClass.(*tg.Message)
			if !ok || msg.Media == nil {
				continue
			}

			docMedia, ok := msg.Media.(*tg.MessageMediaDocument)
			if !ok || docMedia.Document == nil {
				continue
			}

			doc, ok := docMedia.Document.(*tg.Document)
			if !ok {
				continue
			}

			// Buscar nombre del archivo entre los atributos del documento
			var fileName string
			for _, attr := range doc.Attributes {
				if fAttr, ok := attr.(*tg.DocumentAttributeFilename); ok {
					fileName = fAttr.FileName
					break
				}
			}

			if fileName == "" {
				fileName = fmt.Sprintf("video_%d.mkv", doc.ID)
			}

			// Validar si la extensión está incluida (.mkv por defecto)
			if !c.cfg.IsExtensionIncluded(fileName) {
				continue
			}

			files = append(files, &model.FileItem{
				ID:            doc.ID,
				AccessHash:    doc.AccessHash,
				FileReference: doc.FileReference,
				MessageID:     msg.ID,
				TopicID:       topicID,
				FileName:      fileName,
				FileSize:      doc.Size,
				MimeType:      doc.MimeType,
				DCID:          doc.DCID,
				Date:          time.Unix(int64(doc.Date), 0),
			})

			offsetID = msg.ID
		}

		if len(msgs) < limit {
			break
		}

		// Pequeña pausa de seguridad para no saturar rate limits
		time.Sleep(250 * time.Millisecond)
	}

	return files, nil
}

// SearchFilesByExtension finds document messages matching one configured
// extension. The caller resolves each message's topic against FetchTopics.
func (c *Client) SearchFilesByExtension(ctx context.Context, extension string) ([]*model.FileItem, error) {
	if c.peer == nil {
		return nil, errors.New("peer no configurado")
	}
	files, err := c.searchFilesByDateRange(ctx, extension, 0, int(time.Now().Unix())+1)
	if err != nil {
		return nil, fmt.Errorf("error buscando documentos con extensión %s: %w", extension, err)
	}

	// Date ranges deliberately overlap by a few seconds at their boundaries.
	// Deduplicate those boundary results by message ID.
	seenMessages := make(map[int]struct{}, len(files))
	uniqueFiles := make([]*model.FileItem, 0, len(files))
	for _, file := range files {
		if _, exists := seenMessages[file.MessageID]; exists {
			continue
		}
		seenMessages[file.MessageID] = struct{}{}
		uniqueFiles = append(uniqueFiles, file)
	}
	return uniqueFiles, nil
}

const (
	searchPageSize        = 100
	searchRangeSplitCount = 9000
	minimumSearchDateSpan = 4
)

func (c *Client) searchFilesByDateRange(ctx context.Context, extension string, minDate, maxDate int) ([]*model.FileItem, error) {
	count, hasCount, err := c.countSearchResults(ctx, extension, minDate, maxDate)
	if err != nil {
		return nil, err
	}
	if hasCount {
		slog.Debug("Contador de búsqueda de documentos", "extension", extension, "min_date", minDate, "max_date", maxDate, "resultados", count)
	}
	if hasCount && count >= searchRangeSplitCount && maxDate-minDate > minimumSearchDateSpan {
		midpoint := minDate + (maxDate-minDate)/2
		left, err := c.searchFilesByDateRange(ctx, extension, minDate, midpoint+1)
		if err != nil {
			return nil, err
		}
		right, err := c.searchFilesByDateRange(ctx, extension, midpoint-1, maxDate)
		if err != nil {
			return nil, err
		}
		return append(left, right...), nil
	}

	return c.searchFilesInDateRange(ctx, extension, minDate, maxDate)
}

func (c *Client) countSearchResults(ctx context.Context, extension string, minDate, maxDate int) (int, bool, error) {
	result, err := retryFloodWait(ctx, 0, extension, func() (tg.MessagesMessagesClass, error) {
		return logTelegramRequest("messages.search.count", []any{"extension", extension, "min_date", minDate, "max_date", maxDate}, func() (tg.MessagesMessagesClass, error) {
			return c.rawAPI.MessagesSearch(ctx, &tg.MessagesSearchRequest{
				Peer: c.peer, Q: extension, Filter: &tg.InputMessagesFilterDocument{},
				MinDate: minDate, MaxDate: maxDate, Limit: 0,
			})
		})
	})
	if err != nil {
		return 0, false, fmt.Errorf("error contando documentos con extensión %s: %w", extension, err)
	}
	switch response := result.(type) {
	case *tg.MessagesMessagesSlice:
		return response.Count, true, nil
	case *tg.MessagesChannelMessages:
		return response.Count, true, nil
	case *tg.MessagesMessages:
		return len(response.Messages), true, nil
	default:
		return 0, false, nil
	}
}

func (c *Client) searchFilesInDateRange(ctx context.Context, extension string, minDate, maxDate int) ([]*model.FileItem, error) {
	var files []*model.FileItem
	offsetID := 0
	seenOffsets := make(map[int]struct{})
	for {
		result, err := retryFloodWait(ctx, 0, extension, func() (tg.MessagesMessagesClass, error) {
			return logTelegramRequest("messages.search", []any{"extension", extension, "min_date", minDate, "max_date", maxDate, "offset_id", offsetID, "limit", searchPageSize}, func() (tg.MessagesMessagesClass, error) {
				return c.rawAPI.MessagesSearch(ctx, &tg.MessagesSearchRequest{
					Peer: c.peer, Q: extension, Filter: &tg.InputMessagesFilterDocument{},
					MinDate: minDate, MaxDate: maxDate,
					OffsetID: offsetID, Limit: searchPageSize,
				})
			})
		})
		if err != nil {
			return nil, err
		}

		var messages []tg.MessageClass
		switch response := result.(type) {
		case *tg.MessagesMessages:
			messages = response.Messages
		case *tg.MessagesMessagesSlice:
			messages = response.Messages
		case *tg.MessagesChannelMessages:
			messages = response.Messages
		}
		if len(messages) == 0 {
			break
		}

		lastMessageID := 0
		for _, messageClass := range messages {
			message, ok := messageClass.(*tg.Message)
			if !ok {
				continue
			}
			// Search results are newest-first; continue from the oldest ID in
			// the page, even when the server returns fewer than the requested limit.
			lastMessageID = message.ID
			file := c.fileFromSearchMessage(message, extension)
			if file != nil {
				files = append(files, file)
			}
		}
		if lastMessageID == 0 {
			return nil, fmt.Errorf("búsqueda de %s devolvió una página sin mensajes paginables", extension)
		}
		slog.Debug("Página de búsqueda recibida", "extension", extension, "min_date", minDate, "max_date", maxDate, "messages", len(messages), "files", len(files), "oldest_message_id", lastMessageID)
		if _, repeated := seenOffsets[lastMessageID]; repeated {
			return nil, fmt.Errorf("paginación de búsqueda de %s estancada en offset_id=%d", extension, lastMessageID)
		}
		seenOffsets[lastMessageID] = struct{}{}
		offsetID = lastMessageID
	}
	return files, nil
}

func (c *Client) fileFromSearchMessage(message *tg.Message, extension string) *model.FileItem {
	if message.Media == nil {
		return nil
	}
	docMedia, ok := message.Media.(*tg.MessageMediaDocument)
	if !ok || docMedia.Document == nil {
		return nil
	}
	doc, ok := docMedia.Document.(*tg.Document)
	if !ok {
		return nil
	}

	fileName := ""
	for _, attr := range doc.Attributes {
		if filename, ok := attr.(*tg.DocumentAttributeFilename); ok {
			fileName = filename.FileName
			break
		}
	}
	if fileName == "" || !c.cfg.IsExtensionIncluded(fileName) || !strings.EqualFold(filepath.Ext(fileName), extension) {
		return nil
	}

	topicID := 0
	if reply, ok := message.ReplyTo.(*tg.MessageReplyHeader); ok {
		topicID = reply.ReplyToTopID
		if topicID == 0 {
			topicID = reply.ReplyToMsgID
		}
	}
	if topicID == 0 {
		// A topic's root message is itself the topic identifier.
		topicID = message.ID
	}
	return &model.FileItem{
		ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference,
		MessageID: message.ID, TopicID: topicID, FileName: fileName,
		FileSize: doc.Size, MimeType: doc.MimeType, DCID: doc.DCID,
		Date: time.Unix(int64(doc.Date), 0),
	}
}

// FetchChunk descarga un bloque específico de datos mediante MTProto upload.getFile.
func (c *Client) FetchChunk(ctx context.Context, file *model.FileItem, partIndex int, chunkSize int) ([]byte, error) {
	offset := int64(partIndex) * int64(chunkSize)

	location := &tg.InputDocumentFileLocation{
		ID:            file.ID,
		AccessHash:    file.AccessHash,
		FileReference: file.FileReference,
	}

	req := &tg.UploadGetFileRequest{
		Location: location,
		Offset:   offset,
		Limit:    chunkSize,
	}

	var maxRetries = 3
	for attempt := 0; attempt < maxRetries; attempt++ {
		res, err := logTelegramRequest("upload.getFile", []any{"file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "offset", offset, "limit", chunkSize, "attempt", attempt + 1, "max_attempts", maxRetries}, func() (tg.UploadFileClass, error) {
			return c.rawAPI.UploadGetFile(ctx, req)
		})
		if err != nil {
			if wait, ok := FloodWaitDuration(err); ok {
				slog.Warn("Telegram FLOOD_WAIT recibido, pausando peticiones", "file_name", file.FileName, "espera", wait)
				select {
				case <-time.After(wait):
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, fmt.Errorf("error en upload.getFile (part %d): %w", partIndex, err)
		}

		switch fileRes := res.(type) {
		case *tg.UploadFile:
			slog.Debug("Chunk recibido desde Telegram", "file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "bytes", len(fileRes.Bytes))
			return fileRes.Bytes, nil
		case *tg.UploadFileCDNRedirect:
			return nil, errors.New("redirección a CDN no implementada en streaming directo")
		default:
			return nil, fmt.Errorf("tipo de respuesta inesperado para getFile: %T", res)
		}
	}

	return nil, fmt.Errorf("se superaron los reintentos para descargar el chunk %d", partIndex)
}
