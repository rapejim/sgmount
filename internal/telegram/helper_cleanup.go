package telegram

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/gotd/td/tg"
)

// Los IDs de los mensajes de chats privados comparten un único espacio por
// cuenta: un ID equivocado en messages.deleteMessages (con Revoke) borraría un
// mensaje de cualquier chat privado del Userbot, para ambas partes. Por eso
// sgmount solo borra un ID después de comprobar en Telegram que es un mensaje
// saliente, del chat privado con el bot ayudante y con el texto esperado
// (SGM-019).

const (
	// helperCleanupTimeout acota cada limpieza en segundo plano.
	helperCleanupTimeout = 15 * time.Second
	// helperTagLookupLimit son los mensajes recientes del chat del ayudante que
	// se revisan para encontrar una copia cuyo ID no se llegó a conocer.
	helperTagLookupLimit = 20
	// staleHelperPageSize y staleHelperMaxPages acotan la limpieza al arrancar.
	staleHelperPageSize = 100
	staleHelperMaxPages = 10
	// helperDeleteBatch es el máximo de IDs por messages.deleteMessages.
	helperDeleteBatch = 100
)

// helperTextMatch decide si el texto de un mensaje es uno de los que sgmount
// envía al chat de un ayudante y, por tanto, se puede borrar.
type helperTextMatch func(text string) bool

// exactHelperText acepta solo el texto exacto enviado.
func exactHelperText(want string) helperTextMatch {
	return func(text string) bool { return strings.TrimSpace(text) == want }
}

// staleHelperText acepta cualquier copia o prueba /start de sgmount.
func staleHelperText(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, helperCaptionPrefix) || strings.HasPrefix(text, "/start "+helperStartPrefix)
}

// helperPeerUserID devuelve el ID de usuario del bot de un peer de ayudante.
func helperPeerUserID(peer tg.InputPeerClass) (int64, bool) {
	user, ok := peer.(*tg.InputPeerUser)
	if !ok || user.UserID == 0 {
		return 0, false
	}
	return user.UserID, true
}

// ownHelperMessage indica si message es un mensaje saliente del Userbot en el
// chat privado con botUserID cuyo texto acepta match.
func ownHelperMessage(message tg.MessageClass, botUserID int64, match helperTextMatch) bool {
	msg, ok := message.(*tg.Message)
	if !ok || msg.ID <= 0 || !msg.Out {
		return false
	}
	peer, ok := msg.PeerID.(*tg.PeerUser)
	if !ok || peer.UserID != botUserID {
		return false
	}
	return match(msg.Message)
}

// newRandomID genera el random_id de un envío. Debe ser único: es lo que
// permite correlacionar la respuesta (UpdateMessageID) con este envío.
func newRandomID() (int64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, err
	}
	id := int64(binary.LittleEndian.Uint64(buf[:]) &^ (1 << 63))
	if id == 0 {
		id = 1
	}
	return id, nil
}

// sentMessageID devuelve el ID del mensaje enviado al chat de botUserID con el
// texto text y el random_id randomID, o 0 si la respuesta no permite
// identificarlo con seguridad. Nunca devuelve el ID de un mensaje de otro chat,
// entrante o con otro texto.
func sentMessageID(updates tg.UpdatesClass, botUserID int64, text string, randomID int64) int {
	var list []tg.UpdateClass
	switch value := updates.(type) {
	case *tg.UpdateShortSentMessage:
		// Respuesta directa a esta petición: no trae peer ni texto. El ID se
		// verifica igualmente contra Telegram antes de borrarlo.
		return value.ID
	case *tg.Updates:
		list = value.Updates
	case *tg.UpdatesCombined:
		list = value.Updates
	default:
		return 0
	}
	match := exactHelperText(text)
	byRandom := 0
	for _, update := range list {
		if value, ok := update.(*tg.UpdateMessageID); ok && randomID != 0 && value.RandomID == randomID {
			byRandom = value.ID
		}
	}
	candidate := 0
	for _, update := range list {
		value, ok := update.(*tg.UpdateNewMessage)
		if !ok {
			continue
		}
		msg, ok := value.Message.(*tg.Message)
		if !ok {
			continue
		}
		if byRandom > 0 && msg.ID == byRandom {
			// El random_id señala este mensaje: debe cumplir todo o se descarta.
			if ownHelperMessage(msg, botUserID, match) {
				return msg.ID
			}
			return 0
		}
		if candidate == 0 && byRandom == 0 && ownHelperMessage(msg, botUserID, match) {
			candidate = msg.ID
		}
	}
	if byRandom > 0 {
		return byRandom
	}
	return candidate
}

// deleteHelperMessages borra de forma segura los IDs indicados del chat
// privado con el ayudante botPeer. Antes consulta los mensajes con
// messages.getMessages y descarta (y registra) cualquier ID que no sea
// saliente, que pertenezca a otro chat o cuyo texto no acepte match.
// Devuelve cuántos mensajes se borraron.
func (c *Client) deleteHelperMessages(ctx context.Context, botPeer tg.InputPeerClass, ids []int, match helperTextMatch, reason string) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	botUserID, ok := helperPeerUserID(botPeer)
	if !ok {
		return 0, fmt.Errorf("peer de ayudante no válido (%T); no se borra nada", botPeer)
	}
	inputs := make([]tg.InputMessageClass, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			inputs = append(inputs, &tg.InputMessageID{ID: id})
		}
	}
	if len(inputs) == 0 {
		return 0, nil
	}
	result, err := c.rawAPI.MessagesGetMessages(ctx, inputs)
	if err != nil {
		return 0, fmt.Errorf("verificar mensajes antes de borrarlos: %w", err)
	}
	verified := make(map[int]bool, len(ids))
	for _, message := range messagesFromResult(result) {
		if ownHelperMessage(message, botUserID, match) {
			id, _, _ := messageIDAndDate(message)
			verified[id] = true
		}
	}
	safe := make([]int, 0, len(verified))
	var rejected []int
	for _, id := range ids {
		if verified[id] {
			safe = append(safe, id)
		} else {
			rejected = append(rejected, id)
		}
	}
	if len(rejected) > 0 {
		slog.Warn("Se descartó el borrado de mensajes que no son copias de sgmount en el chat del ayudante", "motivo", reason, "bot_user_id", botUserID, "ids", rejected)
	}
	return c.deleteVerifiedHelperMessages(ctx, safe)
}

// deleteVerifiedHelperMessages borra IDs ya comprobados con ownHelperMessage.
func (c *Client) deleteVerifiedHelperMessages(ctx context.Context, ids []int) (int, error) {
	deleted := 0
	for len(ids) > 0 {
		batch := ids[:min(len(ids), helperDeleteBatch)]
		ids = ids[len(batch):]
		if _, err := c.rawAPI.MessagesDeleteMessages(ctx, &tg.MessagesDeleteMessagesRequest{Revoke: true, ID: batch}); err != nil {
			return deleted, err
		}
		deleted += len(batch)
	}
	return deleted, nil
}

// findHelperMessages busca en los mensajes recientes del chat del ayudante los
// salientes de sgmount que acepta match. Recorre como mucho maxPages páginas.
func (c *Client) findHelperMessages(ctx context.Context, botPeer tg.InputPeerClass, match helperTextMatch, pageSize, maxPages int) ([]int, error) {
	botUserID, ok := helperPeerUserID(botPeer)
	if !ok {
		return nil, fmt.Errorf("peer de ayudante no válido (%T)", botPeer)
	}
	var ids []int
	offsetID := 0
	for page := 0; page < maxPages; page++ {
		result, err := c.rawAPI.MessagesGetHistory(ctx, &tg.MessagesGetHistoryRequest{Peer: botPeer, OffsetID: offsetID, Limit: pageSize})
		if err != nil {
			return ids, err
		}
		messages := messagesFromResult(result)
		lowest := 0
		for _, message := range messages {
			id, _, ok := messageIDAndDate(message)
			if !ok {
				continue
			}
			if lowest == 0 || id < lowest {
				lowest = id
			}
			if ownHelperMessage(message, botUserID, match) {
				ids = append(ids, id)
			}
		}
		if len(messages) < pageSize || lowest == 0 {
			break
		}
		offsetID = lowest
	}
	return ids, nil
}

// purgeHelperCopies borra las copias de un fichero en los chats de los
// ayudantes: las de ID conocido, previa verificación, y, para los bots a los
// que se intentó enviar sin conocer el ID, las que se encuentren en su
// historial reciente con la etiqueta exacta del fichero.
func (c *Client) purgeHelperCopies(ctx context.Context, fileName string, tag string, known map[*Client]int, attempted []*Client, reason string) {
	match := exactHelperText(tag)
	deleted := 0
	for _, bot := range attempted {
		if bot == nil || bot.helperPeer == nil {
			continue
		}
		var (
			n   int
			err error
		)
		if id := known[bot]; id > 0 {
			n, err = c.deleteHelperMessages(ctx, bot.helperPeer, []int{id}, match, reason)
		} else {
			var ids []int
			ids, err = c.findHelperMessages(ctx, bot.helperPeer, match, helperTagLookupLimit, 1)
			if err == nil {
				n, err = c.deleteVerifiedHelperMessages(ctx, ids)
			}
		}
		deleted += n
		if err != nil {
			slog.Warn("No se pudo limpiar la copia privada del ayudante", "motivo", reason, "bot", bot.botUsername, "file", fileName, "err", err)
		}
		if archiveErr := c.archiveHelperPeer(ctx, bot.helperPeer); archiveErr != nil {
			slog.Warn("No se pudo mantener archivado el chat del ayudante tras la limpieza", "bot", bot.botUsername, "err", archiveErr)
		}
	}
	slog.Info("Copias privadas de ayudantes eliminadas", "motivo", reason, "file", fileName, "borradas", deleted, "bots", len(attempted))
}

// startHelperPurge lanza purgeHelperCopies en segundo plano con un contexto
// propio: debe completarse aunque se haya cancelado la lectura que la provoca.
// Se llama con helperMu tomado, para que quien retire el estado de helperFiles
// y quien espere en helperCleanupWG vean siempre la limpieza ya registrada.
func (c *Client) startHelperPurge(fileName string, tag string, known map[*Client]int, attempted []*Client, reason string) {
	c.helperCleanupWG.Add(1)
	go func() {
		defer c.helperCleanupWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), helperCleanupTimeout)
		defer cancel()
		c.purgeHelperCopies(ctx, fileName, tag, known, attempted, reason)
	}()
}

// snapshotHelperCopies copia, con helperMu tomado, los datos necesarios para
// purgar las copias de state.
func snapshotHelperCopies(state *helperFileState) (map[*Client]int, []*Client) {
	known := make(map[*Client]int, len(state.messageID))
	for bot, id := range state.messageID {
		known[bot] = id
	}
	attempted := make([]*Client, 0, len(state.attempted))
	for bot := range state.attempted {
		attempted = append(attempted, bot)
	}
	return known, attempted
}

// cleanStaleHelperMessages borra al arrancar las copias y pruebas /start que
// una ejecución anterior dejó en el chat del ayudante (p. ej. si el proceso
// murió). Revisa hasta staleHelperMaxPages páginas del historial.
func (c *Client) cleanStaleHelperMessages(ctx context.Context, bot *Client) error {
	ids, err := c.findHelperMessages(ctx, bot.helperPeer, staleHelperText, staleHelperPageSize, staleHelperMaxPages)
	if len(ids) > 0 {
		slog.Warn("Copias huérfanas de sgmount detectadas en el chat del ayudante; se eliminarán", "bot", bot.botUsername, "mensajes", len(ids))
		deleted, deleteErr := c.deleteVerifiedHelperMessages(ctx, ids)
		if deleteErr != nil {
			return deleteErr
		}
		slog.Info("Copias huérfanas del ayudante eliminadas al arrancar", "bot", bot.botUsername, "borradas", deleted)
	}
	return err
}
