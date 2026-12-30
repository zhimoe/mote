//go:build darwin

package clipboard

import (
	"strings"
	"testing"
)

func TestMacOSPasteboardJXAUsesArgvAndAppKit(t *testing.T) {
	for _, want := range []string{`ObjC.import("AppKit")`, `argv[0]`, `NSBitmapImageRep`, `TIFFRepresentation`} {
		if !strings.Contains(macOSPasteboardJXA, want) {
			t.Fatalf("macOSPasteboardJXA missing %q", want)
		}
	}
}
