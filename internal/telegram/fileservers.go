package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/gotd/td/pool"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	// fileServersPause es cuánto se dejan de usar los servidores de ficheros
	// tras un fallo. Se duplica con cada fallo seguido hasta
	// fileServersMaxPause, para que una red que no llega a ellos no retrase
	// una lectura cada minuto.
	fileServersPause    = time.Minute
	fileServersMaxPause = time.Hour
	// maxConnResends son los reenvíos de un chunk cuya conexión se cerró antes
	// de pedirlo por los servidores normales.
	maxConnResends = 4
	// fileServersParallelism son los chunks de un fichero que una cuenta
	// descarga a la vez por los servidores de ficheros. gotd admite 8 por
	// cuenta (2 conexiones con 4 peticiones): la mitad deja sitio a las
	// lecturas y a otros ficheros.
	fileServersParallelism = 4
)

// connResendPause es la espera antes del primer reenvío de un chunk cuya
// conexión se cerró; se duplica en los siguientes.
var connResendPause = 100 * time.Millisecond

// fileServers descarga chunks por los servidores de Telegram dedicados a
// ficheros (dcOption.media_only). Telegram limita upload.getFile por los
// servidores normales a unos pocos MB/s por cuenta, con FLOOD_WAIT, y no por
// estos. gotd usa los normales si la cuenta no tiene servidores de ficheros en
// el centro de datos.
//
// El valor cero está desactivado: todo va por la conexión principal.
type fileServers struct {
	// open devuelve el invocador para un centro de datos (Client.FileDC).
	open func(ctx context.Context, dc int) (tg.Invoker, error)
	// available indica si la cuenta tiene servidores de ficheros en dc.
	available func(dc int) bool

	mu          sync.Mutex
	pausedUntil time.Time
	failures    int // fallos seguidos, sin una descarga correcta entre medias
	announced   map[int]struct{}
}

// useFileServers activa los servidores de ficheros de client si la
// configuración lo permite. Se llama antes de publicar la readiness.
func (c *Client) useFileServers(client *telegram.Client) {
	if !c.cfg.MediaServers {
		return
	}
	c.files.open = client.FileDC
	c.files.available = func(dc int) bool {
		for _, option := range client.Config().DCOptions {
			if option.ID == dc && option.MediaOnly && !option.CDN {
				return true
			}
		}
		return false
	}
}

// active indica si se puede pedir un chunk de dc a los servidores de ficheros.
func (f *fileServers) active(dc int) bool {
	if f.open == nil || dc <= 0 {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return !time.Now().Before(f.pausedUntil)
}

// downloadParallelism es cuántos chunks de dc conviene que descargue esta cuenta
// a la vez. Por los servidores normales, uno: más peticiones no aumentan la
// velocidad y provocan FLOOD_WAIT.
func (c *Client) downloadParallelism(dc int) int {
	if c.files.active(dc) && c.files.available(dc) && c.floodGate.Remaining() == 0 {
		return fileServersParallelism
	}
	return 1
}

// fail pausa los servidores de ficheros y devuelve la pausa. Los fallos de
// peticiones simultáneas cuentan como uno: devuelve 0 si ya estaban en pausa.
func (f *fileServers) fail() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	if now.Before(f.pausedUntil) {
		return 0
	}
	pause := fileServersMaxPause
	if f.failures < 6 { // 1, 2, 4, 8, 16 y 32 minutos
		pause = fileServersPause << f.failures
	}
	f.failures++
	f.pausedUntil = now.Add(pause)
	return pause
}

// succeed olvida los fallos anteriores. Devuelve true la primera vez que se
// descarga de dc.
func (f *fileServers) succeed(dc int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failures = 0
	if _, done := f.announced[dc]; done {
		return false
	}
	if f.announced == nil {
		f.announced = make(map[int]struct{})
	}
	f.announced[dc] = struct{}{}
	return true
}

// pauseFileServers deja de usar los servidores de ficheros durante un tiempo;
// los chunks se piden mientras tanto por la conexión principal.
func (c *Client) pauseFileServers(dc int, err error) {
	if pause := c.files.fail(); pause > 0 {
		slog.Warn("Los servidores de ficheros de Telegram fallan; se descarga por los normales", "quien", c.downloaderName(), "dc", dc, "pausa", pause, "err", err)
	}
}

// uploadGetFile pide un chunk de un fichero alojado en dc a los servidores de
// ficheros o, si no están disponibles, por la conexión principal.
func (c *Client) uploadGetFile(ctx context.Context, dc int, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	for resends := 0; c.files.active(dc); resends++ {
		res, err := c.getFromFileServers(ctx, dc, req)
		if err == nil {
			if c.files.succeed(dc) {
				slog.Info("Descargando de Telegram", "quien", c.downloaderName(), "dc", dc, "servidores_de_ficheros", c.files.available(dc))
			}
			return res, nil
		}
		if ctx.Err() != nil {
			// Sin respuesta a tiempo: puede que no se llegue a esos servidores.
			// Una lectura cancelada por quien la pidió no dice nada de ellos.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				c.pauseFileServers(dc, err)
			}
			return nil, err
		}
		if _, isRPC := tgerr.As(err); isRPC {
			return nil, err // respuesta de Telegram: la trata quien llama
		}
		if !isConnClosed(err) || resends >= maxConnResends {
			c.pauseFileServers(dc, err)
			break
		}
		// Estos servidores cierran conexiones con carga sostenida. Pedir un
		// chunk no tiene efectos, así que se repite por otra conexión.
		slog.Debug("Conexión cerrada al descargar un chunk; se vuelve a pedir", "quien", c.downloaderName(), "dc", dc, "reenvio", resends+1, "err", err)
		select {
		case <-time.After(connResendPause << resends):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.rawAPI.UploadGetFile(ctx, req)
}

func (c *Client) getFromFileServers(ctx context.Context, dc int, req *tg.UploadGetFileRequest) (tg.UploadFileClass, error) {
	invoker, err := c.files.open(ctx, dc)
	if err != nil {
		// %v y no %w: un error RPC al abrir la conexión (p. ej. un FLOOD_WAIT
		// al autorizarla) no es la respuesta a la descarga.
		return nil, fmt.Errorf("conectar con los servidores de ficheros: %v", err)
	}
	return tg.NewClient(invoker).UploadGetFile(ctx, req)
}

// isConnClosed indica si la conexión se cerró sin respuesta a la petición.
func isConnClosed(err error) bool {
	for _, target := range []error{
		pool.ErrConnDead, rpc.ErrEngineClosed, rpc.ErrResultLost,
		io.EOF, io.ErrUnexpectedEOF, net.ErrClosed,
		syscall.EPIPE, syscall.ECONNRESET, syscall.ECONNABORTED,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
