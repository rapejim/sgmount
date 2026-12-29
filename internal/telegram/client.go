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
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/logging"
	"github.com/rapejim/sgmount/internal/model"
)

func logTelegramRequest[T any](method string, attributes []any, request func() (T, error)) (T, error) {
	started := time.Now()
	startFields := append([]any{"method", method}, attributes...)
	logging.Verbose("Iniciando petición MTProto", startFields...)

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
	helperBots      []*Client
	botHelpers      bool
	helperWaiters   map[string]chan helperIncoming
	helperMu        sync.Mutex
	helperFiles     map[int64]*helperFileState
	helperCleanupWG sync.WaitGroup
	helperForwardWG sync.WaitGroup // reenvíos a ayudantes en segundo plano
	helperRotation  int            // turno para repartir reenvíos (helperMu)
	// helperPausedUntil (en un bot ayudante) es hasta cuándo no se le asignan
	// descargas tras un fallo, en UnixNano.
	helperPausedUntil atomic.Int64
	helperSession     []byte
	helperPeer        tg.InputPeerClass
	helperHandshake   chan *tg.Message
	isHelper          bool
	chunkSlot         helperSlot // descargas simultáneas del bot, lecturas primero
	botUsername       string
	helperCancel      context.CancelFunc
	onHelperIncoming  func(helperIncoming)
	// selfID es el ID de usuario del Userbot. En un bot ayudante es el único
	// remitente cuyos mensajes se aceptan.
	selfID       int64
	userReadMu   sync.Mutex
	userReads    map[int64]time.Time
	chunkMu      sync.Mutex
	chunkFlights map[chunkRequestKey]*chunkFlight

	// floodGate recuerda el FLOOD_WAIT activo de upload.getFile en esta cuenta
	// para rechazar en el acto las descargas que no puedan esperarlo.
	floodGate floodwait.Gate

	// files descarga los chunks por los servidores de ficheros de Telegram.
	files fileServers

	// ready publica a los lectores concurrentes (FUSE) que rawAPI, peer, channel,
	// botHelpers y helperBots ya están inicializados. Ver ready.go.
	ready readiness
}

type chunkRequestKey struct {
	fileID               int64
	partIndex, chunkSize int
}
type chunkFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// errChunkFetchAborted lo ven los seguidores de una descarga compartida cuando
// el líder terminó sin resultado (p. ej. porque la descarga entró en pánico).
var errChunkFetchAborted = errors.New("descarga de chunk abortada")

// NewClient inicializa la conexión con Telegram según la configuración.
func NewClient(cfg *config.Config) *Client {
	return &Client{
		cfg: cfg, helperWaiters: make(map[string]chan helperIncoming), helperFiles: make(map[int64]*helperFileState), chunkFlights: make(map[chunkRequestKey]*chunkFlight),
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
	c.oldestMu.Lock()
	defer c.oldestMu.Unlock()
	if c.oldestDateReady {
		return c.oldestDate, nil
	}
	if c.peer == nil || c.channel == nil {
		return 0, errors.New("peer no configurado")
	}

	latestResult, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, "último mensaje", func() (tg.MessagesMessagesClass, error) {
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
		result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, "bloque de IDs antiguos", func() (tg.MessagesMessagesClass, error) {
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
//
// Cada llamada inicia una generación de readiness nueva, de modo que Start puede
// invocarse de nuevo tras una caída. Al terminar, con éxito o con error, el
// cliente deja de estar listo y las lecturas posteriores fallan rápido.
func (c *Client) Start(ctx context.Context, onReady func(ctx context.Context) error) (startErr error) {
	c.resetReady()
	defer func() { c.finishStart(startErr) }()

	opts := telegram.Options{}
	sessionBytes, err := base64.StdEncoding.DecodeString(c.cfg.StringSession)
	if err != nil {
		return fmt.Errorf("TELEGRAM_STRING_SESSION no es Base64 válido: %w", err)
	}
	storage := &session.StorageMemory{}
	_ = storage.StoreSession(ctx, sessionBytes)
	opts.SessionStorage = storage

	client := telegram.NewClient(c.cfg.APIID, c.cfg.APIHash, opts)
	c.client = client

	startErr = client.Run(ctx, func(ctx context.Context) error {
		slog.Debug("Cliente MTProto conectado; iniciando autenticación y resolución del chat")
		c.rawAPI = tg.NewClient(client)
		c.useFileServers(client)
		c.downloader = downloader.NewDownloader()

		// 1. El Userbot es obligatorio para indexar chats e historial.
		if err := c.authenticate(ctx); err != nil {
			return fmt.Errorf("fallo de autenticación en Telegram: %w", err)
		}

		// 2. Resolver el chat / supergrupo
		if err := c.resolvePeer(ctx); err != nil {
			return fmt.Errorf("fallo resolviendo chat ID %d: %w", c.cfg.ChatID, err)
		}

		slog.Info("Conexión con Telegram MTProto establecida exitosamente", "chat_id", c.cfg.ChatID)
		c.startHelpers(ctx)
		c.markReady(nil)

		return onReady(ctx)
	})
	return startErr
}

// markReady publica el estado inicializado del cliente (o el error de arranque)
// a los lectores concurrentes. Solo la primera publicación de cada generación tiene efecto.
func (c *Client) markReady(err error) {
	c.ready.publish(err)
}

// resetReady inicia una generación de readiness nueva si la anterior ya estaba publicada.
//
// Limitación conocida: reiniciar la readiness hace esperar a las lecturas nuevas,
// pero no espera a las que ya estaban en curso con la sesión anterior. Un bucle
// de reconexión deberá drenarlas, o proteger rawAPI/helperBots con atomic.Pointer,
// antes de que Start los reasigne.
func (c *Client) resetReady() {
	c.ready.reset()
}

// finishStart se invoca cuando Start termina. Si el cliente nunca llegó a estar
// listo, publica el error de arranque; si lo estaba, lo marca como no disponible.
func (c *Client) finishStart(startErr error) {
	if startErr == nil {
		startErr = errors.New("la sesión de Telegram terminó")
	}
	c.ready.fail(startErr)
}

// waitUntilReady evita que las lecturas FUSE accedan a campos MTProto durante el arranque.
func (c *Client) waitUntilReady(ctx context.Context) error {
	return c.ready.wait(ctx)
}

// WaitReady bloquea hasta que el cliente esté conectado, autenticado, con el peer
// resuelto y los bots ayudantes inicializados. Devuelve un error que envuelve
// ErrNotReady si el arranque falla o excede el tiempo de espera, o el error del
// contexto si se cancela antes.
func (c *Client) WaitReady(ctx context.Context) error {
	return c.ready.wait(ctx)
}

func (c *Client) authenticate(ctx context.Context) error {
	status, err := logTelegramRequest("auth.status", nil, func() (*auth.Status, error) {
		return c.client.Auth().Status(ctx)
	})
	if err != nil {
		return err
	}

	if status.Authorized {
		user, err := logTelegramRequest("users.getUsers.self", nil, func() (*tg.User, error) {
			return c.client.Self(ctx)
		})
		if err == nil {
			c.selfID = user.ID
			slog.Info("Sesión autorizada preexistente activa", "username", user.Username, "user_id", user.ID)
			return nil
		}
	}

	if !status.Authorized {
		return errors.New("TELEGRAM_STRING_SESSION no es válida o la sesión ha expirado en Telegram. Ejecute 'make auth' para regenerarla")
	}
	return nil
}

func (c *Client) resolvePeer(ctx context.Context) error {
	rawID := c.cfg.ChatID
	var channelID int64
	if rawID < 0 {
		strID := fmt.Sprintf("%d", rawID)
		if strings.HasPrefix(strID, "-100") {
			id, err := strconv.ParseInt(strings.TrimPrefix(strID, "-100"), 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("TELEGRAM_CHAT_ID %d no es un ID de supergrupo válido", rawID)
			}
			channelID = id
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
		logging.Verbose("Solicitando página de temas de Telegram", "pagina", page+1, "offset_topic", offsetTopic, "offset_id", offsetID, "offset_date", offsetDate, "limit", pageSize)

		topicsRes, err := logTelegramRequest("channels.getForumTopics", []any{"page", page + 1, "offset_topic", offsetTopic, "offset_id", offsetID, "offset_date", offsetDate, "limit", pageSize}, func() (*tg.MessagesForumTopics, error) {
			return c.rawAPI.MessagesGetForumTopics(ctx, &tg.MessagesGetForumTopicsRequest{
				Peer: &tg.InputPeerChannel{ChannelID: c.channel.ChannelID, AccessHash: c.channel.AccessHash}, OffsetDate: offsetDate, OffsetID: offsetID,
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

// syncFloodWaitMaxAttempts acota también las cadenas de FLOOD_WAIT cortos.
const syncFloodWaitMaxAttempts = 10

// retryFloodWait ejecuta operation y la reintenta tras cada FLOOD_WAIT, con un
// tope de espera acumulada maxWait y de syncFloodWaitMaxAttempts intentos. Si
// Telegram pide esperar más de lo que queda del tope, falla en el acto con un
// *floodwait.Error en lugar de dormir para fallar después: la sincronización
// se reanuda desde su checkpoint en el siguiente ciclo.
func retryFloodWait[T any](ctx context.Context, maxWait time.Duration, topicID int, topicTitle string, operation func() (T, error)) (T, error) {
	var zero T
	var waited time.Duration
	for attempt := 1; ; attempt++ {
		result, err := operation()
		if err == nil {
			return result, nil
		}
		wait, isFloodWait := FloodWaitDuration(err)
		if !isFloodWait {
			return result, err
		}
		budget := maxWait - waited
		if budget < 0 {
			budget = 0
		}
		if wait > budget || attempt >= syncFloodWaitMaxAttempts {
			slog.Warn("Telegram ha limitado la petición más allá del tope de espera; se abandona hasta el próximo ciclo",
				"topic_id", topicID, "title", topicTitle, "espera", wait, "tope_restante", budget, "intento", attempt, "err", err)
			return zero, &floodwait.Error{Wait: wait, Budget: budget, Err: err}
		}
		slog.Warn("Telegram ha limitado temporalmente la petición; se reintentará", "topic_id", topicID, "title", topicTitle, "espera", wait, "intento", attempt, "err", err)
		if err := floodwait.Sleep(ctx, wait); err != nil {
			return zero, err
		}
		waited += wait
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
		messagesRes, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, topicID, topicTitle, func() (tg.MessagesMessagesClass, error) {
			return logTelegramRequest("messages.getReplies", []any{"topic_id", topicID, "offset_id", offsetID, "limit", limit}, func() (tg.MessagesMessagesClass, error) {
				return c.rawAPI.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
					Peer: c.peer, MsgID: topicID, OffsetID: offsetID, Limit: limit,
				})
			})
		})
		if err != nil {
			// Si falla GetReplies, intentar GetHistory como fallback
			slog.Debug("messages.getReplies falló; se probará messages.getHistory", "topic_id", topicID, "offset_id", offsetID, "err", err)
			historyRes, hErr := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, topicID, topicTitle, func() (tg.MessagesMessagesClass, error) {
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
	result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, extension, func() (tg.MessagesMessagesClass, error) {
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
		result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, extension, func() (tg.MessagesMessagesClass, error) {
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

// isCancellation indica si err procede de la cancelación de un contexto. Un
// vencimiento (DeadlineExceeded) no cuenta: puede ser un timeout real de la
// descarga y reintentarlo multiplicaría la espera de los seguidores.
func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled)
}

// FetchChunk descarga un bloque específico de datos mediante MTProto upload.getFile.
//
// Las peticiones concurrentes del mismo chunk comparten una única descarga. Si
// quien la lidera cancela su contexto (p. ej. una interrupción de FUSE) pero el
// de un seguidor sigue vivo, el seguidor reintenta en lugar de heredar el error
// de cancelación ajeno. Lo mismo ocurre si el líder era una precarga que no
// esperó un FLOOD_WAIT y el seguidor sí puede esperarlo.
//
// Ante FLOOD_WAIT, la descarga espera como mucho cfg.ReadFloodWaitMax desde el
// inicio de la lectura; si no cabe, falla con un error que cumple
// errors.Is(err, floodwait.ErrExceeded).
func (c *Client) FetchChunk(ctx context.Context, file *model.FileItem, partIndex int, chunkSize int) ([]byte, error) {
	// El tope de FLOOD_WAIT se cuenta desde el inicio de la lectura. Si quien
	// llama (stream) ya lo registró, se conserva.
	ctx = floodwait.WithStart(ctx, time.Now())
	if err := c.waitUntilReady(ctx); err != nil {
		return nil, err
	}
	key := chunkRequestKey{fileID: file.ID, partIndex: partIndex, chunkSize: chunkSize}
	for {
		c.chunkMu.Lock()
		if flight := c.chunkFlights[key]; flight != nil {
			c.chunkMu.Unlock()
			select {
			case <-flight.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if flight.err != nil && isCancellation(flight.err) && ctx.Err() == nil {
				continue
			}
			// Una precarga no espera FLOOD_WAIT; un lector que sí puede esperar
			// reintenta como líder en lugar de heredar ese fallo.
			if floodwait.RetryableBy(ctx, flight.err) {
				continue
			}
			return flight.data, flight.err
		}
		flight := &chunkFlight{done: make(chan struct{})}
		c.chunkFlights[key] = flight
		c.chunkMu.Unlock()
		return c.leadChunkFlight(key, flight, func() ([]byte, error) {
			if c.botHelpers {
				return c.fetchChunkWithHelper(ctx, file, partIndex, chunkSize)
			}
			c.noteUserRead(file)
			return c.fetchChunkWithUserRetry(ctx, file, partIndex, chunkSize)
		})
	}
}

// noteUserRead registra en INFO, una vez por fichero, que el Userbot empieza a
// descargarlo. Vuelve a registrarse si el fichero lleva más de
// config.BotHelperIdleTimeout sin descargas (como las copias de los
// ayudantes, que se borran tras ese tiempo).
func (c *Client) noteUserRead(file *model.FileItem) {
	idle := c.cfg.BotHelperIdleTimeout
	if idle <= 0 {
		idle = 15 * time.Minute
	}
	now := time.Now()
	c.userReadMu.Lock()
	if c.userReads == nil {
		c.userReads = make(map[int64]time.Time)
	}
	last, seen := c.userReads[file.ID]
	c.userReads[file.ID] = now
	logIt := !seen || now.Sub(last) > idle
	if logIt {
		for id, t := range c.userReads {
			if now.Sub(t) > idle {
				delete(c.userReads, id)
			}
		}
	}
	c.userReadMu.Unlock()
	if logIt {
		slog.Info("Fichero solicitado: lo descarga el Userbot", "file", file.FileName)
	}
}

// leadChunkFlight ejecuta fetch como líder de flight y publica su resultado.
//
// El flight se libera siempre, también si fetch entra en pánico: el pánico se
// propaga a quien llama (que lo recupera en el borde FUSE o en la precarga),
// pero antes los seguidores reciben errChunkFetchAborted y la clave deja de
// quedar ocupada para siempre.
func (c *Client) leadChunkFlight(key chunkRequestKey, flight *chunkFlight, fetch func() ([]byte, error)) ([]byte, error) {
	var data []byte
	err := errChunkFetchAborted // lo que verían los seguidores si fetch no llega a volver
	defer func() {
		c.chunkMu.Lock()
		flight.data, flight.err = data, err
		delete(c.chunkFlights, key)
		close(flight.done)
		c.chunkMu.Unlock()
	}()
	data, err = fetch()
	return data, err
}

// PrefetchParallelism es cuántos chunks de file puede precargar FUSE en
// paralelo: los que admiten a la vez los bots ayudantes con copia de ese fichero
// (ver fetchChunkWithHelper) o, si no hay ninguno, el Userbot.
// Antes de que el cliente esté listo (o si la sesión terminó) devuelve 1 sin
// leer botHelpers ni helperBots.
func (c *Client) PrefetchParallelism(file *model.FileItem) int {
	if !c.ready.isReady() || file == nil {
		return 1
	}
	if c.botHelpers {
		c.helperMu.Lock()
		defer c.helperMu.Unlock()
		if state := c.helperFiles[file.ID]; state != nil && len(state.locations) > 0 {
			total := 0
			for bot := range state.locations {
				total += bot.downloadParallelism(file.DCID)
			}
			return total
		}
	}
	return c.downloadParallelism(file.DCID)
}
