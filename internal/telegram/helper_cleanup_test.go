package telegram

import (
	"context"
	"errors"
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
	copyMsg := f.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: req.Message})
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

// Tras cancelar prepareHelperCopies mientras espera la confirmación del bot, la
// copia enviada se borra y el estado no queda en caché con el error.
func TestPrepareHelperCopiesCancelledCleansCopiesAndDoesNotCacheError(t *testing.T) {
	api := newFakeHelperAPI()
	client, bot := newHelperTestClient(api)
	ctx, cancel := context.WithCancel(context.Background())
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		defer cancel() // la lectura se cancela justo tras el envío
		return api.sentCopyUpdates(req), nil
	}

	if _, err := client.prepareHelperCopies(ctx, helperTestFile); !errors.Is(err, context.Canceled) {
		t.Fatalf("prepareHelperCopies() error = %v, se esperaba context.Canceled", err)
	}
	client.helperCleanupWG.Wait()

	deleted := api.deletedIDs()
	if len(deleted) != 1 {
		t.Fatalf("IDs borrados = %v, se esperaba exactamente la copia enviada", deleted)
	}
	if msg := api.messages; len(msg) != 1 {
		t.Fatalf("quedan %d mensajes, se esperaba solo el del otro chat", len(msg))
	}
	for _, msg := range api.messages {
		if p := msg.PeerID.(*tg.PeerUser); p.UserID != testOtherUserID {
			t.Fatalf("quedó un mensaje en el chat del ayudante: %+v", msg)
		}
	}
	client.helperMu.Lock()
	cached, waiters := len(client.helperFiles), len(client.helperWaiters)
	client.helperMu.Unlock()
	if cached != 0 || waiters != 0 {
		t.Fatalf("helperFiles=%d helperWaiters=%d tras la cancelación; se esperaban 0", cached, waiters)
	}

	// Un intento posterior prepara de nuevo en lugar de heredar el error.
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		updates := api.sentCopyUpdates(req)
		go client.routeHelperIncoming(helperIncoming{bot: bot, message: &tg.Message{ID: 1, Message: req.Message, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: 99, AccessHash: 2}}}})
		return updates, nil
	}
	state, err := client.prepareHelperCopies(context.Background(), helperTestFile)
	if err != nil || state == nil || state.locations[bot] == nil {
		t.Fatalf("segundo prepareHelperCopies() = (%v, %v), se esperaba una copia preparada", state, err)
	}
	client.helperMu.Lock()
	state.timer.Stop()
	client.helperMu.Unlock()
}

// Si el envío se cancela sin que se conozca el ID de la copia, la limpieza la
// busca por su etiqueta exacta en el chat del ayudante y no toca nada más.
func TestPrepareHelperCopiesCancelledWithUnknownIDCleansByTag(t *testing.T) {
	api := newFakeHelperAPI()
	client, _ := newHelperTestClient(api)
	personal := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "nota personal"})
	otherCopy := api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: "sgm1_de_otro_fichero"})
	ctx, cancel := context.WithCancel(context.Background())
	var copyID int
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		// Telegram recibió la copia, pero la respuesta se pierde con la cancelación.
		copyID = api.add(&tg.Message{Out: true, PeerID: &tg.PeerUser{UserID: testBotUserID}, Message: req.Message}).ID
		cancel()
		return nil, context.Canceled
	}

	if _, err := client.prepareHelperCopies(ctx, helperTestFile); !errors.Is(err, context.Canceled) {
		t.Fatalf("prepareHelperCopies() error = %v, se esperaba context.Canceled", err)
	}
	client.helperCleanupWG.Wait()

	if got := api.deletedIDs(); !reflect.DeepEqual(got, []int{copyID}) {
		t.Fatalf("IDs borrados = %v, se esperaba solo la copia %d", got, copyID)
	}
	for _, id := range []int{personal.ID, otherCopy.ID} {
		if _, ok := api.messages[id]; !ok {
			t.Fatalf("se borró el mensaje %d, que no es la copia de este fichero", id)
		}
	}
}

// Una lectura que esperaba la preparación de otra que se cancela la reintenta
// con su propio contexto en lugar de recibir el error de cancelación.
func TestPrepareHelperCopiesWaiterRetriesAfterOtherCancellation(t *testing.T) {
	api := newFakeHelperAPI()
	client, bot := newHelperTestClient(api)
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	sends := make(chan struct{}, 4)
	release := make(chan struct{})
	call := 0
	var callMu sync.Mutex
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		callMu.Lock()
		call++
		n := call
		callMu.Unlock()
		updates := api.sentCopyUpdates(req)
		sends <- struct{}{}
		if n == 1 {
			<-release
			cancelFirst()
			return updates, nil
		}
		go client.routeHelperIncoming(helperIncoming{bot: bot, message: &tg.Message{ID: 1, Message: req.Message, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: 99, AccessHash: 2}}}})
		return updates, nil
	}

	firstErr := make(chan error, 1)
	go func() {
		_, err := client.prepareHelperCopies(firstCtx, helperTestFile)
		firstErr <- err
	}()
	<-sends // la primera preparación está en curso

	type result struct {
		state *helperFileState
		err   error
	}
	second := make(chan result, 1)
	go func() {
		state, err := client.prepareHelperCopies(context.Background(), helperTestFile)
		second <- result{state, err}
	}()
	time.Sleep(50 * time.Millisecond) // deja que la segunda lectura espere a la primera
	close(release)

	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("primera preparación: error = %v, se esperaba context.Canceled", err)
	}
	select {
	case got := <-second:
		if got.err != nil || got.state == nil || got.state.locations[bot] == nil {
			t.Fatalf("segunda preparación = (%v, %v), se esperaba una copia preparada", got.state, got.err)
		}
		client.helperMu.Lock()
		got.state.timer.Stop()
		client.helperMu.Unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("la segunda preparación no terminó")
	}
	client.helperCleanupWG.Wait()
}

// La limpieza por inactividad también verifica antes de borrar.
func TestIdleHelperCleanupDeletesVerifiedCopies(t *testing.T) {
	api := newFakeHelperAPI()
	client, bot := newHelperTestClient(api)
	client.cfg.BotHelperIdleTimeout = 10 * time.Millisecond
	api.onSendMedia = func(_ context.Context, req *tg.MessagesSendMediaRequest) (tg.UpdatesClass, error) {
		updates := api.sentCopyUpdates(req)
		go client.routeHelperIncoming(helperIncoming{bot: bot, message: &tg.Message{ID: 1, Message: req.Message, Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: 99, AccessHash: 2}}}})
		return updates, nil
	}
	state, err := client.prepareHelperCopies(context.Background(), helperTestFile)
	if err != nil {
		t.Fatalf("prepareHelperCopies() error = %v", err)
	}
	copyID := state.messageID[bot]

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
