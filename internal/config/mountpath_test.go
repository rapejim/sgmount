package config

import (
	"os"
	"path/filepath"
	"testing"
)

func withMountinfo(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := mountinfoPath
	mountinfoPath = path
	t.Cleanup(func() { mountinfoPath = prev })
}

func TestResolveMountPath(t *testing.T) {
	legacyBind := "36 25 8:1 /mnt/user/telegram /mnt/telegram rw,relatime shared:1 - ext4 /dev/sda1 rw\n"
	cases := []struct {
		name, env, mountinfo, want string
		legacy                     bool
	}{
		{"por defecto", "", "", DefaultMountPath, false},
		{"MOUNT_PATH manda", "/mnt/otra", legacyBind, "/mnt/otra", false},
		{"compatibilidad con /mnt/telegram enlazada", "", legacyBind, LegacyMountPath, true},
		{"carpeta padre enlazada", "", "36 25 8:1 /docker/sgmount /mnt/host rw - ext4 /dev/sda1 rw\n", DefaultMountPath, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MOUNT_PATH", tc.env)
			withMountinfo(t, tc.mountinfo)
			got, legacy := ResolveMountPath()
			if got != tc.want || legacy != tc.legacy {
				t.Fatalf("ResolveMountPath() = %q, %v; quiero %q, %v", got, legacy, tc.want, tc.legacy)
			}
		})
	}
}

func TestUnescapeMountinfo(t *testing.T) {
	if got := unescapeMountinfo(`/mnt/mis\040pelis`); got != "/mnt/mis pelis" {
		t.Fatalf("unescapeMountinfo() = %q", got)
	}
}
