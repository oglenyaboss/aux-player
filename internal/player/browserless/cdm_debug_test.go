//go:build linux || darwin || windows

package browserless

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCDMInterfaceDebugLine(t *testing.T) {
	for _, version := range []int{10, 11} {
		var buf bytes.Buffer
		logCDMInterface(&buf, version)

		got := strings.TrimSpace(buf.String())
		fields := strings.Fields(got)
		if len(fields) != 4 {
			t.Fatalf("debug line = %q, want a timestamp and one [cdm] field", got)
		}
		if _, err := time.Parse("2006-01-02 15:04:05.000", fields[0]+" "+fields[1]); err != nil {
			t.Fatalf("debug line without timestamp: %q", got)
		}
		if want := fmt.Sprintf("interface=%d", version); fields[3] != want || fields[2] != "[cdm]" {
			t.Fatalf("debug line = %q, want [cdm] %s only", got, want)
		}
		if strings.Contains(got, "/") || strings.Contains(got, "aux-cdm") {
			t.Fatalf("debug line leaked a path or C prefix: %q", got)
		}
	}

	logCDMInterface(nil, 10)
}
