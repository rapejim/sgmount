package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// Start arranca la conexión MTProto, autentica (bot o sesión) e inicializa el peer del canal.
func (c *Client) Start(ctx context.Context, onReady func(ctx context.Context) error) error {
	opts := telegram.Options{
		Logger: nil, // Usar logger por defecto o slog
	}

	authMethod := c.cfg.ActiveAuthMethod()

	if authMethod == model.AuthModeSession && c.cfg.StringSession != "" {
		// Inicializar almacenamiento de sesión con la clave proporcionada
		storage := &session.StorageMemory{}
		data := session.Data{}
		decoder := session.CompatibleData{}
		if err := decoder.UnmarshalString(c.cfg.StringSession, &data); err == nil {
			_ = storage.StoreSession(ctx, data)
			opts.SessionStorage = storage
		} else {
			slog.Warn("No se pudo decodificar TELEGRAM_STRING_SESSION como formato nativo de sesión. Se intentará conexión estándar.", "err", err)
		}
	}

	client := telegram.NewClient(c.cfg.APIID, c.cfg.APIHash, opts)
	c.client = client

	return client.Run(ctx, func(ctx context.Context) error {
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
	status, err := c.client.Auth().Status(ctx)
	if err != nil {
		return err
	}

	authMethod := c.cfg.ActiveAuthMethod()

	if status.Authorized {
		user, err := c.client.Self(ctx)
		if err == nil {
			slog.Info("Sesión autorizada preexistente activa", "username", user.Username, "user_id", user.ID)
			return nil
		}
	}

	if authMethod == model.AuthModeBot {
		slog.Info("Autenticando con Bot Token...")
		flow := auth.NewFlow(
			auth.Constant(c.cfg.BotToken, "", auth.SendCodeOptions{}),
			auth.SendCodeOptions{},
		)
		_ = flow // gotd tiene client.Auth().Bot directamente:
		if _, err := c.client.Auth().Bot(ctx, c.cfg.BotToken); err != nil {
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
	// Normalizar ID del canal/supergrupo
	rawID := c.cfg.ChatID
	var channelID int64
	if rawID < 0 {
		// Si viene con prefijo -100 (ej: -1001234567890 -> 1234567890)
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

	// Obtener información del canal
	chats, err := c.rawAPI.ChannelsGetChannels(ctx, []tg.InputChannelClass{
		&tg.InputChannel{
			ChannelID:  channelID,
			AccessHash: 0,
		},
	})
	if err != nil {
		// Si falla por access hash = 0, intentar resolver a través de diálogo
		dialogs, dErr := c.rawAPI.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			Limit:      100,
			OffsetPeer: &tg.InputPeerEmpty{},
		})
		if dErr == nil {
			if slice, ok := dialogs.AsModified(); ok {
				for _, chat := range slice.GetChats() {
					if ch, ok := chat.AsChannel(); ok && ch.ID == channelID {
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
		return fmt.Errorf("no se pudo resolver el supergrupo con ID %d: %w", c.cfg.ChatID, err)
	}

	if slice, ok := chats.AsModified(); ok && len(slice.GetChats()) > 0 {
		if ch, ok := slice.GetChats()[0].AsChannel(); ok {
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

	return fmt.Errorf("el chat con ID %d no es un canal o supergrupo válido", c.cfg.ChatID)
}

// FetchTopics obtiene la lista de temas del foro del supergrupo.
func (c *Client) FetchTopics(ctx context.Context) ([]*model.Topic, error) {
	if c.channel == nil {
		return nil, errors.New("canal de Telegram no inicializado")
	}

	res, err := c.rawAPI.ChannelsGetForumTopics(ctx, &tg.ChannelsGetForumTopicsRequest{
		Channel: c.channel,
		Limit:   100,
	})
	if err != nil {
		return nil, fmt.Errorf("error obteniendo temas de foro: %w", err)
	}

	topicsRes, ok := res.(*tg.MessagesForumTopics)
	if !ok {
		return nil, fmt.Errorf("respuesta de temas inesperada: %T", res)
	}

	var topics []*model.Topic
	for _, rawTopic := range topicsRes.Topics {
		if t, ok := rawTopic.(*tg.ForumTopic); ok {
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

	return topics, nil
}

// FetchFilesInTopic escanea el historial de mensajes de un tema y extrae los archivos multimedia compatibles.
func (c *Client) FetchFilesInTopic(ctx context.Context, topicID int) ([]*model.FileItem, error) {
	if c.peer == nil {
		return nil, errors.New("peer no configurado")
	}

	var files []*model.FileItem
	offsetID := 0
	limit := 100

	for {
		// Obtener historial para el hilo del tema (reply_to_msg_id = topicID)
		messagesRes, err := c.rawAPI.MessagesGetReplies(ctx, &tg.MessagesGetRepliesRequest{
			Peer:     c.peer,
			MsgID:    topicID,
			OffsetID: offsetID,
			Limit:    limit,
		})
		if err != nil {
			// Si falla GetReplies, intentar GetHistory como fallback
			historyRes, hErr := c.rawAPI.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{
				Peer:     c.peer,
				OffsetID: offsetID,
				Limit:    limit,
			})
			if hErr != nil {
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
		time.Sleep(100 * time.Millisecond)
	}

	return files, nil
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
		res, err := c.rawAPI.UploadGetFile(ctx, req)
		if err != nil {
			errStr := err.Error()
			if strings.Contains(errStr, "FLOOD_WAIT_") {
				var waitSec int
				fmt.Sscanf(strings.TrimPrefix(errStr, "FLOOD_WAIT_"), "%d", &waitSec)
				if waitSec <= 0 {
					waitSec = 5
				}
				slog.Warn("Telegram FLOOD_WAIT recibido, pausando peticiones", "segundos", waitSec)
				select {
				case <-time.After(time.Duration(waitSec) * time.Second):
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, fmt.Errorf("error en upload.getFile (part %d): %w", partIndex, err)
		}

		switch fileRes := res.(type) {
		case *tg.UploadFile:
			return fileRes.Bytes, nil
		case *tg.UploadFileCDNRedirect:
			return nil, errors.New("redirección a CDN no implementada en streaming directo")
		default:
			return nil, fmt.Errorf("tipo de respuesta inesperado para getFile: %T", res)
		}
	}

	return nil, fmt.Errorf("se superaron los reintentos para descargar el chunk %d", partIndex)
}
