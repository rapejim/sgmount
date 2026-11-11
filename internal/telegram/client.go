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
	"sync"
	"sync/atomic"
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
	cfg             *config.Config
	client          *telegram.Client
	rawAPI          *tg.Client
	downloader      *downloader.Downloader
	peer            tg.InputPeerClass
	channel         *tg.InputChannel
	oldestMu        sync.Mutex
	oldestDate      int
	oldestDateReady bool
	bots            []*Client
	botIndex        atomic.Uint64
}

func (c *Client) nextBot() *Client {
	if len(c.bots) == 0 {
		return c
	}
	return c.bots[int(c.botIndex.Add(1)-1)%len(c.bots)]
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

func (c *Client) ChatID() int64 { return c.cfg.ChatID }

// FindOldestDocumentDate checks consecutive message-ID blocks and uses the
// date of the oldest existing message. The result is cached for polling cycles.
func (c *Client) FindOldestDocumentDate(ctx context.Context) (int, error) {
	if len(c.bots) > 0 {
		return c.nextBot().FindOldestDocumentDate(ctx)
	}
	c.oldestMu.Lock()
	defer c.oldestMu.Unlock()
	if c.oldestDateReady {
		return c.oldestDate, nil
	}
	if c.peer == nil || c.channel == nil {
		return 0, errors.New("peer no configurado")
	}

	latestResult, err := retryFloodWait(ctx, 0, "último mensaje", func() (tg.MessagesMessagesClass, error) {
		return logTelegramRequest("messages.getHistory.latest", []any{"limit", 1}, func() (tg.MessagesMessagesClass, error) {
			return c.rawAPI.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: c.peer, Limit: 1})
		})
	})
	if err != nil {
		return 0, fmt.Errorf("error obteniendo el ID del mensaje más reciente: %w", err)
	}
	latestMessages := messagesFromResult(latestResult)
	latestID := 0
	for _, message := range latestMessages {
		if id, _, ok := messageIDAndDate(message); ok && id > latestID {
			latestID = id
		}
	}
	if latestID == 0 {
		c.oldestDate = -1
		c.oldestDateReady = true
		return c.oldestDate, nil
	}

	const blockSize = 100
	for firstID := 1; firstID <= latestID; firstID += blockSize {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		lastID := firstID + blockSize - 1
		if lastID > latestID {
			lastID = latestID
		}
		ids := make([]tg.InputMessageClass, 0, lastID-firstID+1)
		for id := firstID; id <= lastID; id++ {
			ids = append(ids, &tg.InputMessageID{ID: id})
		}
		result, err := retryFloodWait(ctx, 0, "bloque de IDs antiguos", func() (tg.MessagesMessagesClass, error) {
			return logTelegramRequest("channels.getMessages.oldest_probe", []any{"min_message_id", firstID, "max_message_id", lastID}, func() (tg.MessagesMessagesClass, error) {
				return c.rawAPI.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{Channel: c.channel, ID: ids})
			})
		})
		if err != nil {
			return 0, fmt.Errorf("error buscando mensajes entre los IDs %d y %d: %w", firstID, lastID, err)
		}
		oldestID, oldestDate := 0, 0
		for _, message := range messagesFromResult(result) {
			id, date, ok := messageIDAndDate(message)
			if ok && (oldestID == 0 || id < oldestID) {
				oldestID, oldestDate = id, date
			}
		}
		if oldestID != 0 {
			slog.Info("Mensaje más antiguo localizado", "message_id", oldestID, "date", time.Unix(int64(oldestDate), 0).UTC())
			c.oldestDate = oldestDate
			c.oldestDateReady = true
			return c.oldestDate, nil
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	c.oldestDate = -1
	c.oldestDateReady = true
	return c.oldestDate, nil
}

func messagesFromResult(result tg.MessagesMessagesClass) []tg.MessageClass {
	switch response := result.(type) {
	case *tg.MessagesMessages:
		return response.Messages
	case *tg.MessagesMessagesSlice:
		return response.Messages
	case *tg.MessagesChannelMessages:
		return response.Messages
	default:
		return nil
	}
}

func messageIDAndDate(message tg.MessageClass) (int, int, bool) {
	switch value := message.(type) {
	case *tg.Message:
		return value.ID, value.Date, value.ID > 0
	case *tg.MessageService:
		return value.ID, value.Date, value.ID > 0
	default:
		return 0, 0, false
	}
}

// Start arranca la conexión MTProto, autentica (bot o sesión) e inicializa el peer del canal.
func (c *Client) Start(ctx context.Context, onReady func(ctx context.Context) error) error {
	if c.cfg.ActiveAuthMethod() == model.AuthModeBot && len(c.cfg.BotTokens) > 1 {
		return c.startBots(ctx, onReady)
	}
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

func (c *Client) startBots(ctx context.Context, onReady func(context.Context) error) error {
	type result struct {
		bot *Client
		err error
	}
	results := make(chan result, len(c.cfg.BotTokens))
	ready := make(chan *Client, len(c.cfg.BotTokens))
	for i, token := range c.cfg.BotTokens {
		botCfg := *c.cfg
		botCfg.BotTokens = []string{token}
		bot := NewClient(&botCfg)
		go func(index int, b *Client) {
			err := b.Start(ctx, func(inner context.Context) error { ready <- b; <-inner.Done(); return nil })
			results <- result{bot: b, err: err}
		}(i, bot)
	}
	remaining := len(c.cfg.BotTokens)
	for remaining > 0 {
		select {
		case b := <-ready:
			c.bots = append(c.bots, b)
			remaining--
		case r := <-results:
			remaining--
			slog.Error("Bot no disponible en el supergrupo; se continuará con los demás", "err", r.err)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if len(c.bots) == 0 {
		return fmt.Errorf("ninguno de los %d bots pudo acceder al supergrupo", len(c.cfg.BotTokens))
	}
	c.cfg.MultipleBots = len(c.bots) > 1
	slog.Info("Bots disponibles para Telegram", "bots", len(c.bots), "multiple_bots", c.cfg.MultipleBots)
	if err := onReady(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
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
			if len(c.cfg.BotTokens) == 0 {
				return nil, errors.New("TELEGRAM_BOT_TOKENS está vacío")
			}
			return c.client.Auth().Bot(ctx, c.cfg.BotTokens[0])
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
	if len(c.bots) > 0 {
		return c.nextBot().FetchTopics(ctx)
	}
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
	message := err.Error()
	marker := "FLOOD_WAIT"
	if strings.Contains(message, "FLOOD_PREMIUM_WAIT") {
		marker = "FLOOD_PREMIUM_WAIT"
	}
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
		slog.Warn("Telegram ha limitado temporalmente la petición; se reintentará", "topic_id", topicID, "title", topicTitle, "espera", wait, "err", err)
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
	if len(c.bots) > 0 {
		return c.nextBot().FetchFilesInTopic(ctx, topicID, topicTitle)
	}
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
	if len(c.bots) > 0 {
		return c.nextBot().SearchFilesByExtension(ctx, extension)
	}
	if c.peer == nil {
		return nil, errors.New("peer no configurado")
	}
	var files []*model.FileItem
	start, err := c.FindOldestDocumentDate(ctx)
	if err != nil {
		return nil, err
	}
	err = c.SearchFilesInPlannedRanges(ctx, extension, start, int(time.Now().Unix())+1, nil, func(_, _, _, _ int, batch []*model.FileItem) error {
		files = append(files, batch...)
		return nil
	})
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

// SearchFilesInPlannedRanges visits the history oldest-first. The callback runs
// only after a complete range, allowing callers to durably checkpoint progress.
func (c *Client) SearchFilesInPlannedRanges(ctx context.Context, extension string, start, cutoff int, isDone func(int, int) bool, onRange func(int, int, int, int, []*model.FileItem) error) error {
	if len(c.bots) > 0 {
		return c.nextBot().SearchFilesInPlannedRanges(ctx, extension, start, cutoff, isDone, onRange)
	}
	if c.peer == nil {
		return errors.New("peer no configurado")
	}
	if cutoff <= 0 {
		cutoff = int(time.Now().Unix()) + 1
	}
	if start < 0 || start >= cutoff {
		slog.Info("Búsqueda dividida en rangos", "extension", extension, "total_rangos", 0, "fecha_inicio", start, "fecha_fin", cutoff, "tiempo_a_escanear", "0s")
		return nil
	}
	month := int((30 * 24 * time.Hour).Seconds())
	var boundaries []int
	if time.Unix(int64(start), 0).UTC().AddDate(0, 10, 0).Unix() < int64(cutoff) {
		for i := 0; i <= 10; i++ {
			boundaries = append(boundaries, start+(cutoff-start)*i/10)
		}
	} else {
		for d := start; d < cutoff; {
			boundaries = append(boundaries, d)
			next := int(time.Unix(int64(d), 0).UTC().AddDate(0, 1, 0).Unix())
			if next <= d {
				next = d + month
			}
			d = next
		}
		boundaries = append(boundaries, cutoff)
	}
	type searchRange struct{ from, to int }
	ranges := make([]searchRange, 0, len(boundaries)-1)
	var planRange func(int, int) error
	planRange = func(from, to int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if isDone != nil && isDone(from, to) {
			ranges = append(ranges, searchRange{from: from, to: to})
			return nil
		}
		count, known, err := c.countSearchResults(ctx, extension, from, to)
		if err != nil {
			return err
		}
		if known && count >= searchRangeSplitCount && to-from > 60*60 {
			mid := from + (to-from)/2
			if err := planRange(from, mid); err != nil {
				return err
			}
			return planRange(mid+1, to)
		}
		ranges = append(ranges, searchRange{from: from, to: to})
		return nil
	}
	for i := 0; i+1 < len(boundaries); i++ {
		if err := planRange(boundaries[i], boundaries[i+1]-1); err != nil {
			return err
		}
	}
	startTime := time.Unix(int64(start), 0).UTC()
	cutoffTime := time.Unix(int64(cutoff), 0).UTC()
	scanDuration := formatScanDuration(startTime, cutoffTime)
	slog.Info("Búsqueda dividida en rangos", "extension", extension, "total_rangos", len(ranges), "fecha_inicio", startTime, "fecha_fin", cutoffTime, "tiempo_a_escanear", scanDuration)
	for i, dateRange := range ranges {
		if isDone != nil && isDone(dateRange.from, dateRange.to) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		files, err := c.searchFilesInDateRange(ctx, extension, dateRange.from, dateRange.to)
		if err != nil {
			return err
		}
		if err := onRange(i+1, len(ranges), dateRange.from, dateRange.to, files); err != nil {
			return err
		}
	}
	return nil
}

// formatScanDuration expresses the interval using calendar months, followed by
// the remaining days and clock units. A month is measured from the start date,
// avoiding an arbitrary fixed number of days per month.
func formatScanDuration(start, end time.Time) string {
	if !end.After(start) {
		return "0s"
	}
	months := (end.Year()-start.Year())*12 + int(end.Month()-start.Month())
	monthEnd := start.AddDate(0, months, 0)
	if monthEnd.After(end) {
		months--
		monthEnd = start.AddDate(0, months, 0)
	}
	remaining := end.Sub(monthEnd)
	days := int(remaining / (24 * time.Hour))
	remaining -= time.Duration(days) * 24 * time.Hour
	hours := int(remaining / time.Hour)
	remaining -= time.Duration(hours) * time.Hour
	minutes := int(remaining / time.Minute)
	remaining -= time.Duration(minutes) * time.Minute
	seconds := int(remaining / time.Second)

	parts := make([]string, 0, 5)
	for _, unit := range []struct {
		value  int
		suffix string
	}{{months, "M"}, {days, "d"}, {hours, "h"}, {minutes, "m"}, {seconds, "s"}} {
		if unit.value != 0 {
			parts = append(parts, fmt.Sprintf("%d%s", unit.value, unit.suffix))
		}
	}
	if len(parts) == 0 {
		return "0s"
	}
	return strings.Join(parts, "")
}

const (
	searchPageSize        = 100
	searchRangeSplitCount = 9000
)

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
	if len(c.bots) > 0 {
		return c.nextBot().FetchChunk(ctx, file, partIndex, chunkSize)
	}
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

	for attempt := 1; ; attempt++ {
		res, err := logTelegramRequest("upload.getFile", []any{"file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "offset", offset, "limit", chunkSize, "attempt", attempt}, func() (tg.UploadFileClass, error) {
			return c.rawAPI.UploadGetFile(ctx, req)
		})
		if err != nil {
			if wait, ok := FloodWaitDuration(err); ok {
				slog.Warn("Telegram FLOOD_WAIT recibido; se reintentará la descarga", "file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "espera", wait, "err", err)
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
				continue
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

}
