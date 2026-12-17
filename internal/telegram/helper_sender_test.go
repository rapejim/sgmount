package telegram

import (
	"testing"

	"github.com/gotd/td/tg"
)

// SGM-020: un bot ayudante solo atiende los mensajes del Userbot.
func TestFromUser(t *testing.T) {
	const userbot, stranger = 1001, 2002
	private := func(peer int64) *tg.Message { return &tg.Message{PeerID: &tg.PeerUser{UserID: peer}} }
	withFrom := func(from int64) *tg.Message {
		m := &tg.Message{PeerID: &tg.PeerUser{UserID: from}}
		m.SetFromID(&tg.PeerUser{UserID: from})
		return m
	}
	group := &tg.Message{PeerID: &tg.PeerChat{ChatID: userbot}}

	cases := []struct {
		name string
		msg  *tg.Message
		want bool
	}{
		{"privado del Userbot sin from_id", private(userbot), true},
		{"privado del Userbot con from_id", withFrom(userbot), true},
		{"privado de otra cuenta", private(stranger), false},
		{"otra cuenta con from_id", withFrom(stranger), false},
		{"chat de grupo con el mismo número", group, false},
	}
	for _, tc := range cases {
		if got := fromUser(tc.msg, userbot); got != tc.want {
			t.Errorf("%s: fromUser = %v, quiero %v", tc.name, got, tc.want)
		}
	}
	if fromUser(private(userbot), 0) {
		t.Error("sin ID del Userbot no se debe aceptar ningún mensaje")
	}
}

// Los mensajes que nadie espera se descartan sin bloquear ni registrar.
func TestRouteHelperIncomingDropsUnexpected(t *testing.T) {
	c := NewClient(nil)
	bot := &Client{botUsername: "ayudante"}
	for i := 0; i < 1000; i++ {
		c.routeHelperIncoming(helperIncoming{bot: bot, message: &tg.Message{ID: i, Message: "hola"}})
	}
}
