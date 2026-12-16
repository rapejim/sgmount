package config

import (
	"os"
	"testing"
)

var osUnsetenv = os.Unsetenv

func baseEnv(t *testing.T) {
	t.Setenv("TELEGRAM_API_ID", "12345")
	t.Setenv("TELEGRAM_API_HASH", "abcdef0123456789")
	t.Setenv("TELEGRAM_CHAT_ID", "-1001234567890")
	t.Setenv("TELEGRAM_STRING_SESSION", "c2Vzc2lvbg==")
}

// SGM-008: permisos del montaje.
func TestModes(t *testing.T) {
	cases := []struct {
		name             string
		env              map[string]string
		file, dir        uint32
		wantErr, warning bool
	}{
		{"con PUID/PGID: solo propietario y grupo", map[string]string{"PUID": "1001", "PGID": "1001"}, 0440, 0550, false, false},
		{"sin PUID/PGID: legible por todos y aviso", nil, 0444, 0555, false, true},
		{"modos explícitos", map[string]string{"PUID": "99", "PGID": "100", "FILE_MODE": "0444", "DIR_MODE": "755"}, 0444, 0755, false, false},
		{"modo explícito con PUID 0 sin aviso", map[string]string{"FILE_MODE": "0400"}, 0400, 0550, false, false},
		{"modo no octal", map[string]string{"FILE_MODE": "0999"}, 0, 0, true, false},
		{"modo cero", map[string]string{"FILE_MODE": "0"}, 0, 0, true, false},
		{"bits especiales", map[string]string{"DIR_MODE": "4755"}, 0, 0, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			baseEnv(t)
			for _, k := range []string{"PUID", "PGID", "FILE_MODE", "DIR_MODE"} {
				t.Setenv(k, "")
			}
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			// t.Setenv("X", "") define la variable vacía; para "sin definir"
			// se usa unsetenv en las que el caso no fija.
			for _, k := range []string{"FILE_MODE", "DIR_MODE"} {
				if _, ok := tc.env[k]; !ok {
					unsetenv(t, k)
				}
			}
			cfg, err := LoadFromEnv()
			if tc.wantErr {
				if err == nil {
					t.Fatal("se esperaba error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.FileMode != tc.file || cfg.DirMode != tc.dir {
				t.Fatalf("modos = %#o/%#o, quiero %#o/%#o", cfg.FileMode, cfg.DirMode, tc.file, tc.dir)
			}
			warned := false
			for _, w := range cfg.Warnings {
				if len(w) > 0 && w[:4] == "PUID" {
					warned = true
				}
			}
			if warned != tc.warning {
				t.Fatalf("aviso = %v, quiero %v (%v)", warned, tc.warning, cfg.Warnings)
			}
		})
	}
}

func unsetenv(t *testing.T, k string) {
	t.Helper()
	if err := osUnsetenv(k); err != nil {
		t.Fatal(err)
	}
}
