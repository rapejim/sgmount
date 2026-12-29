package telegram

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rapejim/sgmount/internal/floodwait"
	"github.com/rapejim/sgmount/internal/model"
)

const helperCaptionPrefix = "sgm1_"

// ErrShortChunk indica que Telegram devolvió un chunk con una longitud distinta
// de la esperada.
var ErrShortChunk = errors.New("chunk de tamaño inesperado")

const helperStartPrefix = "sgmh1_"

type helperIncoming struct {
	bot     *Client
	message *tg.Message
}

type helperFileState struct {
	tag       string
	fileName  string // nombre del fichero, para los logs
	locations map[*Client]*helperLocation
	messageID map[*Client]int
	// attempted son los bots a los que se intentó enviar la copia, se conozca
	// o no el ID resultante: la limpieza debe revisarlos todos.
	attempted map[*Client]struct{}
	// chunks son los chunks pedidos desde que se creó el estado (se retira
	// tras config.BotHelperIdleTimeout sin uso).
	chunks int
	// busy son las descargas en curso de cada bot para este fichero.
	busy map[*Client]int
	// tried son los bots a los que ya se reenvió (o se intentó reenviar) el
	// fichero; forwarding indica que hay un reenvío en curso (uno a la vez) y
	// forwardingTo, a qué bot.
	tried        map[*Client]struct{}
	forwarding   bool
	forwardingTo *Client
	// lastCopyAt es cuándo recibió su copia el último bot añadido.
	lastCopyAt time.Time
	// lastUrgentAt es cuándo se lanzó el último reenvío urgente tras un fallo:
	// como mucho uno cada config.BotHelperScaleInterval.
	lastUrgentAt time.Time
	active       int
	lastUsed     time.Time
	timer        *time.Timer
}

type helperLocation struct {
	id            int64
	accessHash    int64
	fileReference []byte
}

// newHelperClient crea el cliente de un bot ayudante. Recibe una configuración
// reducida (config.HelperConfig): solo su token y sin la sesión del Userbot.
func (c *Client) newHelperClient(token string) *Client {
	bot := NewClient(c.cfg.HelperConfig(token))
	bot.isHelper = true
	return bot
}

// startHelpers tests the private user-to-bot path with a real incoming update.
// Failure is non-fatal: all reads continue to use the user session.
func (c *Client) startHelpers(ctx context.Context) {
	if len(c.cfg.BotTokens) == 0 {
		slog.Info("No hay bots ayudantes configurados; el Userbot descargará los chunks")
		return
	}
	type helperResult struct {
		bot *Client
		err error
	}
	if c.selfID == 0 {
		self, err := c.client.Self(ctx)
		if err != nil {
			slog.Error("No se pudo obtener el ID del Userbot; se usará únicamente la sesión de usuario", "err", err)
			return
		}
		c.selfID = self.ID
	}
	results := make(chan helperResult, len(c.cfg.BotTokens))
	for _, token := range c.cfg.BotTokens {
		bot := c.newHelperClient(token)
		bot.selfID = c.selfID
		botCtx, cancel := context.WithCancel(ctx)
		bot.helperCancel = cancel
		bot.onHelperIncoming = c.routeHelperIncoming
		bot.helperHandshake = make(chan *tg.Message, 8)
		go func(b *Client) {
			reported := false
			err := b.runHelper(botCtx, func() error {
				if err := c.checkHelperDM(botCtx, b); err != nil {
					return err
				}
				results <- helperResult{bot: b}
				reported = true
				<-botCtx.Done()
				return nil
			})
			if !reported && err != nil && ctx.Err() == nil {
				results <- helperResult{err: err}
			}
		}(bot)
	}
	for remaining := len(c.cfg.BotTokens); remaining > 0; remaining-- {
		select {
		case result := <-results:
			if result.err != nil {
				slog.Warn("Bot ayudante no disponible en el chat privado con el Userbot; se omitirá", "err", result.err)
				continue
			}
			bot := result.bot
			c.helperBots = append(c.helperBots, bot)
			slog.Info("Bot ayudante disponible", "bot", bot.botUsername)
		case <-ctx.Done():
			for _, bot := range c.helperBots {
				if bot.helperCancel != nil {
					bot.helperCancel()
				}
			}
			return
		}
	}
	c.botHelpers = len(c.helperBots) > 0
	if !c.botHelpers {
		slog.Error("Ningún bot ayudante pudo recibir mensajes privados del Userbot; se usará únicamente la sesión de usuario")
		return
	}
	slog.Info("Descarga asistida por bots activada", "bots", len(c.helperBots), "idle_timeout", c.cfg.BotHelperIdleTimeout)
}

func (c *Client) runHelper(ctx context.Context, onReady func() error) error {
	opts := telegram.Options{UpdateHandler: telegram.UpdateHandlerFunc(func(_ context.Context, updates tg.UpdatesClass) error {
		for _, message := range helperMessages(updates) {
			if message == nil || message.Out || !fromUser(message, c.selfID) {
				// Cualquiera puede escribir a un bot: solo se atienden los
				// mensajes del Userbot y el resto se ignora sin registrar
				// nada, para que no sirvan para inundar los logs.
				continue
			}
			if c.onHelperIncoming != nil {
				c.onHelperIncoming(helperIncoming{bot: c, message: message})
			}
		}
		return nil
	})}
	c.client = telegram.NewClient(c.cfg.APIID, c.cfg.APIHash, opts)
	return c.client.Run(ctx, func(ctx context.Context) error {
		c.rawAPI = tg.NewClient(c.client)
		c.useFileServers(c.client)
		if _, err := c.client.Auth().Bot(ctx, c.cfg.BotTokens[0]); err != nil {
			return fmt.Errorf("autenticación del bot: %w", err)
		}
		self, err := c.client.Self(ctx)
		if err != nil {
			return fmt.Errorf("resolución de identidad del bot: %w", err)
		}
		c.botUsername = self.Username
		if c.botUsername == "" {
			return errors.New("el bot no tiene username público")
		}
		return onReady()
	})
}

func (c *Client) routeHelperIncoming(incoming helperIncoming) {
	caption := strings.TrimSpace(incoming.message.Message)
	if strings.HasPrefix(caption, "/start ") && incoming.bot.helperHandshake != nil {
		select {
		case incoming.bot.helperHandshake <- incoming.message:
		default:
		}
		return
	}
	c.helperMu.Lock()
	waiter := c.helperWaiters[caption]
	c.helperMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- incoming:
		default:
		}
	}
	// Un mensaje que no espera nadie (p. ej. una copia que llega tarde) se
	// descarta: la limpieza por etiqueta borra después esas copias.
}

// fromUser indica si message lo envió el usuario userID. En los chats
// privados Telegram suele omitir from_id y el remitente es el propio chat.
func fromUser(message *tg.Message, userID int64) bool {
	if userID == 0 {
		return false
	}
	peer := message.PeerID
	if from, ok := message.GetFromID(); ok {
		peer = from
	}
	user, ok := peer.(*tg.PeerUser)
	return ok && user.UserID == userID
}

func helperMessages(updates tg.UpdatesClass) []*tg.Message {
	var result []*tg.Message
	add := func(update tg.UpdateClass) {
		if value, ok := update.(*tg.UpdateNewMessage); ok {
			if message, ok := value.Message.(*tg.Message); ok {
				result = append(result, message)
			}
		}
	}
	switch value := updates.(type) {
	case *tg.Updates:
		for _, update := range value.Updates {
			add(update)
		}
	case *tg.UpdatesCombined:
		for _, update := range value.Updates {
			add(update)
		}
	case *tg.UpdateShort:
		add(value.Update)
	case *tg.UpdateShortMessage:
		result = append(result, &tg.Message{ID: value.ID, Message: value.Message, Out: value.Out, PeerID: &tg.PeerUser{UserID: value.UserID}})
	}
	return result
}

func (c *Client) checkHelperDM(ctx context.Context, bot *Client) error {
	resolved, err := c.rawAPI.ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{Username: bot.botUsername})
	if err != nil {
		return fmt.Errorf("resolver @%s desde el Userbot: %w", bot.botUsername, err)
	}
	var botPeer tg.InputPeerClass
	for _, user := range resolved.Users {
		if u, ok := user.(*tg.User); ok && u.Username == bot.botUsername {
			botPeer = &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}
			break
		}
	}
	if botPeer == nil {
		return fmt.Errorf("la respuesta de Telegram no incluye el peer de @%s", bot.botUsername)
	}
	bot.helperPeer = botPeer
	botUserID, _ := helperPeerUserID(botPeer)
	if err := c.cleanStaleHelperMessages(ctx, bot); err != nil {
		slog.Warn("No se pudieron limpiar mensajes antiguos de sgmount en el chat del ayudante", "bot", bot.botUsername, "err", err)
	}
	var nonceBytes [12]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return err
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	text := "/start " + helperStartPrefix + nonce
	randomID, err := newRandomID()
	if err != nil {
		return err
	}
	sent, err := logTelegramRequest("messages.sendMessage.helper_handshake", []any{"bot", bot.botUsername}, func() (tg.UpdatesClass, error) {
		return c.rawAPI.MessagesSendMessage(ctx, &tg.MessagesSendMessageRequest{Peer: botPeer, Message: text, RandomID: randomID})
	})
	if err != nil {
		return fmt.Errorf("enviar prueba privada: %w", err)
	}
	startMessageID := sentMessageID(sent, botUserID, text, randomID)
	// Enviar un mensaje puede sacar el diálogo del archivo; volver a archivarlo
	// enseguida reduce al mínimo el tiempo durante el que aparece en la lista.
	if archiveErr := c.archiveHelperPeer(ctx, botPeer); archiveErr != nil {
		slog.Warn("No se pudo archivar el chat privado del ayudante tras enviar /start", "bot", bot.botUsername, "err", archiveErr)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if startMessageID > 0 {
			if _, deleteErr := c.deleteHelperMessages(cleanupCtx, botPeer, []int{startMessageID}, exactHelperText(text), "prueba /start"); deleteErr != nil {
				slog.Warn("No se pudo borrar el mensaje de prueba /start del ayudante", "bot", bot.botUsername, "err", deleteErr)
			}
		} else {
			slog.Warn("No se pudo identificar el mensaje saliente /start para borrarlo", "bot", bot.botUsername)
		}
		if archiveErr := c.archiveHelperPeer(cleanupCtx, botPeer); archiveErr != nil {
			slog.Warn("No se pudo archivar el chat privado del ayudante", "bot", bot.botUsername, "err", archiveErr)
		}
	}()
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	for {
		select {
		case message := <-bot.helperHandshake:
			if strings.Contains(message.Message, nonce) {
				return nil
			}
		case <-timer.C:
			return errors.New("el bot no recibió la prueba privada del Userbot en 12 segundos")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *Client) archiveHelperPeer(ctx context.Context, peer tg.InputPeerClass) error {
	resp, err := c.rawAPI.MessagesGetPeerDialogs(ctx, []tg.InputDialogPeerClass{&tg.InputDialogPeer{Peer: peer}})
	if err != nil {
		return err
	}
	var userID int64
	if input, ok := peer.(*tg.InputPeerUser); ok {
		userID = input.UserID
	}
	for _, dialogClass := range resp.Dialogs {
		dialog, ok := dialogClass.(*tg.Dialog)
		if !ok {
			continue
		}
		peerUser, ok := dialog.Peer.(*tg.PeerUser)
		if !ok || peerUser.UserID != userID {
			continue
		}
		if folderID, hasFolder := dialog.GetFolderID(); hasFolder && folderID == 1 {
			return nil
		}
		_, err := c.rawAPI.FoldersEditPeerFolders(ctx, []tg.InputFolderPeer{{Peer: peer, FolderID: 1}})
		return err
	}
	return errors.New("la respuesta de Telegram no incluye el diálogo privado del bot")
}

func (c *Client) fetchChunkWithUser(ctx context.Context, file *model.FileItem, partIndex, chunkSize int) ([]byte, error) {
	data, err := c.fetchChunkAt(ctx, file, partIndex, chunkSize, &helperLocation{id: file.ID, accessHash: file.AccessHash, fileReference: file.FileReference})
	if !isFileReferenceExpired(err) {
		return data, err
	}
	if refreshErr := c.refreshFileReference(ctx, file); refreshErr != nil {
		return nil, fmt.Errorf("FILE_REFERENCE_EXPIRED y no se pudo renovar la referencia: %w", refreshErr)
	}
	return c.fetchChunkAt(ctx, file, partIndex, chunkSize, &helperLocation{id: file.ID, accessHash: file.AccessHash, fileReference: file.FileReference})
}

func isFileReferenceExpired(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FILE_REFERENCE_EXPIRED")
}

func (c *Client) refreshFileReference(ctx context.Context, file *model.FileItem) error {
	if c.channel == nil {
		return errors.New("canal de origen no configurado")
	}
	result, err := c.rawAPI.ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: c.channel,
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: file.MessageID}},
	})
	if err != nil {
		return err
	}
	for _, item := range messagesFromResult(result) {
		message, ok := item.(*tg.Message)
		if !ok || message.ID != file.MessageID {
			continue
		}
		media, ok := message.Media.(*tg.MessageMediaDocument)
		if !ok {
			continue
		}
		doc, ok := media.Document.(*tg.Document)
		if !ok || doc.ID != file.ID {
			continue
		}
		file.AccessHash = doc.AccessHash
		file.FileReference = append(file.FileReference[:0], doc.FileReference...)
		return nil
	}
	return fmt.Errorf("no se encontró el documento %d en el mensaje %d", file.ID, file.MessageID)
}

// readFloodDeadline devuelve hasta cuándo puede esperar FLOOD_WAIT la lectura
// en curso: cfg.ReadFloodWaitMax desde su inicio (floodwait.WithStart).
func (c *Client) readFloodDeadline(ctx context.Context) time.Time {
	start, ok := floodwait.Start(ctx)
	if !ok {
		start = time.Now()
	}
	return start.Add(c.cfg.ReadFloodWaitMax)
}

func (c *Client) fetchChunkAt(ctx context.Context, file *model.FileItem, partIndex, chunkSize int, loc *helperLocation) ([]byte, error) {
	if c.isHelper {
		// Las lecturas pasan por delante de la precarga (que no admite esperas).
		if err := c.chunkSlot.acquire(ctx, floodwait.WaitAllowed(ctx), c.downloadParallelism(file.DCID)); err != nil {
			return nil, err
		}
		defer func() { c.chunkSlot.release(c.downloadParallelism(file.DCID)) }()
	}
	offset := int64(partIndex) * int64(chunkSize)
	req := &tg.UploadGetFileRequest{Location: &tg.InputDocumentFileLocation{ID: loc.id, AccessHash: loc.accessHash, FileReference: loc.fileReference}, Offset: offset, Limit: chunkSize}
	deadline := c.readFloodDeadline(ctx)
	// Un bot ayudante nunca espera: otro bot o el Userbot pueden servir el chunk.
	gateCtx := ctx
	if c.isHelper {
		gateCtx = floodwait.WithoutWait(ctx)
	}
	for attempt := 1; ; attempt++ {
		// Con un FLOOD_WAIT activo no se lanza la petición: se espera si cabe en
		// el tope o se falla en el acto, sin gastar otra petición en Telegram.
		if err := c.floodGate.Admit(gateCtx, deadline); err != nil {
			if errors.Is(err, floodwait.ErrExceeded) {
				slog.Debug("Descarga de chunk rechazada por FLOOD_WAIT activo", "file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "helper", c.isHelper, "err", err)
			}
			return nil, err
		}
		res, err := c.getFileWithTimeout(ctx, file, partIndex, attempt, req)
		if err != nil {
			if wait, ok := FloodWaitDuration(err); ok {
				c.floodGate.Note(wait)
				slog.Warn("Telegram ha limitado las descargas de chunks (FLOOD_WAIT)", "file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "espera", wait, "helper", c.isHelper, "bot", c.botUsername)
				continue
			}
			return nil, err
		}
		switch value := res.(type) {
		case *tg.UploadFile:
			// Un bloque de longitud distinta a la esperada daría un vídeo
			// truncado o corrupto: se reintenta una vez y, si
			// persiste, es un error (otro bot o el Userbot pueden servirlo).
			if want := file.ChunkLen(partIndex, chunkSize); len(value.Bytes) != want {
				err := fmt.Errorf("%w: %d bytes, se esperaban %d", ErrShortChunk, len(value.Bytes), want)
				if attempt < 2 {
					slog.Warn("Telegram devolvió un chunk de tamaño inesperado; se reintenta", "file_name", file.FileName, "part_index", partIndex, "helper", c.isHelper, "err", err)
					continue
				}
				return nil, err
			}
			return value.Bytes, nil
		case *tg.UploadFileCDNRedirect:
			return nil, errors.New("redirección a CDN no implementada")
		default:
			return nil, fmt.Errorf("tipo inesperado en upload.getFile: %T", res)
		}
	}
}

// chunkRequestTimeout acota cada upload.getFile. Sin tope, una petición que se
// queda sin respuesta (p. ej. en la conexión de un bot) bloquea para siempre
// el turno de ese bot y la lectura que la espera, sin dejar rastro en los
// logs. Cabe dos veces en READ_FLOOD_WAIT_MAX_SECONDS (60 s por defecto), así
// que una lectura aún puede reintentar el chunk con otro bot o el Userbot.
// chunkRequestSlow es a partir de cuándo se avisa de que sigue sin respuesta.
var (
	chunkRequestTimeout = 30 * time.Second
	chunkRequestSlow    = 10 * time.Second
)

// errChunkTimeout indica que upload.getFile no respondió en chunkRequestTimeout.
var errChunkTimeout = errors.New("upload.getFile sin respuesta en el tiempo máximo")

// getFileWithTimeout lanza upload.getFile con un tiempo máximo
// (chunkRequestTimeout) y avisa en WARN si tarda más de chunkRequestSlow. Si
// se agota el tiempo sin que se haya cancelado ctx, devuelve errChunkTimeout.
func (c *Client) getFileWithTimeout(ctx context.Context, file *model.FileItem, partIndex, attempt int, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	reqCtx, cancel := context.WithTimeout(ctx, chunkRequestTimeout)
	defer cancel()
	started := time.Now()
	slow := time.AfterFunc(chunkRequestSlow, func() {
		slog.Warn("Telegram tarda en responder a la descarga de un chunk", "file", file.FileName, "part", partIndex, "quien", c.downloaderName(), "esperando", time.Since(started).Round(time.Second))
	})
	defer slow.Stop()
	res, err := logTelegramRequest("upload.getFile", []any{"file_name", file.FileName, "file_id", file.ID, "part_index", partIndex, "attempt", attempt, "quien", c.downloaderName()}, func() (tg.UploadFileClass, error) { return c.uploadGetFile(reqCtx, file.DCID, req) })
	if err != nil && ctx.Err() == nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
		slog.Warn("Telegram no respondió a la descarga de un chunk; se cancela y se reintenta", "file", file.FileName, "part", partIndex, "quien", c.downloaderName(), "tiempo_maximo", chunkRequestTimeout)
		return nil, fmt.Errorf("%w (%s): %v", errChunkTimeout, chunkRequestTimeout, err)
	}
	return res, err
}

// downloaderName es el nombre de esta cuenta para los logs.
func (c *Client) downloaderName() string {
	if c.isHelper {
		return c.botUsername
	}
	return "el Userbot"
}

// fetchChunkWithHelper descarga un chunk repartiendo la carga entre el Userbot
// y los bots ayudantes, reenviando el fichero a los bots solo cuando hace falta:
//
//  1. Mientras el fichero lleva config.BotHelperMinChunks chunks o menos en el
//     periodo de inactividad, lo descarga el Userbot. Así las lecturas cortas
//     (ffprobe al analizar la biblioteca) no reenvían nada.
//  2. Al superarlo, se reenvía a un bot y, mientras llega la copia, el chunk
//     lo descarga el Userbot para no hacer esperar a la lectura.
//  3. Se añade otro bot solo si llega una petición, todos los bots con copia
//     no admiten más descargas de ese fichero a la vez
//     (downloadParallelism) y han pasado
//     config.BotHelperScaleInterval desde que llegó la última copia.
//
// Los fallos se tratan según su causa:
//
//   - Un error temporal de Telegram con esa parte del fichero (p. ej. "-503:
//     Timeout") no es culpa del bot: se reintenta con una espera creciente,
//     sin pausar el bot ni reenviar el fichero (ver retryTransientChunk).
//   - Un FLOOD_WAIT del bot lo pausa solo lo que dure la espera, y el chunk lo
//     descarga otro bot con copia o el Userbot, sin reenvíos urgentes.
//   - Cualquier otro fallo pausa el bot config.BotHelperErrorPause y el
//     chunk se pide a otro bot con copia; si no hay, se reenvía a otro bot
//     (como mucho un reenvío urgente por fichero cada
//     config.BotHelperScaleInterval). El Userbot es el último recurso, y
//     si está en FLOOD_WAIT no se le asigna un chunk que pueda descargar un bot.
//   - Un FLOOD_WAIT del Userbot de userFloodRedirectWait o más no se espera:
//     el chunk lo descarga un bot con copia o se reenvía el fichero a uno,
//     aunque no se haya llegado a config.BotHelperMinChunks. Los más cortos
//     los espera el Userbot.
//
// Los reenvíos corren en segundo plano, de uno en uno por fichero.
func (c *Client) fetchChunkWithHelper(ctx context.Context, file *model.FileItem, partIndex, chunkSize int) ([]byte, error) {
	tag, err := c.helperTag(file)
	if err != nil {
		c.noteUserRead(file)
		return c.fetchChunkWithUserRetry(ctx, file, partIndex, chunkSize)
	}
	state, bot, loc := c.pickHelper(file, tag)
	defer func() { c.releaseHelper(file.ID, state, bot) }()
	deadline := c.readFloodDeadline(ctx)
	var botErr error
	retries := 0
	// Una lectura no espera un FLOOD_WAIT largo del Userbot: pide el chunk a
	// un bot ayudante (ver userFloodHelper). Si ningún bot puede ayudar, el
	// Userbot espera como siempre, dentro del tope de la lectura.
	redirect := floodwait.WaitAllowed(ctx) && len(c.helperBots) > 0
	for {
		var data []byte
		var fetchErr error
		if bot != nil {
			data, fetchErr = bot.fetchChunkAt(ctx, file, partIndex, chunkSize, loc)
		} else {
			c.noteUserRead(file)
			userCtx := ctx
			if redirect {
				userCtx = floodwait.WithMaxWait(ctx, userFloodRedirectWait)
			}
			data, fetchErr = c.fetchChunkWithUser(userCtx, file, partIndex, chunkSize)
		}
		if fetchErr == nil {
			return data, nil
		}
		if ctx.Err() != nil {
			return nil, fetchErr
		}
		failed := bot
		switch {
		case failed != nil && errors.Is(fetchErr, errChunkTimeout):
			// La conexión de ese bot puede estar atascada: se pausa, pero sin
			// reenvío urgente (lo descarga otro bot con copia o el Userbot).
			botErr = fetchErr
			failed.pauseHelper(c.cfg.BotHelperErrorPause)
			bot, loc = c.retryHelper(file, state, failed, false)
			slog.Warn("Un bot no respondió a tiempo; se pausa y lo descarga otro", "bot", failed.botUsername, "pausa", c.cfg.BotHelperErrorPause, "siguiente", helperName(bot), "file", file.FileName, "part", partIndex)
		case isTransientChunkError(fetchErr):
			retries++
			if retryErr := c.waitTransientRetry(ctx, deadline, file, partIndex, failed, retries, fetchErr); retryErr != nil {
				return nil, retryErr
			}
			// El bot no tiene la culpa: se vuelve a elegir sin pausarlo ni
			// reenviar con urgencia (puede tocar el mismo bot u otro libre).
			bot, loc = c.retryHelper(file, state, failed, false)
		case failed != nil && errors.Is(fetchErr, floodwait.ErrExceeded):
			botErr = fetchErr
			pause := failed.floodGate.Remaining()
			if pause < time.Second {
				pause = time.Second
			}
			failed.pauseHelper(pause)
			bot, loc = c.retryHelper(file, state, failed, false)
			slog.Info("Bot ayudante en FLOOD_WAIT; se pausa solo lo que dura la espera", "bot", failed.botUsername, "pausa", pause.Round(time.Millisecond), "siguiente", helperName(bot), "file", file.FileName, "part", partIndex)
		case failed != nil:
			botErr = fetchErr
			failed.pauseHelper(c.cfg.BotHelperErrorPause)
			// Se cambia la reserva al siguiente bot bajo el mismo lock: el defer
			// libera siempre el último bot reservado.
			bot, loc = c.retryHelper(file, state, failed, true)
			slog.Warn("Falló un bot al descargar un chunk; se pausa y lo descarga otro", "bot", failed.botUsername, "pausa", c.cfg.BotHelperErrorPause, "siguiente", helperName(bot), "file", file.FileName, "part", partIndex, "err", fetchErr)
		case failed == nil && redirect && errors.Is(fetchErr, floodwait.ErrExceeded):
			next, nextLoc, pending := c.userFloodHelper(file, state)
			if next != nil {
				bot, loc = next, nextLoc
				slog.Info("Userbot en FLOOD_WAIT; el chunk lo descarga un bot ayudante", "bot", next.botUsername, "espera_userbot", c.floodGate.Remaining().Round(time.Second), "file", file.FileName, "part", partIndex)
				continue
			}
			if !pending {
				// Ningún bot puede ayudar: el Userbot espera dentro del tope.
				redirect = false
				continue
			}
			// Llega una copia: se espera a ella o a que el FLOOD_WAIT del
			// Userbot baje de userFloodRedirectWait, lo que ocurra antes.
			if time.Now().Add(userFloodPoll).After(deadline) {
				return nil, fetchErr
			}
			if sleepErr := floodwait.Sleep(ctx, userFloodPoll); sleepErr != nil {
				return nil, sleepErr
			}
		default:
			// Falló el Userbot con un error que no es temporal.
			if botErr != nil {
				return nil, fmt.Errorf("descarga con bots (%v) y con el Userbot (%w)", botErr, fetchErr)
			}
			return nil, fetchErr
		}
	}
}

// helperName es el nombre de quien descarga, para los logs.
func helperName(bot *Client) string {
	if bot == nil {
		return "el Userbot"
	}
	return bot.botUsername
}

// isTransientChunkError indica si err es un error temporal del servidor de
// Telegram al servir una parte concreta del fichero ("-503: Timeout", 500).
// Cuando ocurre, la misma parte falla en todos los bots durante uno o dos
// minutos y después se descarga con normalidad: no depende de quién la pida.
//
// Un tiempo máximo agotado del Userbot (errChunkTimeout) también se trata así.
func isTransientChunkError(err error) bool {
	return tgerr.IsCode(err, -503, 500, -500) || errors.Is(err, errChunkTimeout)
}

// transientRetryBackoff es la espera antes del reintento n (desde 1) de un
// chunk que falló por un error temporal: 1, 2, 4 y después 8 s.
func transientRetryBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 4 {
		n = 4
	}
	return time.Second << (n - 1)
}

// waitTransientRetry decide si se reintenta un chunk que falló con un error
// temporal (isTransientChunkError) y, si es así, espera antes. Devuelve el
// error con el que abandonar o nil si hay que reintentar:
//
//   - una precarga (sin esperas) no reintenta: devuelve el error marcado con
//     floodwait.Defer para que una lectura que comparta la descarga lo
//     reintente por su cuenta;
//   - una lectura reintenta mientras quepa la espera en su tope
//     (READ_FLOOD_WAIT_MAX_SECONDS desde que empezó).
func (c *Client) waitTransientRetry(ctx context.Context, deadline time.Time, file *model.FileItem, partIndex int, who *Client, retries int, err error) error {
	if !floodwait.WaitAllowed(ctx) {
		return floodwait.Defer(err)
	}
	wait := transientRetryBackoff(retries)
	if time.Now().Add(wait).After(deadline) {
		return fmt.Errorf("error temporal de Telegram tras %d intentos: %w", retries, err)
	}
	slog.Warn("Telegram no pudo servir el chunk (error temporal); se reintenta", "file", file.FileName, "part", partIndex, "quien", helperName(who), "intento", retries, "espera", wait, "err", err)
	if sleepErr := floodwait.Sleep(ctx, wait); sleepErr != nil {
		return sleepErr
	}
	return nil
}

// fetchChunkWithUserRetry descarga con el Userbot reintentando los errores
// temporales de Telegram (isTransientChunkError) igual que con los bots.
func (c *Client) fetchChunkWithUserRetry(ctx context.Context, file *model.FileItem, partIndex, chunkSize int) ([]byte, error) {
	deadline := c.readFloodDeadline(ctx)
	for retries := 1; ; retries++ {
		data, err := c.fetchChunkWithUser(ctx, file, partIndex, chunkSize)
		if err == nil || ctx.Err() != nil || !isTransientChunkError(err) {
			return data, err
		}
		if retryErr := c.waitTransientRetry(ctx, deadline, file, partIndex, nil, retries, err); retryErr != nil {
			return nil, retryErr
		}
	}
}

// pauseHelper deja de asignar chunks y ficheros al bot durante d
// (config.BotHelperErrorPause del Userbot).
func (c *Client) pauseHelper(d time.Duration) {
	c.helperPausedUntil.Store(time.Now().Add(d).UnixNano())
}

// helperAvailable indica si el bot no está en pausa por un fallo reciente.
func (c *Client) helperAvailable(now time.Time) bool {
	return now.UnixNano() >= c.helperPausedUntil.Load()
}

// pickHelper registra la petición de un chunk de file y decide quién lo
// descarga: devuelve el bot y su copia, o nil si lo descarga el Userbot. Si
// hace falta otro bot, lanza su reenvío en segundo plano.
func (c *Client) pickHelper(file *model.FileItem, tag string) (*helperFileState, *Client, *helperLocation) {
	c.helperMu.Lock()
	defer c.helperMu.Unlock()
	state := c.helperFiles[file.ID]
	if state == nil {
		state = &helperFileState{
			tag: tag, fileName: file.FileName,
			locations: make(map[*Client]*helperLocation), messageID: make(map[*Client]int),
			attempted: make(map[*Client]struct{}), busy: make(map[*Client]int),
			tried: make(map[*Client]struct{}),
		}
		c.helperFiles[file.ID] = state
	}
	state.chunks++
	state.active++
	state.lastUsed = time.Now()
	c.armHelperCleanup(file.ID, state)

	if state.chunks <= c.cfg.BotHelperMinChunks {
		return state, nil, nil
	}
	bot, loc := c.chooseHelper(file, state, false)
	return state, bot, loc
}

// retryHelper libera la reserva de failed (nil si descargaba el Userbot) y
// elige quién reintenta el mismo chunk. urgent permite reenviar a otro bot sin
// esperar config.BotHelperScaleInterval (ver chooseHelper).
func (c *Client) retryHelper(file *model.FileItem, state *helperFileState, failed *Client, urgent bool) (*Client, *helperLocation) {
	c.helperMu.Lock()
	defer c.helperMu.Unlock()
	if failed != nil {
		state.busy[failed]--
	} else if state.chunks <= c.cfg.BotHelperMinChunks {
		return nil, nil // aún le toca al Userbot: no se reenvía antes de tiempo
	}
	return c.chooseHelper(file, state, urgent)
}

// chooseHelper elige, con helperMu tomado, quién descarga el siguiente chunk de
// state y reserva el bot elegido (busy). Ignora los bots en pausa. urgent
// permite reenviar a otro bot sin esperar config.BotHelperScaleInterval.
func (c *Client) chooseHelper(file *model.FileItem, state *helperFileState, urgent bool) (*Client, *helperLocation) {
	now := time.Now()
	// El bot con copia, disponible, menos ocupado con este fichero.
	var best *Client
	for _, bot := range c.helperBots {
		if _, ok := state.locations[bot]; ok && bot.helperAvailable(now) && (best == nil || state.busy[bot] < state.busy[best]) {
			best = bot
		}
	}
	if best != nil && state.busy[best] < best.downloadParallelism(file.DCID) {
		state.busy[best]++
		return best, state.locations[best]
	}
	// Ningún bot con copia está libre: se añade otro, si queda alguno. Salvo
	// para el primero, se espera config.BotHelperScaleInterval desde que
	// llegó la última copia, para que una ráfaga corta (precarga, saltos) no
	// reparta el fichero entre todos. Tras un fallo (urgent) no se espera,
	// pero solo se permite un reenvío urgente por fichero en ese intervalo:
	// así un fallo repetido no reparte el fichero entre todos los bots.
	// Si todos los bots con copia están en pausa (p. ej. por un FLOOD_WAIT
	// corto), sin fallo de por medio tampoco se reenvía: descarga el Userbot.
	interval := c.cfg.BotHelperScaleInterval
	canScale := len(state.locations) == 0 || (best != nil && now.Sub(state.lastCopyAt) >= interval)
	urgentScale := !canScale && urgent && (state.lastUrgentAt.IsZero() || now.Sub(state.lastUrgentAt) >= interval)
	if (canScale || urgentScale) && !state.forwarding {
		if bot := c.nextHelperFor(state, now); bot != nil {
			if urgentScale {
				state.lastUrgentAt = now
			}
			c.startForwardLocked(file, state, bot)
		}
	}
	if best == nil {
		return nil, nil // nadie con copia disponible: descarga el Userbot
	}
	// Mientras llega una copia nueva descarga el Userbot, salvo que esté en
	// FLOOD_WAIT: entonces mejor un bot ocupado que una espera segura.
	if state.forwarding && c.floodGate.Remaining() == 0 {
		return nil, nil
	}
	state.busy[best]++
	return best, state.locations[best]
}

// startForwardLocked lanza, con helperMu tomado, el reenvío de file a bot en
// segundo plano.
func (c *Client) startForwardLocked(file *model.FileItem, state *helperFileState, bot *Client) {
	state.tried[bot] = struct{}{}
	state.forwarding = true
	state.forwardingTo = bot
	c.helperForwardWG.Add(1)
	go c.forwardToHelper(file, state, bot)
}

// userFloodRedirectWait es el FLOOD_WAIT del Userbot a partir del cual una
// lectura no lo espera y pide el chunk a un bot ayudante. Los más cortos se
// esperan: reenviar el fichero por una espera de pocos segundos no compensa
// (los FLOOD_WAIT habituales de upload.getFile son de 10 a 14 s).
var userFloodRedirectWait = 10 * time.Second

// userFloodPoll es cada cuánto vuelve a comprobar una lectura, mientras el
// Userbot está en FLOOD_WAIT, si ya llegó la copia de un bot.
var userFloodPoll = 250 * time.Millisecond

// userFloodHelper elige un bot para el chunk que el Userbot no puede descargar
// por un FLOOD_WAIT largo, aunque aún no se hayan descargado
// config.BotHelperMinChunks chunks del fichero. Devuelve el bot con copia
// disponible menos ocupado (reservado) o, si no hay, lanza un reenvío (como
// mucho uno urgente por fichero cada config.BotHelperScaleInterval una vez
// que hay copias) y devuelve nil. pending indica si hay un reenvío en curso
// por el que merece la pena esperar.
func (c *Client) userFloodHelper(file *model.FileItem, state *helperFileState) (bot *Client, loc *helperLocation, pending bool) {
	c.helperMu.Lock()
	defer c.helperMu.Unlock()
	now := time.Now()
	for _, candidate := range c.helperBots {
		if _, ok := state.locations[candidate]; ok && candidate.helperAvailable(now) && (bot == nil || state.busy[candidate] < state.busy[bot]) {
			bot = candidate
		}
	}
	if bot != nil {
		state.busy[bot]++
		return bot, state.locations[bot], false
	}
	if !state.forwarding {
		interval := c.cfg.BotHelperScaleInterval
		if len(state.locations) == 0 || state.lastUrgentAt.IsZero() || now.Sub(state.lastUrgentAt) >= interval {
			if next := c.nextHelperFor(state, now); next != nil {
				if len(state.locations) > 0 {
					state.lastUrgentAt = now
				}
				c.startForwardLocked(file, state, next)
			}
		}
	}
	return nil, nil, state.forwarding
}

// nextHelperFor elige, con helperMu tomado, el bot al que reenviar state: de
// los que aún no lo han recibido y no están en pausa, el que tiene copia de menos ficheros en este
// momento; con empate, por turnos. Así los reenvíos y las descargas se
// reparten entre todos los bots en lugar de cargar siempre el primero.
// Devuelve nil si no quedan bots.
func (c *Client) nextHelperFor(state *helperFileState, now time.Time) *Client {
	n := len(c.helperBots)
	if n == 0 {
		return nil
	}
	load := make(map[*Client]int, n)
	for _, other := range c.helperFiles {
		for bot := range other.locations {
			load[bot]++
		}
		if other.forwarding && other.forwardingTo != nil {
			load[other.forwardingTo]++
		}
	}
	var best *Client
	start := c.helperRotation % n
	for i := 0; i < n; i++ {
		bot := c.helperBots[(start+i)%n]
		if _, done := state.tried[bot]; done || !bot.helperAvailable(now) {
			continue
		}
		if best == nil || load[bot] < load[best] {
			best = bot
		}
	}
	if best != nil {
		c.helperRotation++
	}
	return best
}

// releaseHelper deshace la reserva de pickHelper al terminar la descarga.
func (c *Client) releaseHelper(fileID int64, state *helperFileState, bot *Client) {
	c.helperMu.Lock()
	defer c.helperMu.Unlock()
	state.active--
	if bot != nil {
		state.busy[bot]--
	}
	state.lastUsed = time.Now()
	if c.helperFiles[fileID] == state {
		c.armHelperCleanup(fileID, state)
	}
}

// helperForwardTimeout acota cada reenvío a un bot, incluida la espera de la
// copia en su chat privado.
const (
	helperForwardTimeout = time.Minute
	helperCopyWait       = 20 * time.Second
)

// forwardToHelper reenvía file al chat privado de bot y espera a que el bot
// reciba la copia. Corre en segundo plano con su propio contexto: no depende
// de la lectura que lo provocó. Si falla, ese bot no se usa para este fichero
// y su copia, si llegó a existir, se borra en el acto.
func (c *Client) forwardToHelper(file *model.FileItem, state *helperFileState, bot *Client) {
	defer c.helperForwardWG.Done()
	ctx, cancel := context.WithTimeout(context.Background(), helperForwardTimeout)
	defer cancel()

	c.helperMu.Lock()
	waiter := make(chan helperIncoming, 4)
	c.helperWaiters[state.tag] = waiter
	withCopy := len(state.locations)
	c.helperMu.Unlock()
	slog.Info("Fichero solicitado: se reenvía a un bot ayudante para descargarlo", "file", file.FileName, "bot", bot.botUsername, "bots_con_copia", withCopy)

	loc, err := c.sendHelperCopy(ctx, file, state, bot, waiter)

	c.helperMu.Lock()
	defer c.helperMu.Unlock()
	if c.helperWaiters[state.tag] == waiter {
		delete(c.helperWaiters, state.tag)
	}
	state.forwarding = false
	state.forwardingTo = nil
	if err != nil {
		slog.Warn("No se pudo reenviar el fichero a un ayudante; no se usará para este fichero", "file", file.FileName, "bot", bot.botUsername, "err", err)
		if _, tried := state.attempted[bot]; tried {
			known := map[*Client]int{}
			if id := state.messageID[bot]; id > 0 {
				known[bot] = id
			}
			delete(state.attempted, bot)
			delete(state.messageID, bot)
			c.startHelperPurge(file.FileName, state.tag, known, []*Client{bot}, "reenvío fallido")
		}
		return
	}
	state.locations[bot] = loc
	state.lastCopyAt = time.Now()
	if c.helperFiles[file.ID] != state {
		// El estado ya se retiró por inactividad (no debería ocurrir mientras
		// hay un reenvío en curso): se borra la copia recién creada.
		known, attempted := snapshotHelperCopies(state)
		c.startHelperPurge(file.FileName, state.tag, known, attempted, "inactividad")
	}
}

// sendHelperCopy envía la copia a bot y espera a que su cliente la reciba.
func (c *Client) sendHelperCopy(ctx context.Context, file *model.FileItem, state *helperFileState, bot *Client, waiter <-chan helperIncoming) (*helperLocation, error) {
	botUserID, _ := helperPeerUserID(bot.helperPeer)
	var randomID int64
	send := func() (tg.UpdatesClass, error) {
		var err error
		if randomID, err = newRandomID(); err != nil {
			return nil, err
		}
		// Desde aquí puede existir una copia en el chat del bot aunque el
		// envío falle o se cancele: la limpieza debe revisarlo.
		c.helperMu.Lock()
		state.attempted[bot] = struct{}{}
		c.helperMu.Unlock()
		return c.rawAPI.MessagesSendMedia(ctx, &tg.MessagesSendMediaRequest{Peer: bot.helperPeer, Media: &tg.InputMediaDocument{ID: &tg.InputDocument{ID: file.ID, AccessHash: file.AccessHash, FileReference: file.FileReference}}, Message: state.tag, RandomID: randomID})
	}
	sent, err := send()
	if isFileReferenceExpired(err) {
		if refreshErr := c.refreshFileReference(ctx, file); refreshErr != nil {
			return nil, fmt.Errorf("referencia caducada; no se pudo renovar: %w", refreshErr)
		}
		sent, err = send()
	}
	if err != nil {
		return nil, err
	}
	if id := sentMessageID(sent, botUserID, state.tag, randomID); id > 0 {
		c.helperMu.Lock()
		state.messageID[bot] = id
		c.helperMu.Unlock()
	} else {
		slog.Warn("No se pudo identificar la copia enviada al ayudante; se buscará por su etiqueta al limpiar", "bot", bot.botUsername, "file", file.FileName)
	}
	if archiveErr := c.archiveHelperPeer(ctx, bot.helperPeer); archiveErr != nil {
		slog.Warn("No se pudo mantener archivado el chat privado del ayudante", "bot", bot.botUsername, "err", archiveErr)
	}
	timer := time.NewTimer(helperCopyWait)
	defer timer.Stop()
	for {
		select {
		case incoming := <-waiter:
			if incoming.bot != bot {
				continue // copia tardía de un reenvío anterior
			}
			if loc, _, ok := locationFromHelperMessage(incoming.message); ok {
				return loc, nil
			}
			return nil, errors.New("el bot recibió un mensaje sin el fichero")
		case <-timer.C:
			return nil, errors.New("el bot no recibió la copia a tiempo")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func locationFromHelperMessage(message *tg.Message) (*helperLocation, int, bool) {
	if message == nil || message.Media == nil {
		return nil, 0, false
	}
	media, ok := message.Media.(*tg.MessageMediaDocument)
	if !ok {
		return nil, 0, false
	}
	doc, ok := media.Document.(*tg.Document)
	if !ok {
		return nil, 0, false
	}
	return &helperLocation{id: doc.ID, accessHash: doc.AccessHash, fileReference: append([]byte(nil), doc.FileReference...)}, message.ID, true
}

func (c *Client) helperTag(file *model.FileItem) (string, error) {
	c.helperMu.Lock()
	if len(c.helperSession) == 0 {
		c.helperSession = make([]byte, 32)
		if _, err := rand.Read(c.helperSession); err != nil {
			c.helperMu.Unlock()
			return "", err
		}
	}
	salt := append([]byte(nil), c.helperSession...)
	c.helperMu.Unlock()
	payload := fmt.Sprintf("%d:%d:%d", c.cfg.ChatID, file.MessageID, file.ID)
	sum := sha256.Sum256(append(salt, []byte(payload)...))
	return helperCaptionPrefix + hex.EncodeToString(sum[:12]), nil
}

func (c *Client) armHelperCleanup(fileID int64, state *helperFileState) {
	if state.timer != nil {
		state.timer.Stop()
	}
	state.timer = time.AfterFunc(c.cfg.BotHelperIdleTimeout, func() {
		c.helperMu.Lock()
		if c.helperFiles[fileID] != state {
			c.helperMu.Unlock()
			return
		}
		if state.active > 0 || state.forwarding {
			c.armHelperCleanup(fileID, state)
			c.helperMu.Unlock()
			return
		}
		delete(c.helperFiles, fileID)
		known, attempted := snapshotHelperCopies(state)
		if len(attempted) > 0 {
			c.startHelperPurge(state.fileName, state.tag, known, attempted, "inactividad")
		}
		c.helperMu.Unlock()
	})
}

var _ sync.Locker
