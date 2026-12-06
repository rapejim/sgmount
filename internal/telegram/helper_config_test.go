package telegram

import (
	"testing"

	"github.com/rapejim/sgmount/internal/config"
)

// SGM-009: el cliente de un bot ayudante no tiene acceso a la sesión del Userbot.
func TestHelperClientHasNoUserSession(t *testing.T) {
	user := NewClient(&config.Config{StringSession: "c2Vzc2lvbg==", BotTokens: []string{"111:aaa", "222:bbb"}})
	for _, token := range user.cfg.BotTokens {
		bot := user.newHelperClient(token)
		if !bot.isHelper {
			t.Fatal("el cliente debe marcarse como ayudante")
		}
		if bot.cfg.StringSession != "" {
			t.Fatal("un bot ayudante no debe recibir la sesión del Userbot")
		}
		if len(bot.cfg.BotTokens) != 1 || bot.cfg.BotTokens[0] != token {
			t.Fatal("un bot ayudante solo debe conocer su propio token")
		}
		if bot.cfg == user.cfg {
			t.Fatal("el ayudante no debe compartir la configuración del Userbot")
		}
	}
	if user.cfg.StringSession == "" {
		t.Fatal("crear ayudantes no debe borrar la sesión del Userbot")
	}
}
