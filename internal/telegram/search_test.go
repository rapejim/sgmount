package telegram

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/rapejim/sgmount/internal/config"
	"github.com/rapejim/sgmount/internal/model"
)

// telegramSearchCap imita el tope de resultados por búsqueda de Telegram.
const telegramSearchCap = 10000

// fakeSearchAPI simula messages.search sobre mensajes ordenados del más nuevo
// al más antiguo, con las fechas límite excluyentes.
type fakeSearchAPI struct {
	messages []*tg.Message
	calls    int
	inexact  bool
	// count, si no es 0, sustituye al total real.
	count int
	// pageLimit, si no es 0, recorta las páginas por debajo de lo pedido.
	pageLimit int
	failAt    int
}

func (f *fakeSearchAPI) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	req, ok := input.(*tg.MessagesSearchRequest)
	if !ok {
		return errors.New("petición no simulada")
	}
	f.calls++
	if f.calls == f.failAt {
		return errors.New("conexión perdida")
	}
	var matches []*tg.Message
	for _, message := range f.messages {
		if message.Date > req.MinDate && message.Date < req.MaxDate {
			matches = append(matches, message)
		}
	}
	total := len(matches)
	if len(matches) > telegramSearchCap {
		matches = matches[:telegramSearchCap]
	}
	limit := req.Limit
	if f.pageLimit > 0 && limit > f.pageLimit {
		limit = f.pageLimit
	}
	var page []tg.MessageClass
	for _, message := range matches {
		if len(page) == limit {
			break
		}
		if req.OffsetID == 0 || message.ID < req.OffsetID {
			page = append(page, message)
		}
	}
	if f.count > 0 {
		total = f.count
	}
	return encodeInto(&tg.MessagesChannelMessages{Inexact: f.inexact, Count: total, Messages: page}, output)
}

// searchMessages crea n ficheros con los ID 1..n y la fecha que da dateOf.
func searchMessages(n int, dateOf func(id int) int) []*tg.Message {
	messages := make([]*tg.Message, 0, n)
	for id := n; id >= 1; id-- {
		message := &tg.Message{ID: id, Date: dateOf(id), PeerID: &tg.PeerChannel{ChannelID: 1}}
		message.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{
			ID: int64(id), Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: fmt.Sprintf("fichero_%d.mkv", id)}},
		}})
		messages = append(messages, message)
	}
	return messages
}

func newSearchTestClient(api *fakeSearchAPI) *Client {
	client := NewClient(&config.Config{IncludeExtensions: map[string]bool{".mkv": true}})
	client.rawAPI = tg.NewClient(api)
	client.peer = &tg.InputPeerChannel{ChannelID: 1}
	return client
}

type searchResult struct {
	files  map[int]bool
	ranges map[string]bool
}

func runSearch(client *Client, start, cutoff int, result *searchResult) error {
	key := func(from, to int) string { return fmt.Sprintf("%d:%d", from, to) }
	return client.SearchFiles(context.Background(), ".mkv", start, cutoff,
		func(from, to int) bool { return result.ranges[key(from, to)] },
		func(from, to int, files []*model.FileItem) error {
			result.ranges[key(from, to)] = true
			for _, file := range files {
				result.files[file.MessageID] = true
			}
			return nil
		})
}

func newSearchResult() *searchResult {
	return &searchResult{files: map[int]bool{}, ranges: map[string]bool{}}
}

func requireAllFiles(t *testing.T, result *searchResult, want int) {
	t.Helper()
	if len(result.files) == want {
		return
	}
	var missing []string
	for id := 1; id <= want; id++ {
		if !result.files[id] {
			missing = append(missing, fmt.Sprint(id))
		}
	}
	sort.Strings(missing)
	if len(missing) > 10 {
		missing = missing[:10]
	}
	t.Fatalf("se encontraron %d ficheros de %d; faltan %s…", len(result.files), want, strings.Join(missing, ", "))
}

const searchStart = 1_700_000_000

func TestSearchFilesUsesOneRangeWhenResultsFit(t *testing.T) {
	const step = 86400
	for _, tc := range []struct{ files, calls int }{
		{0, 1},
		{1, 1},
		{99, 1},
		{100, 2}, // la página llega completa: se confirma que no hay más
		{686, 7},
		{2578, 26},
	} {
		t.Run(fmt.Sprint(tc.files), func(t *testing.T) {
			api := &fakeSearchAPI{messages: searchMessages(tc.files, func(id int) int { return searchStart + (id-1)*step })}
			result := newSearchResult()
			if err := runSearch(newSearchTestClient(api), searchStart, searchStart+(tc.files+1)*step, result); err != nil {
				t.Fatal(err)
			}
			requireAllFiles(t, result, tc.files)
			if api.calls != tc.calls || len(result.ranges) != 1 {
				t.Fatalf("%d peticiones y %d rangos, se esperaban %d y 1", api.calls, len(result.ranges), tc.calls)
			}
		})
	}
}

func TestSearchFilesSplitsAboveTelegramCap(t *testing.T) {
	const total = 25000
	for name, dateOf := range map[string]func(id int) int{
		// Un fichero por segundo: hay mensajes justo en cada límite de rango.
		"uniforme": func(id int) int { return searchStart + id - 1 },
		// Casi todo subido en el último tramo del grupo.
		"concentrado": func(id int) int {
			if id <= 100 {
				return searchStart + (id-1)*86400
			}
			return searchStart + 700*86400 + id*30
		},
	} {
		t.Run(name, func(t *testing.T) {
			messages := searchMessages(total, dateOf)
			api := &fakeSearchAPI{messages: messages}
			result := newSearchResult()
			if err := runSearch(newSearchTestClient(api), searchStart, messages[0].Date+1, result); err != nil {
				t.Fatal(err)
			}
			requireAllFiles(t, result, total)
			if len(result.ranges) < 3 {
				t.Fatalf("%d rangos: ninguno debe acercarse al tope de Telegram", len(result.ranges))
			}
			if maxCalls := total/searchPageSize + 40; api.calls > maxCalls {
				t.Fatalf("%d peticiones, se esperaban como mucho %d", api.calls, maxCalls)
			}
		})
	}
}

func TestSearchFilesResumesFromCompletedRanges(t *testing.T) {
	const total = 25000
	messages := searchMessages(total, func(id int) int { return searchStart + id - 1 })
	full := &fakeSearchAPI{messages: messages}
	if err := runSearch(newSearchTestClient(full), searchStart, searchStart+total, newSearchResult()); err != nil {
		t.Fatal(err)
	}

	api := &fakeSearchAPI{messages: messages, failAt: full.calls / 2}
	result := newSearchResult()
	if err := runSearch(newSearchTestClient(api), searchStart, searchStart+total, result); err == nil {
		t.Fatal("se esperaba el error de la petición fallida")
	}
	if len(result.ranges) == 0 {
		t.Fatal("no se guardó ningún rango antes del fallo")
	}
	api.calls, api.failAt = 0, 0
	if err := runSearch(newSearchTestClient(api), searchStart, searchStart+total, result); err != nil {
		t.Fatal(err)
	}
	requireAllFiles(t, result, total)
	if api.calls >= full.calls {
		t.Fatalf("la reanudación hizo %d peticiones, las mismas que empezar de cero (%d)", api.calls, full.calls)
	}
}

// Un total poco fiable o las páginas incompletas no deben cortar la búsqueda:
// los ficheros que falten desaparecerían del montaje.
func TestSearchFilesDoesNotStopEarly(t *testing.T) {
	const total = 450
	for name, api := range map[string]*fakeSearchAPI{
		"páginas incompletas": {pageLimit: 40},
		"total inexacto":      {pageLimit: 40, inexact: true, count: 30},
		"total por debajo":    {count: 200},
		"total por encima":    {count: 600},
	} {
		t.Run(name, func(t *testing.T) {
			api.messages = searchMessages(total, func(id int) int { return searchStart + id*60 })
			result := newSearchResult()
			if err := runSearch(newSearchTestClient(api), searchStart, searchStart+total*60+1, result); err != nil {
				t.Fatal(err)
			}
			requireAllFiles(t, result, total)
		})
	}
}
