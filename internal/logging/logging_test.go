package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestLevels(t *testing.T) {
	cases := []struct {
		name           string
		debug, verbose bool
		want           []string
	}{
		{"por defecto", false, false, []string{"INFO"}},
		{"debug", true, false, []string{"DEBUG", "INFO"}},
		{"verbose", false, true, []string{"VERBOSE", "DEBUG", "INFO"}},
		{"debug y verbose", true, true, []string{"VERBOSE", "DEBUG", "INFO"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(New(&out, Level(tc.debug, tc.verbose)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			Verbose("detalle", "clave", "valor")
			slog.Debug("depuración")
			slog.Info("información")

			var got []string
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				_, rest, _ := strings.Cut(line, "level=")
				level, _, _ := strings.Cut(rest, " ")
				got = append(got, level)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("niveles = %v, quiero %v", got, tc.want)
			}
		})
	}
}
