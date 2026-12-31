package guard

import (
	"strings"
	"testing"
)

func TestWindowsNames(t *testing.T) {
	for _, name := range []string{"", ".", "..", "\\x", "a\\b", "a/b", "aux", "nUL.txt", "Lpt².c", "clock$", "conin$", "com1 .zip", "data:stream", "report.", "name ", "\x00bad", "\xff", strings.Repeat("a", 256)} {
		if WindowsName(name) {
			t.Errorf("accepted %q", name)
		}
	}
	for _, name := range []string{"data", "报告 #1.txt", "报告.7z", ".env", "a..b", "COM10.txt", "device.Com1"} {
		if !WindowsName(name) {
			t.Errorf("rejected %q", name)
		}
	}
}
