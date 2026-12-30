package telegram

import (
	"context"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// fakeLayerAPI contesta a cada petición con los bytes de responses, en orden.
type fakeLayerAPI struct {
	responses [][]byte
	inputs    []bin.Encoder
}

func (f *fakeLayerAPI) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	response := f.responses[min(len(f.inputs), len(f.responses)-1)]
	f.inputs = append(f.inputs, input)
	return output.Decode(&bin.Buffer{Buf: append([]byte(nil), response...)})
}

// withID codifica value y le cambia el constructor. dropFlags quita además el
// campo flags que va detrás.
func withID(t *testing.T, value bin.Encoder, id uint32, dropFlags bool) []byte {
	t.Helper()
	var b bin.Buffer
	if err := value.Encode(&b); err != nil {
		t.Fatal(err)
	}
	body := b.Buf[bin.Word:]
	if dropFlags {
		body = body[bin.Word:]
	}
	return append(binary.LittleEndian.AppendUint32(nil, id), body...)
}

func newLayerClient(api tg.Invoker) *Client {
	client := newChangesTestClient(nil)
	device := telegram.DeviceConfig{}
	device.SetDefaults()
	client.rawAPI = tg.NewClient(&layerInvoker{next: api, device: device, appID: 7})
	return client
}

func TestOldChannelDifferenceIsUnderstood(t *testing.T) {
	api := &fakeLayerAPI{responses: [][]byte{withID(t, &tg.UpdatesChannelDifference{
		Final: true, Pts: 160, NewMessages: []tg.MessageClass{fileMessage(20, 5, "a.mkv")},
		OtherUpdates: []tg.UpdateClass{&tg.UpdateDeleteChannelMessages{ChannelID: 1, Messages: []int{3}}},
	}, oldChannelDifferenceID, false)}}
	changes, err := newLayerClient(api).ChangesSince(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if changes.Point != 160 || changes.Files[20] == nil || !changes.Deleted[3] || len(api.inputs) != 1 {
		t.Fatalf("%+v tras %d peticiones", changes, len(api.inputs))
	}
}

func TestOldChannelDifferenceTooLongIsUnderstood(t *testing.T) {
	api := &fakeLayerAPI{responses: [][]byte{withID(t, &tg.UpdatesChannelDifferenceTooLong{
		Final: true, Dialog: &tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 1}},
	}, oldChannelDifferenceTooLongID, false)}}
	if _, err := newLayerClient(api).ChangesSince(context.Background(), 100); !errors.Is(err, ErrTooManyChanges) {
		t.Fatalf("error: %v", err)
	}
}

func TestOldPeerDialogsIsUnderstood(t *testing.T) {
	dialog := &tg.Dialog{Peer: &tg.PeerUser{UserID: 9}}
	dialog.SetFolderID(1)
	api := &fakeLayerAPI{responses: [][]byte{withID(t, &tg.MessagesPeerDialogs{Dialogs: []tg.DialogClass{dialog}}, oldPeerDialogsID, true)}}
	if err := newLayerClient(api).archiveHelperPeer(context.Background(), &tg.InputPeerUser{UserID: 9}); err != nil {
		t.Fatal(err)
	}
}

func TestUnknownResponseReinitializesConnection(t *testing.T) {
	good := withID(t, &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 100}, tg.UpdatesChannelDifferenceEmptyTypeID, false)
	unknown := withID(t, &tg.UpdatesChannelDifferenceEmpty{Final: true, Pts: 100}, 0x12345678, false)

	api := &fakeLayerAPI{responses: [][]byte{unknown, good}}
	if _, err := newLayerClient(api).ChangesSince(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	wrapped, ok := api.inputs[1].(*tg.InvokeWithLayerRequest)
	if !ok || wrapped.Layer != tg.Layer {
		t.Fatalf("segunda petición: %T", api.inputs[1])
	}
	init, ok := wrapped.Query.(*tg.InitConnectionRequest)
	if !ok || init.APIID != 7 || init.DeviceModel == "" {
		t.Fatalf("inicialización: %+v", wrapped.Query)
	}
	if _, ok := init.Query.(*tg.UpdatesGetChannelDifferenceRequest); !ok {
		t.Fatalf("petición repetida: %T", init.Query)
	}

	api = &fakeLayerAPI{responses: [][]byte{unknown}}
	if _, err := newLayerClient(api).ChangesSince(context.Background(), 100); err == nil || len(api.inputs) != 2 {
		t.Fatalf("error %v tras %d peticiones, se esperaba un fallo tras 2", err, len(api.inputs))
	}
}

func TestRequestWithEffectsIsNotRepeated(t *testing.T) {
	api := &fakeLayerAPI{responses: [][]byte{binary.LittleEndian.AppendUint32(nil, 0x12345678)}}
	_, err := newLayerClient(api).rawAPI.MessagesSendMessage(context.Background(), &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}})
	if err == nil || len(api.inputs) != 1 {
		t.Fatalf("error %v tras %d peticiones", err, len(api.inputs))
	}
}
