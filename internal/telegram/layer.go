package telegram

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"sync"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
)

// Telegram contesta a veces con constructores de un layer anterior al que se
// declaró al conectar (https://core.telegram.org/api/invoking), y gotd solo
// conoce los del suyo. Estos son los de las respuestas que usa sgmount; solo se
// diferencian de los actuales en que no llevan la lista de temas.
const (
	oldChannelDifferenceID        = 0x2064674e
	oldChannelDifferenceTooLongID = 0xa4bcc6fe
	oldPeerDialogsID              = 0x3371c354
)

// layerInvoker hace que las respuestas de un layer anterior no sean un error:
// convierte las que conoce y, ante cualquier otra, declara de nuevo el layer y
// repite la petición una vez.
type layerInvoker struct {
	next   tg.Invoker
	device telegram.DeviceConfig
	appID  int

	announceOld sync.Once
}

func (l *layerInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	decoder := &oldLayerDecoder{output: output, onOld: func() {
		l.announceOld.Do(func() {
			slog.Info("Telegram contesta con un formato antiguo; sgmount lo convierte")
		})
	}}
	err := l.next.Invoke(ctx, input, decoder)
	var unexpected *bin.UnexpectedIDErr
	if !errors.As(err, &unexpected) {
		return err
	}
	query, ok := repeatableRequest(input)
	if !ok {
		return err
	}
	slog.Warn("Telegram ha contestado con un formato desconocido; se vuelve a inicializar la conexión y se repite la petición", "err", err)
	return l.next.Invoke(ctx, &tg.InvokeWithLayerRequest{Layer: tg.Layer, Query: &tg.InitConnectionRequest{
		APIID:          l.appID,
		DeviceModel:    l.device.DeviceModel,
		SystemVersion:  l.device.SystemVersion,
		AppVersion:     l.device.AppVersion,
		SystemLangCode: l.device.SystemLangCode,
		LangPack:       l.device.LangPack,
		LangCode:       l.device.LangCode,
		Query:          query,
	}}, decoder)
}

// repeatableRequest devuelve la petición si solo consulta datos. Las demás no se
// repiten: Telegram ya las ha ejecutado aunque no se entienda la respuesta.
func repeatableRequest(input bin.Encoder) (bin.Object, bool) {
	switch req := input.(type) {
	case *tg.UpdatesGetChannelDifferenceRequest, *tg.ChannelsGetFullChannelRequest,
		*tg.MessagesGetPeerDialogsRequest, *tg.MessagesSearchRequest,
		*tg.MessagesGetForumTopicsRequest, *tg.MessagesGetForumTopicsByIDRequest:
		query, ok := req.(bin.Object)
		return query, ok
	}
	return nil, false
}

// oldLayerDecoder pasa a output la respuesta, convertida antes al formato
// actual si es de un layer anterior conocido.
type oldLayerDecoder struct {
	output bin.Decoder
	onOld  func()
}

func (d *oldLayerDecoder) Decode(b *bin.Buffer) error {
	if converted := upgradeOldResponse(b.Buf); converted != nil {
		d.onOld()
		b.ResetTo(converted)
	}
	return d.output.Decode(b)
}

// upgradeOldResponse devuelve la respuesta con el formato actual, o nil si no es
// una de las antiguas conocidas.
func upgradeOldResponse(response []byte) []byte {
	if len(response) < bin.Word {
		return nil
	}
	id, body := binary.LittleEndian.Uint32(response), response[bin.Word:]
	header := &bin.Buffer{}
	switch id {
	case oldChannelDifferenceID:
		// Ya llevaba flags: sin el de los temas, el resto es idéntico.
		header.PutID(tg.UpdatesChannelDifferenceTypeID)
	case oldChannelDifferenceTooLongID:
		header.PutID(tg.UpdatesChannelDifferenceTooLongTypeID)
	case oldPeerDialogsID:
		header.PutID(tg.MessagesPeerDialogsTypeID)
		header.PutUint32(0) // flags, que antes no existía
	default:
		return nil
	}
	return append(header.Buf, body...)
}
