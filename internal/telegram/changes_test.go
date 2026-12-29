package telegram

import (
	"context"
	"errors"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/rapejim/sgmount/internal/config"
)

// fakeChangesAPI responde a updates.getChannelDifference según el punto pedido.
type fakeChangesAPI struct {
	pages map[int]tg.UpdatesChannelDifferenceClass
	err   error
	calls int
}

func (f *fakeChangesAPI) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	switch req := input.(type) {
	case *tg.UpdatesGetChannelDifferenceRequest:
		f.calls++
		if f.err != nil {
			return f.err
		}
		page, ok := f.pages[req.Pts]
		if !ok {
			return errors.New("punto inesperado")
		}
		return encodeInto(&tg.UpdatesChannelDifferenceBox{ChannelDifference: page}, output)
	case *tg.MessagesGetForumTopicsByIDRequest:
		f.calls++
		result := &tg.MessagesForumTopics{}
		for _, id := range req.Topics {
			if id >= 1000 {
				result.Topics = append(result.Topics, &tg.ForumTopicDeleted{ID: id})
				continue
			}
			title := "Tema"
			if id == 7 {
				title = "Normas"
			}
			result.Topics = append(result.Topics, &tg.ForumTopic{ID: id, Title: title, Peer: &tg.PeerChannel{ChannelID: 1}, FromID: &tg.PeerUser{UserID: 1}})
		}
		return encodeInto(result, output)
	default:
		return errors.New("petición no simulada")
	}
}

func newChangesTestClient(api *fakeChangesAPI) *Client {
	client := NewClient(&config.Config{IncludeExtensions: map[string]bool{".mkv": true}, ExcludeTopicNames: map[string]bool{"normas": true}})
	client.rawAPI = tg.NewClient(api)
	client.peer = &tg.InputPeerChannel{ChannelID: 1}
	client.channel = &tg.InputChannel{ChannelID: 1}
	return client
}

func fileMessage(id int, topicID int, name string) *tg.Message {
	message := &tg.Message{ID: id, PeerID: &tg.PeerChannel{ChannelID: 1}}
	message.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{
		ID: int64(id) * 10, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: name}},
	}})
	header := &tg.MessageReplyHeader{ForumTopic: true}
	header.SetReplyToMsgID(topicID)
	message.SetReplyTo(header)
	return message
}

func TestChangesSinceFollowsPages(t *testing.T) {
	topicEdit := &tg.MessageService{ID: 23, PeerID: &tg.PeerChannel{ChannelID: 1}, Action: &tg.MessageActionTopicEdit{Title: "Nuevo título"}}
	header := &tg.MessageReplyHeader{ForumTopic: true}
	header.SetReplyToMsgID(5)
	topicEdit.SetReplyTo(header)

	api := &fakeChangesAPI{pages: map[int]tg.UpdatesChannelDifferenceClass{
		100: &tg.UpdatesChannelDifference{Pts: 150, NewMessages: []tg.MessageClass{
			fileMessage(20, 5, "a.mkv"), fileMessage(21, 5, "nota.txt"), fileMessage(22, 5, "b.mkv"), topicEdit,
		}},
		150: &tg.UpdatesChannelDifference{Final: true, Pts: 160, OtherUpdates: []tg.UpdateClass{
			&tg.UpdateDeleteChannelMessages{ChannelID: 1, Messages: []int{22, 3}},
			&tg.UpdateEditChannelMessage{Message: fileMessage(20, 5, "a2.mkv")},
			&tg.UpdateEditChannelMessage{Message: fileMessage(4, 5, "ya-no.txt")},
		}},
	}}
	changes, err := newChangesTestClient(api).ChangesSince(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if changes.Point != 160 || api.calls != 2 {
		t.Fatalf("punto %d tras %d peticiones, se esperaba 160 tras 2", changes.Point, api.calls)
	}
	if file := changes.Files[20]; file == nil || file.FileName != "a2.mkv" || file.TopicID != 5 {
		t.Fatalf("mensaje editado: %+v", file)
	}
	for _, id := range []int{21, 22, 3, 4} {
		if file, ok := changes.Files[id]; !ok || file != nil {
			t.Fatalf("el mensaje %d debe constar sin fichero: %+v, %v", id, file, ok)
		}
	}
	if !changes.Deleted[22] || !changes.Deleted[3] || changes.Deleted[4] || !changes.EditedTopics[5] {
		t.Fatalf("borrados %v, temas editados %v", changes.Deleted, changes.EditedTopics)
	}
}

func TestChangesSinceWithoutNews(t *testing.T) {
	api := &fakeChangesAPI{pages: map[int]tg.UpdatesChannelDifferenceClass{100: &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 100}}}
	changes, err := newChangesTestClient(api).ChangesSince(context.Background(), 100)
	if err != nil || changes.Point != 100 || len(changes.Files) != 0 || api.calls != 1 {
		t.Fatalf("(%+v, %v) tras %d peticiones", changes, err, api.calls)
	}
}

func TestChangesSinceAsksForFullSync(t *testing.T) {
	shortServerErrorBackoff(t)
	for name, api := range map[string]*fakeChangesAPI{
		"demasiado antiguo": {pages: map[int]tg.UpdatesChannelDifferenceClass{100: &tg.UpdatesChannelDifferenceTooLong{Final: true, Dialog: &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 1}}}}},
		"punto no válido":   {err: tgerr.New(400, "PERSISTENT_TIMESTAMP_INVALID")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := newChangesTestClient(api).ChangesSince(context.Background(), 100); !errors.Is(err, ErrTooManyChanges) {
				t.Fatalf("error = %v, se esperaba ErrTooManyChanges", err)
			}
		})
	}
	api := &fakeChangesAPI{err: tgerr.New(500, "PERSISTENT_TIMESTAMP_OUTDATED")}
	if _, err := newChangesTestClient(api).ChangesSince(context.Background(), 100); err == nil || errors.Is(err, ErrTooManyChanges) {
		t.Fatalf("un error pasajero no debe confundirse con ErrTooManyChanges: %v", err)
	}
}

func TestFetchTopicsByIDSkipsDeletedAndExcluded(t *testing.T) {
	api := &fakeChangesAPI{}
	ids := []int{5, 7, 1000}
	for id := 100; id < 250; id++ {
		ids = append(ids, id)
	}
	topics, err := newChangesTestClient(api).FetchTopicsByID(context.Background(), ids)
	if err != nil || len(topics) != 151 || api.calls != 2 {
		t.Fatalf("%d temas en %d peticiones (%v), se esperaban 151 en 2", len(topics), api.calls, err)
	}
	for _, topic := range topics {
		if topic.ID == 7 || topic.ID == 1000 {
			t.Fatalf("el tema %d no debía incluirse", topic.ID)
		}
	}
}
