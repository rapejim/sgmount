package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/rapejim/sgmount/internal/logging"
	"github.com/rapejim/sgmount/internal/model"
)

// ErrTooManyChanges indica que Telegram no puede dar los cambios desde el punto
// guardado, o que son tantos que sale mejor una búsqueda completa.
var ErrTooManyChanges = errors.New("los cambios acumulados en Telegram exigen una búsqueda completa")

const (
	// changesPageSize es el máximo que Telegram recomienda a un usuario.
	changesPageSize = 100
	// changesMaxPages acota un ciclo de cambios: a partir de ahí cuesta tanto
	// como una búsqueda completa.
	changesMaxPages = 100
	// topicsByIDPageSize es el máximo de temas por petición.
	topicsByIDPageSize = 100
)

// Changes es lo ocurrido en el supergrupo desde un punto guardado.
type Changes struct {
	// Point es el punto desde el que pedir los cambios siguientes.
	Point int
	// Files tiene, por ID de mensaje, el fichero compatible de cada mensaje
	// nuevo o editado, o nil si el mensaje se borró o ya no lleva ninguno.
	Files map[int]*model.FileItem
	// Deleted son los ID de los mensajes borrados. Borrar un tema borra
	// también el mensaje que lo creó, que tiene el ID del tema.
	Deleted map[int]bool
	// EditedTopics son los temas a los que se cambió el título u otro dato.
	EditedTopics map[int]bool
}

// CurrentPoint devuelve el punto actual del historial de cambios del
// supergrupo. Para no perder nada hay que pedirlo antes de una búsqueda
// completa, no después.
func (c *Client) CurrentPoint(ctx context.Context) (int, error) {
	if c.channel == nil {
		return 0, errors.New("canal de Telegram no inicializado")
	}
	result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, "punto de sincronización", func() (*tg.MessagesChatFull, error) {
		return logTelegramRequest("channels.getFullChannel", nil, func() (*tg.MessagesChatFull, error) {
			return c.rawAPI.ChannelsGetFullChannel(ctx, c.channel)
		})
	})
	if err != nil {
		return 0, fmt.Errorf("error obteniendo el punto de sincronización: %w", err)
	}
	full, ok := result.FullChat.(*tg.ChannelFull)
	if !ok || full.Pts <= 0 {
		return 0, errors.New("la respuesta de Telegram no incluye el punto de sincronización")
	}
	return full.Pts, nil
}

// ChangesSince devuelve los cambios del supergrupo desde point. Falla con
// ErrTooManyChanges si hace falta una búsqueda completa.
func (c *Client) ChangesSince(ctx context.Context, point int) (*Changes, error) {
	if c.channel == nil {
		return nil, errors.New("canal de Telegram no inicializado")
	}
	changes := &Changes{Point: point, Files: map[int]*model.FileItem{}, Deleted: map[int]bool{}, EditedTopics: map[int]bool{}}
	for page := 0; page < changesMaxPages; page++ {
		result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, "cambios del grupo", func() (tg.UpdatesChannelDifferenceClass, error) {
			return logTelegramRequest("updates.getChannelDifference", []any{"pts", changes.Point, "limit", changesPageSize}, func() (tg.UpdatesChannelDifferenceClass, error) {
				return c.rawAPI.UpdatesGetChannelDifference(ctx, &tg.UpdatesGetChannelDifferenceRequest{
					Channel: c.channel, Filter: &tg.ChannelMessagesFilterEmpty{}, Pts: changes.Point, Limit: changesPageSize,
				})
			})
		})
		if tgerr.Is(err, "PERSISTENT_TIMESTAMP_INVALID", "PERSISTENT_TIMESTAMP_EMPTY") {
			return nil, fmt.Errorf("%w: %w", ErrTooManyChanges, err)
		}
		if err != nil {
			return nil, fmt.Errorf("error obteniendo los cambios del grupo: %w", err)
		}
		switch diff := result.(type) {
		case *tg.UpdatesChannelDifferenceEmpty:
			changes.Point = diff.Pts
			return changes, nil
		case *tg.UpdatesChannelDifference:
			for _, message := range diff.NewMessages {
				c.addMessageChange(changes, message)
			}
			for _, update := range diff.OtherUpdates {
				switch update := update.(type) {
				case *tg.UpdateNewChannelMessage:
					c.addMessageChange(changes, update.Message)
				case *tg.UpdateEditChannelMessage:
					c.addMessageChange(changes, update.Message)
				}
			}
			// Los borrados van al final: el ID de un mensaje nunca se reutiliza,
			// así que uno borrado no puede volver a aparecer después.
			for _, update := range diff.OtherUpdates {
				if deleted, ok := update.(*tg.UpdateDeleteChannelMessages); ok {
					for _, id := range deleted.Messages {
						changes.Files[id] = nil
						changes.Deleted[id] = true
					}
				}
			}
			if diff.Final {
				changes.Point = diff.Pts
				return changes, nil
			}
			if diff.Pts <= changes.Point {
				return nil, fmt.Errorf("los cambios del grupo no avanzan desde el punto %d", changes.Point)
			}
			changes.Point = diff.Pts
		case *tg.UpdatesChannelDifferenceTooLong:
			return nil, ErrTooManyChanges
		default:
			return nil, fmt.Errorf("respuesta inesperada al pedir los cambios del grupo: %T", result)
		}
	}
	return nil, ErrTooManyChanges
}

// addMessageChange anota un mensaje nuevo o editado.
func (c *Client) addMessageChange(changes *Changes, messageClass tg.MessageClass) {
	switch message := messageClass.(type) {
	case *tg.Message:
		if changes.Deleted[message.ID] {
			return
		}
		// Un nil retira el fichero que el mensaje tuviera antes de editarse.
		changes.Files[message.ID] = c.fileFromMessage(message)
	case *tg.MessageService:
		if _, ok := message.Action.(*tg.MessageActionTopicEdit); !ok {
			return
		}
		if topicID := replyTopicID(message.ReplyTo); topicID != 0 {
			changes.EditedTopics[topicID] = true
		}
	}
}

// FetchTopicsByID devuelve los temas pedidos que existen y no están excluidos
// por la configuración.
func (c *Client) FetchTopicsByID(ctx context.Context, ids []int) ([]*model.Topic, error) {
	if c.peer == nil {
		return nil, errors.New("peer no configurado")
	}
	var topics []*model.Topic
	for len(ids) > 0 {
		batch := ids[:min(len(ids), topicsByIDPageSize)]
		ids = ids[len(batch):]
		result, err := retryFloodWait(ctx, c.cfg.SyncFloodWaitMax, 0, "temas por ID", func() (*tg.MessagesForumTopics, error) {
			return logTelegramRequest("messages.getForumTopicsByID", []any{"topics", len(batch)}, func() (*tg.MessagesForumTopics, error) {
				return c.rawAPI.MessagesGetForumTopicsByID(ctx, &tg.MessagesGetForumTopicsByIDRequest{Peer: c.peer, Topics: batch})
			})
		})
		if err != nil {
			return nil, fmt.Errorf("error obteniendo temas por ID: %w", err)
		}
		for _, item := range result.Topics {
			if topic, ok := item.(*tg.ForumTopic); ok {
				if included := c.includedTopic(topic); included != nil {
					topics = append(topics, included)
				}
			}
		}
	}
	return topics, nil
}

// includedTopic convierte un tema de Telegram, o devuelve nil si está excluido
// por la configuración.
func (c *Client) includedTopic(topic *tg.ForumTopic) *model.Topic {
	if c.cfg.IsTopicExcluded(topic.ID, topic.Title) {
		slog.Debug("Tema excluido según configuración", "id", topic.ID, "title", topic.Title)
		return nil
	}
	date := unixTime(topic.Date)
	return &model.Topic{ID: topic.ID, Title: topic.Title, IconColor: topic.IconColor, CreatedAt: date, UpdatedAt: date}
}

// fileFromMessage devuelve el fichero de un mensaje si su extensión está
// incluida en la configuración, o nil.
func (c *Client) fileFromMessage(message *tg.Message) *model.FileItem {
	media, ok := message.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return nil
	}
	fileName := ""
	for _, attr := range doc.Attributes {
		if attr, ok := attr.(*tg.DocumentAttributeFilename); ok {
			fileName = attr.FileName
			break
		}
	}
	if fileName == "" || !c.cfg.IsExtensionIncluded(fileName) {
		return nil
	}
	topicID := replyTopicID(message.ReplyTo)
	if topicID == 0 {
		// El mensaje que crea un tema es a la vez el identificador del tema.
		topicID = message.ID
	}
	logging.Verbose("Fichero encontrado en un mensaje", "message_id", message.ID, "topic_id", topicID, "file_name", fileName)
	return &model.FileItem{
		ID: doc.ID, AccessHash: doc.AccessHash, FileReference: doc.FileReference,
		MessageID: message.ID, TopicID: topicID, FileName: fileName,
		FileSize: doc.Size, MimeType: doc.MimeType, DCID: doc.DCID,
		Date: unixTime(doc.Date),
	}
}

// replyTopicID devuelve el tema al que pertenece un mensaje según su cabecera
// de respuesta, o 0 si no tiene.
func replyTopicID(header tg.MessageReplyHeaderClass) int {
	reply, ok := header.(*tg.MessageReplyHeader)
	if !ok {
		return 0
	}
	if reply.ReplyToTopID != 0 {
		return reply.ReplyToTopID
	}
	return reply.ReplyToMsgID
}
