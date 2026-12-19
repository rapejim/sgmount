package fuse

import (
	"bufio"
	"strings"
	"testing"
)

func TestMountedIn(t *testing.T) {
	info := strings.Join([]string{
		`24 1 0:21 / / rw,relatime shared:1 - ext4 /dev/vda rw`,
		`40 24 0:45 / /mnt/host/media rw,nosuid,nodev,relatime shared:32 - fuse.sgmount sgmount rw,user_id=99,group_id=100,allow_other`,
		`41 24 0:46 / /mnt/otro rw,relatime - fuse.rclone remote: rw`,
		`42 24 0:47 / /mnt/con\040espacio rw,relatime shared:33 master:2 - fuse.sgmount sgmount rw`,
	}, "\n")
	cases := map[string]bool{
		"/mnt/host/media":     true,
		"/mnt/otro":           false, // otro sistema FUSE
		"/mnt":                false,
		"/mnt/con espacio":    true,
		"/mnt/host/media/sub": false,
	}
	for path, want := range cases {
		if got := mountedIn(bufio.NewScanner(strings.NewReader(info)), path); got != want {
			t.Errorf("mountedIn(%q) = %v, quiero %v", path, got, want)
		}
	}
}

func TestIsStaleOnNormalDir(t *testing.T) {
	if IsStale(t.TempDir()) {
		t.Fatal("un directorio normal no está colgado")
	}
	if IsStale("/no/existe/sgmount") {
		t.Fatal("una ruta inexistente no está colgada")
	}
}
