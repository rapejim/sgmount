package telegram

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/model"
)

const (
	testBotUserID   = 7001
	testOtherUserID = 7002
)

// fakeHelperAPI simula la parte de la API de Telegram que usan los ayudantes:
// mensajes por ID, historial, envío de media y borrado.
type fakeHelperAPI struct {
	mu       sync.Mutex
	messages map[int]*tg.Message // por ID, en todos los chats privados
	nextID   int
	deleted  []int
	// onSendMedia permite al test decidir la respuesta de messages.sendMedia.
	onSendMedia func(ctx context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error)
}

func newFakeHelperAPI() *fakeHelperAPI {
	return &fakeHelperAPI{messages: make(map[int]*tg.Message), nextID: 100}
}

func (f *fakeHelperAPI) add(msg *tg.Message) *tg.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	if msg.ID == 0 {
		f.nextID++
		msg.ID = f.nextID
	}
	f.messages[msg.ID] = msg
	return msg
}

func (f *fakeHelperAPI) deletedIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := append([]int(nil), f.deleted...)
	sort.Ints(ids)
	return ids
}

func encodeInto(value bin.Encoder, output bin.Decoder) error {
	var buf bin.Buffer
	if err := value.Encode(&buf); err != nil {
		return err
	}
	return output.Decode(&buf)
}

func (f *fakeHelperAPI) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	switch req := input.(type) {
	case *tg.MessagesGetMessagesRequest:
		f.mu.Lock()
		var result []tg.MessageClass
		for _, item := range req.ID {
			id := item.(*tg.InputMessageID).ID
			if msg, ok := f.messages[id]; ok {
				result = append(result, msg)
			} else {
				result = append(result, &tg.MessageEmpty{ID: id})
			}
		}
		f.mu.Unlock()
		return encodeInto(&tg.MessagesMessages{Messages: result}, output)
	case *tg.MessagesGetHistoryRequest:
		peer := req.Peer.(*tg.InputPeerUser).UserID
		f.mu.Lock()
		var ids []int
		for id, msg := range f.messages {
			if p, ok := msg.PeerID.(*tg.PeerUser); ok && p.UserID == peer && (req.OffsetID == 0 || id < req.OffsetID) {
				ids = append(ids, id)
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(ids)))
		if len(ids) > req.Limit {
			ids = ids[:req.Limit]
		}
		result := make([]tg.MessageClass, 0, len(ids))
		for _, id := range ids {
			result = append(result, f.messages[id])
		}
		f.mu.Unlock()
		return encodeInto(&tg.MessagesMessages{Messages: result}, output)
	case *tg.MessagesDeleteMessagesRequest:
		f.mu.Lock()
		f.deleted = append(f.deleted, req.ID...)
		for _, id := range req.ID {
			delete(f.messages, id)
		}
		f.mu.Unlock()
		return encodeInto(&tg.MessagesAffectedMessages{Pts: 1, PtsCount: len(req.ID)}, output)
	case *tg.MessagesSendMediaRequest:
		if f.onSendMedia == nil {
			return errors.New("sendMedia no esperado")
		}
		updates, err := f.onSendMedia(ctx, req)
		if err != nil {
			return err
		}
		return encodeInto(&tg.UpdatesBox{Updates: updates}, output)
	default:
		// Archivado de diálogos y demás: irrelevante para estos tests.
		return errors.New("petición no simulada")
	}
}

// sentCopyUpdates simula la respuesta de Telegram a un envío al bot: el
// UpdateMessageID con el random_id y el UpdateNewMessage del mensaje saliente.
// Incluye antes un mensaje saliente de otro chat para comprobar que no se toma.
func (f *fakeHelperAPI) sentCopyUpdates(req *tg.MessagesSendMediaRequest) tg.UpdatesClass {
	other := f.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: "mensaje personal"})
	botID := req.Peer.(*tg.InputPeerUser).UserID
	copyMsg := f.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: botID}, Message: req.Message})
	return &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: other},
		&tg.UpdateMessageID{ID: copyMsg.ID, RandomID: req.RandomID},
		&tg.UpdateNewMessage{Message: copyMsg},
	}}
}

func newHelperTestClient(api *fakeHelperAPI) (*Client, *Client) {
	client := NewClient(&config.Config{ChatID: -100123, BotHelperIdleTimeout: time.Hour})
	client.rawAPI = tg.NewClient(api)
	bot := NewClient(&config.Config{})
	bot.botUsername = "ayudante_bot"
	bot.helperPeer = &tg.InputPeerUser{UserID: testBotUserID, AccessHash: 1}
	client.helperBots = []*Client{bot}
	client.botHelpers = true
	return client, bot
}

func TestSentMessageIDOnlyReturnsOwnCopyInHelperChat(t *testing.T) {
	const text = "sgm1_abc"
	const randomID = 555
	own := &tg.Message{ID: 10, Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: text}
	cases := []struct {
		name    string
		updates tg.UpdatesClass
		want    int
	}{
		{"otro chat", &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{ID: 3, Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: text}}}}, 0},
		{"entrante", &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{ID: 4, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: text}}}}, 0},
		{"otro texto", &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{ID: 5, Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "hola"}}}}, 0},
		{"grupo", &tg.UpdatesCombined{Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{ID: 6, Out: true, PeerID: &tg.PeerChat{ChatID: testBotUserID}, Message: text}}}}, 0},
		{"primero ajeno y luego el propio", &tg.Updates{Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 9, Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: "x"}},
			&tg.UpdateNewMessage{Message: own},
		}}, 10},
		{"random_id correlado", &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 10, RandomID: randomID}, &tg.UpdateNewMessage{Message: own}}}, 10},
		{"random_id apunta a un mensaje que no cuadra", &tg.Updates{Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: 11, RandomID: randomID},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 11, Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: text}},
			&tg.UpdateNewMessage{Message: own},
		}}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sentMessageID(tc.updates, testBotUserID, text, randomID); got != tc.want {
				t.Fatalf("sentMessageID() = %d, se esperaba %d", got, tc.want)
			}
		})
	}
}

func TestDeleteHelperMessagesSkipsUnexpectedIDs(t *testing.T) {
	api := newFakeHelperAPI()
	own := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_abc"})
	otherChat := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: "sgm1_abc"})
	incoming := api.add(&tg.Message{PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_abc"})
	noPrefix := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "nota personal"})
	client, bot := newHelperTestClient(api)

	ids := []int{own.ID, otherChat.ID, incoming.ID, noPrefix.ID, 9999}
	deleted, err := client.deleteHelperMessages(context.Background(), bot.helperPeer, ids, staleHelperText, "test")
	if err != nil {
		t.Fatalf("deleteHelperMessages() error = %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleteHelperMessages() borró %d, se esperaba 1", deleted)
	}
	if got := api.deletedIDs(); !reflect.DeepEqual(got, []int{own.ID}) {
		t.Fatalf("IDs borrados = %v, se esperaba solo %d", got, own.ID)
	}
}

func TestDeleteHelperMessagesWithoutUserPeerDeletesNothing(t *testing.T) {
	api := newFakeHelperAPI()
	own := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_abc"})
	client, _ := newHelperTestClient(api)

	if _, err := client.deleteHelperMessages(context.Background(), &tg.InputPeerChat{ChatID: 1}, []int{own.ID}, staleHelperText, "test"); err == nil {
		t.Fatal("deleteHelperMessages() con un peer que no es de usuario debía fallar")
	}
	if got := api.deletedIDs(); len(got) != 0 {
		t.Fatalf("se borraron %v sin poder verificar el chat", got)
	}
}

func TestCleanStaleHelperMessagesOnlyDeletesOwnCopies(t *testing.T) {
	api := newFakeHelperAPI()
	var want []int
	// Más de una página de copias antiguas.
	for i := 0; i < staleHelperPageSize+5; i++ {
		want = append(want, api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_viejo"}).ID)
	}
	want = append(want, api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "/start sgmh1_nonce"}).ID)
	api.add(&tg.Message{PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_entrante"})
	api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "nota personal"})
	api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testOtherUserID}, Message: "sgm1_otro_chat"})
	client, bot := newHelperTestClient(api)

	if err := client.cleanStaleHelperMessages(context.Background(), bot); err != nil {
		t.Fatalf("cleanStaleHelperMessages() error = %v", err)
	}
	sort.Ints(want)
	if got := api.deletedIDs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("IDs borrados = %v (%d), se esperaban %d copias propias", got, len(got), len(want))
	}
}

var helperTestFile = &model.FileItem{ID: 42, MessageID: 7, FileName: "pelicula.mkv", FileSize: 4096}

// newMultiBotClient crea un cliente con n bots ayudantes cuyos envíos llegan:
// cada copia se entrega al bot de su chat como haría su cliente real.
func newMultiBotClient(api *fakeHelperAPI, n, minChunks int) (*Client, []*Client, func() int) {
	client := NewClient(&config.Config{ChatID: -100123, BotHelperIdleTimeout: time.Hour, BotHelperMinChunks: minChunks})
	client.rawAPI = tg.NewClient(api)
	byPeer := make(map[int64]*Client)
	for i := 0; i < n; i++ {
		bot := NewClient(&config.Config{})
		bot.botUsername = fmt.Sprintf("ayudante%d_bot", i+1)
		bot.helperPeer = &tg.InputPeerUser{UserID: int64(testBotUserID + 10*i), AccessHash: 1}
		byPeer[int64(testBotUserID+10*i)] = bot
		client.helperBots = append(client.helperBots, bot)
	}
	client.botHelpers = true
	var sendsMu sync.Mutex
	sends := 0
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		sendsMu.Lock()
		sends++
		sendsMu.Unlock()
		updates := api.sentCopyUpdates(req)
		bot := byPeer[req.Peer.(*tg.InputPeerUser).UserID]
		go client.routeHelperIncoming(helperIncoming{bot: bot, message: &tg.Message{ID: 1, Message: req.Message, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: 99, AccessHash: 2}}}})
		return updates, nil
	}
	return client, client.helperBots, func() int {
		sendsMu.Lock()
		defer sendsMu.Unlock()
		return sends
	}
}

// stopHelperTimers detiene los temporizadores de limpieza al acabar un test.
func stopHelperTimers(client *Client) {
	client.helperMu.Lock()
	defer client.helperMu.Unlock()
	for _, state := range client.helperFiles {
		if state.timer != nil {
			state.timer.Stop()
		}
	}
}

// pick llama a pickHelper y devuelve el bot elegido y cómo liberarlo.
func pick(client *Client) (*Client, func()) {
	tag, _ := client.helperTag(helperTestFile)
	state, bot, _ := client.pickHelper(helperTestFile, tag)
	return bot, func() { client.releaseHelper(helperTestFile.ID, state, bot) }
}

// Las lecturas cortas (por debajo de BOT_HELPER_MIN_CHUNKS) las descarga el
// Userbot y no reenvían el fichero a ningún bot.
func TestHelperBelowMinChunksUsesUserbot(t *testing.T) {
	api := newFakeHelperAPI()
	client, _, sends := newMultiBotClient(api, 3, 4)
	defer stopHelperTimers(client)
	for i := 0; i < 4; i++ {
		bot, release := pick(client)
		release()
		if bot != nil {
			t.Fatalf("chunk %d: lo descarga %s, se esperaba el Userbot", i+1, bot.botUsername)
		}
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 0 {
		t.Fatalf("reenvíos = %d por debajo del mínimo, se esperaban 0", n)
	}
	// El siguiente chunk supera el mínimo: se reenvía solo al primer bot.
	if bot, release := pick(client); bot != nil {
		t.Fatalf("mientras llega la copia debe descargar el Userbot, no %s", bot.botUsername)
	} else {
		release()
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 1 {
		t.Fatalf("reenvíos = %d al superar el mínimo, se esperaba 1", n)
	}
}

// Una lectura secuencial (un chunk detrás de otro) usa un único bot: el resto
// no recibe el fichero.
func TestHelperSequentialUsesOneBot(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	defer stopHelperTimers(client)
	_, release := pick(client)
	release()
	client.helperForwardWG.Wait()
	for i := 0; i < 50; i++ {
		bot, release := pick(client)
		release()
		if bot != bots[0] {
			t.Fatalf("chunk %d: lo descarga %v, se esperaba el primer bot", i, bot)
		}
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 1 {
		t.Fatalf("reenvíos = %d con lectura secuencial, se esperaba 1", n)
	}
}

// Se añade otro bot solo cuando todos los que tienen copia están ocupados con
// el fichero, y de uno en uno.
func TestHelperAddsBotsOnlyWhenBusy(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	defer stopHelperTimers(client)
	var releases []func()
	hold := func(want *Client) {
		t.Helper()
		bot, release := pick(client)
		releases = append(releases, release)
		if bot != want {
			t.Fatalf("lo descarga %v, se esperaba %v", bot, want)
		}
	}
	hold(nil) // reenvío al bot 1; descarga el Userbot
	client.helperForwardWG.Wait()
	hold(bots[0]) // bot 1 ocupado
	hold(nil)     // todos ocupados: reenvío al bot 2; descarga el Userbot
	client.helperForwardWG.Wait()
	if n := sends(); n != 2 {
		t.Fatalf("reenvíos = %d, se esperaban 2", n)
	}
	hold(bots[1]) // bot 2 libre
	hold(nil)     // todos ocupados: reenvío al bot 3
	client.helperForwardWG.Wait()
	hold(bots[2])
	// Los tres tienen copia y están ocupados: el menos ocupado, sin reenviar.
	bot, release := pick(client)
	releases = append(releases, release)
	if bot == nil {
		t.Fatal("con todos los bots con copia debe descargar uno de ellos")
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 3 {
		t.Fatalf("reenvíos = %d, se esperaban 3 (uno por bot)", n)
	}
	for _, r := range releases {
		r()
	}
}

// Si el reenvío falla sin que se conozca el ID de la copia, se busca por su
// etiqueta exacta en el chat del ayudante y se borra en el acto, sin tocar
// nada más. Ese bot no se vuelve a usar para el fichero.
func TestHelperForwardFailureCleansByTag(t *testing.T) {
	api := newFakeHelperAPI()
	client, _ := newHelperTestClient(api)
	defer stopHelperTimers(client)
	personal := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "nota personal"})
	otherCopy := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_de_otro_fichero"})
	var copyID int
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		// Telegram recibió la copia, pero la respuesta se pierde.
		copyID = api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: req.Message}).ID
		return nil, errors.New("conexión perdida")
	}

	bot, release := pick(client)
	release()
	if bot != nil {
		t.Fatalf("mientras se reenvía debe descargar el Userbot, no %s", bot.botUsername)
	}
	client.helperForwardWG.Wait()
	client.helperCleanupWG.Wait()

	if got := api.deletedIDs(); !reflect.DeepEqual(got, []int{copyID}) {
		t.Fatalf("IDs borrados = %v, se esperaba solo la copia %d", got, copyID)
	}
	for _, id := range []int{personal.ID, otherCopy.ID} {
		if _, ok := api.messages[id]; !ok {
			t.Fatalf("se borró el mensaje %d, que no es la copia de este fichero", id)
		}
	}
	client.helperMu.Lock()
	waiters := len(client.helperWaiters)
	client.helperMu.Unlock()
	if waiters != 0 {
		t.Fatalf("helperWaiters=%d tras el fallo; se esperaba 0", waiters)
	}
	// No quedan bots a los que reenviar: sigue el Userbot.
	if bot, release := pick(client); bot != nil {
		t.Fatalf("tras fallar el único bot debe descargar el Userbot, no %s", bot.botUsername)
	} else {
		release()
	}
	client.helperForwardWG.Wait()
}

// La limpieza por inactividad también verifica antes de borrar.
func TestIdleHelperCleanupDeletesVerifiedCopies(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, _ := newMultiBotClient(api, 1, 0)
	client.cfg.BotHelperIdleTimeout = 20 * time.Millisecond
	_, release := pick(client)
	release()
	client.helperForwardWG.Wait()
	client.helperMu.Lock()
	state := client.helperFiles[helperTestFile.ID]
	var copyID int
	if state != nil {
		copyID = state.messageID[bots[0]]
	}
	client.helperMu.Unlock()
	if copyID == 0 {
		t.Fatal("el bot no recibió la copia")
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		client.helperMu.Lock()
		_, cached := client.helperFiles[helperTestFile.ID]
		client.helperMu.Unlock()
		if !cached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("la copia no se limpió por inactividad")
		}
		time.Sleep(5 * time.Millisecond)
	}
	client.helperCleanupWG.Wait()
	if got := api.deletedIDs(); !reflect.DeepEqual(got, []int{copyID}) {
		t.Fatalf("IDs borrados = %v, se esperaba solo la copia %d", got, copyID)
	}
}

// Mientras hay un reenvío en curso no se lanza otro: las peticiones que llegan
// entretanto las descarga el Userbot.
func TestHelperOneForwardAtATime(t *testing.T) {
	api := newFakeHelperAPI()
	client, _, sends := newMultiBotClient(api, 3, 0)
	defer stopHelperTimers(client)
	unblock := make(chan struct{})
	deliver := api.onSendMedia
	api.onSendMedia = func(ctx context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		<-unblock
		return deliver(ctx, req)
	}
	for i := 0; i < 5; i++ {
		bot, release := pick(client)
		release()
		if bot != nil {
			t.Fatalf("petición %d: lo descarga %s, se esperaba el Userbot", i+1, bot.botUsername)
		}
	}
	close(unblock)
	client.helperForwardWG.Wait()
	if n := sends(); n != 1 {
		t.Fatalf("reenvíos = %d, se esperaba 1", n)
	}
}

// Con BOT_HELPER_SCALE_INTERVAL_SECONDS, tras añadir un bot no se suma otro
// hasta que pasa la espera: mientras, las peticiones comparten el bot que hay.
func TestHelperScaleIntervalDelaysNextBot(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	_, release := pick(client) // primer bot: sin espera
	release()
	client.helperForwardWG.Wait()

	var releases []func()
	for i := 0; i < 4; i++ {
		bot, release := pick(client)
		releases = append(releases, release)
		if bot != bots[0] {
			t.Fatalf("petición %d: lo descarga %v, se esperaba el primer bot aunque esté ocupado", i+1, bot)
		}
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 1 {
		t.Fatalf("reenvíos = %d dentro de la espera, se esperaba 1", n)
	}

	// Pasada la espera, con el bot ocupado se suma el segundo.
	client.helperMu.Lock()
	client.helperFiles[helperTestFile.ID].lastCopyAt = time.Now().Add(-2 * time.Hour)
	client.helperMu.Unlock()
	bot, release := pick(client)
	releases = append(releases, release)
	if bot != nil {
		t.Fatalf("mientras llega la nueva copia debe descargar el Userbot, no %s", bot.botUsername)
	}
	client.helperForwardWG.Wait()
	if n := sends(); n != 2 {
		t.Fatalf("reenvíos = %d pasada la espera, se esperaban 2", n)
	}
	for _, r := range releases {
		r()
	}
}

// El primer bot de cada fichero se reparte: el que tiene copia de menos
// ficheros, y por turnos si empatan. No siempre el primero de la lista.
func TestHelperFirstBotIsBalancedAcrossFiles(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 3, 0)
	defer stopHelperTimers(client)
	first := make(map[*Client]int)
	for i := 0; i < 6; i++ {
		file := &model.FileItem{ID: int64(500 + i), MessageID: 500 + i, FileName: fmt.Sprintf("f%d.mkv", i)}
		tag, _ := client.helperTag(file)
		state, _, _ := client.pickHelper(file, tag)
		client.releaseHelper(file.ID, state, nil)
		client.helperForwardWG.Wait()
		client.helperMu.Lock()
		for bot := range state.locations {
			first[bot]++
		}
		client.helperMu.Unlock()
	}
	if n := sends(); n != 6 {
		t.Fatalf("reenvíos = %d, se esperaba 1 por fichero (6)", n)
	}
	for _, bot := range bots {
		if first[bot] != 2 {
			t.Fatalf("reparto del primer bot = %v, se esperaban 2 ficheros por bot", first)
		}
	}
}

// withCopies deja el estado de helperTestFile con copia en bots (sin reenvíos)
// y lo devuelve.
func withCopies(t *testing.T, client *Client, bots ...*Client) *helperFileState {
	t.Helper()
	_, release := pick(client) // crea el estado (y quizá un reenvío)
	release()
	client.helperForwardWG.Wait()
	client.helperMu.Lock()
	defer client.helperMu.Unlock()
	state := client.helperFiles[helperTestFile.ID]
	for _, bot := range bots {
		state.locations[bot] = &helperLocation{id: 1}
		state.tried[bot] = struct{}{}
	}
	state.lastCopyAt = time.Now()
	return state
}

// Un bot en pausa tras un fallo no recibe chunks ni ficheros nuevos.
func TestHelperPausedBotIsSkipped(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, _ := newMultiBotClient(api, 3, 0)
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	withCopies(t, client, bots[0], bots[1])
	bots[0].pauseHelper(time.Hour)
	for i := 0; i < 3; i++ {
		bot, release := pick(client)
		release()
		if bot != bots[1] {
			t.Fatalf("petición %d: lo descarga %v, se esperaba el bot no pausado", i+1, bot)
		}
	}
	client.helperMu.Lock()
	state := client.helperFiles[helperTestFile.ID]
	delete(state.tried, bots[2])
	bots[2].pauseHelper(time.Hour)
	next := client.nextHelperFor(state, time.Now())
	client.helperMu.Unlock()
	if next != nil {
		t.Fatalf("nextHelperFor() = %s, no debe elegir un bot en pausa", next.botUsername)
	}
	bots[0].pauseHelper(0)
	if !bots[0].helperAvailable(time.Now()) {
		t.Fatal("una pausa de 0 no debe dejar el bot fuera")
	}
}

// Tras un fallo sin otro bot con copia, se reenvía a otro bot en el acto, sin
// esperar BOT_HELPER_SCALE_INTERVAL_SECONDS; mientras, descarga el Userbot.
func TestHelperRetryForwardsImmediately(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, sends := newMultiBotClient(api, 2, 0)
	client.cfg.BotHelperScaleInterval = time.Hour
	defer stopHelperTimers(client)
	state := withCopies(t, client)
	first := sends()
	var owner *Client
	client.helperMu.Lock()
	for bot := range state.locations {
		owner = bot
	}
	client.helperMu.Unlock()
	if owner == nil {
		t.Fatal("el primer bot no recibió la copia")
	}

	bot, _ := pick(client)
	if bot != owner {
		t.Fatalf("lo descarga %v, se esperaba el bot con copia", bot)
	}
	owner.pauseHelper(time.Hour) // falla la descarga
	next, _ := client.retryHelper(helperTestFile, state, owner, true)
	if next != nil {
		t.Fatalf("sin otro bot con copia debe descargar el Userbot, no %s", next.botUsername)
	}
	client.releaseHelper(helperTestFile.ID, state, nil)
	client.helperForwardWG.Wait()
	if n := sends() - first; n != 1 {
		t.Fatalf("reenvíos tras el fallo = %d, se esperaba 1 inmediato", n)
	}
	other := bots[0]
	if other == owner {
		other = bots[1]
	}
	client.helperMu.Lock()
	_, ok := state.locations[other]
	client.helperMu.Unlock()
	if !ok {
		t.Fatal("el otro bot no recibió la copia")
	}
}

// Si el Userbot está en FLOOD_WAIT, mientras llega una copia nueva el chunk lo
// descarga un bot ocupado en lugar de esperar al Userbot.
func TestHelperAvoidsUserbotInFloodWait(t *testing.T) {
	api := newFakeHelperAPI()
	client, bots, _ := newMultiBotClient(api, 2, 0)
	defer stopHelperTimers(client)
	state := withCopies(t, client, bots[0])
	// withCopies ya hizo el primer reenvío: solo queda uno de los dos bots
	// por recibir copia. Se deja libre y se bloquea su reenvío.
	client.helperMu.Lock()
	for bot := range state.locations {
		state.tried[bot] = struct{}{}
	}
	for _, bot := range bots {
		if _, ok := state.locations[bot]; !ok {
			delete(state.tried, bot)
		}
	}
	client.helperMu.Unlock()
	unblock := make(chan struct{})
	deliver := api.onSendMedia
	api.onSendMedia = func(ctx context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		<-unblock
		return deliver(ctx, req)
	}

	busy, releaseBusy := pick(client) // ocupa el bot con copia
	if busy == nil {
		t.Fatal("se esperaba el bot con copia")
	}
	client.floodGate.Note(time.Minute)
	bot, release := pick(client) // lanza el reenvío; Userbot limitado
	if bot != busy {
		t.Fatalf("con el Userbot en FLOOD_WAIT debe descargar el bot ocupado, no %v", bot)
	}
	release()
	releaseBusy()
	close(unblock)
	client.helperForwardWG.Wait()
}
