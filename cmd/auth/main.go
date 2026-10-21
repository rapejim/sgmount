package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
)

// TerminalAuth implementa los callbacks interactivos para login de usuario por consola.
type TerminalAuth struct {
	reader *bufio.Reader
}

func (t *TerminalAuth) Phone(ctx context.Context) (string, error) {
	fmt.Print("Introduzca su número de teléfono con prefijo internacional (ej: +34600112233): ")
	phone, _ := t.reader.ReadString('\n')
	return strings.TrimSpace(phone), nil
}

func (t *TerminalAuth) Password(ctx context.Context) (string, error) {
	fmt.Print("Introduzca su contraseña de verificación en dos pasos (2FA): ")
	pass, _ := t.reader.ReadString('\n')
	return strings.TrimSpace(pass), nil
}

func (t *TerminalAuth) Code(ctx context.Context, sentCode *telegram.AuthSentCode) (string, error) {
	fmt.Print("Introduzca el código de verificación recibido por Telegram/SMS: ")
	code, _ := t.reader.ReadString('\n')
	return strings.TrimSpace(code), nil
}

func (t *TerminalAuth) AcceptTermsOfService(ctx context.Context, tos telegram.HelpTermsOfService) error {
	return nil
}

func (t *TerminalAuth) SignUp(ctx context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, fmt.Errorf("el registro de cuentas nuevas no está soportado")
}

func main() {
	reader := bufio.NewReader(os.Stdin)

	fmt.Println("================================================================")
	fmt.Println("      Generador de TELEGRAM_STRING_SESSION para sgmount         ")
	fmt.Println("================================================================")
	fmt.Println("Este asistente te guiará para iniciar sesión en tu cuenta de")
	fmt.Println("Telegram y generar la cadena de sesión para tu archivo .env.")
	fmt.Println()

	// 1. Obtener API ID
	apiIDStr := os.Getenv("TELEGRAM_API_ID")
	if apiIDStr == "" {
		fmt.Print("Introduzca su TELEGRAM_API_ID (de my.telegram.org): ")
		apiIDStr, _ = reader.ReadString('\n')
		apiIDStr = strings.TrimSpace(apiIDStr)
	}

	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil || apiID <= 0 {
		fmt.Printf("Error: API ID inválido: %s\n", apiIDStr)
		os.Exit(1)
	}

	// 2. Obtener API HASH
	apiHash := os.Getenv("TELEGRAM_API_HASH")
	if apiHash == "" {
		fmt.Print("Introduzca su TELEGRAM_API_HASH (de my.telegram.org): ")
		apiHash, _ = reader.ReadString('\n')
		apiHash = strings.TrimSpace(apiHash)
	}

	if apiHash == "" {
		fmt.Println("Error: API HASH no puede estar vacío.")
		os.Exit(1)
	}

	// 3. Iniciar cliente en memoria para capturar la sesión
	storage := &session.StorageMemory{}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: storage,
	})

	ctx := context.Background()

	err = client.Run(ctx, func(ctx context.Context) error {
		termAuth := &TerminalAuth{reader: reader}
		flow := auth.NewFlow(termAuth, auth.SendCodeOptions{})

		if err := client.Auth().IfNecessary(ctx, flow); err != nil {
			return fmt.Errorf("error durante el flujo de autenticación: %w", err)
		}

		user, err := client.Self(ctx)
		if err != nil {
			return fmt.Errorf("error obteniendo información de usuario: %w", err)
		}

		fmt.Println()
		fmt.Printf("¡Autenticación exitosa! Conectado como: %s %s (@%s, ID: %d)\n",
			user.FirstName, user.LastName, user.Username, user.ID)

		// Extraer datos de sesión serializados
		sessionData, err := storage.LoadSession(ctx)
		if err != nil {
			return fmt.Errorf("error extrayendo datos de sesión: %w", err)
		}

		encoder := session.CompatibleData{}
		strSession, err := encoder.MarshalString(sessionData)
		if err != nil {
			return fmt.Errorf("error serializando cadena de sesión: %w", err)
		}

		fmt.Println()
		fmt.Println("----------------------------------------------------------------")
		fmt.Println("COPIA LA SIGUIENTE LÍNEA EN TU ARCHIVO .env:")
		fmt.Println("----------------------------------------------------------------")
		fmt.Printf("TELEGRAM_STRING_SESSION=%s\n", strSession)
		fmt.Println("----------------------------------------------------------------")
		fmt.Println("Mantén esta cadena segura, ya que equivale a tus credenciales de acceso.")
		return nil
	})

	if err != nil {
		fmt.Printf("\nOcurrió un error: %v\n", err)
		os.Exit(1)
	}
}
