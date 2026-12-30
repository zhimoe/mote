//go:build darwin

package clipboard

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Read returns the PNG currently on the macOS clipboard.
func Read(ctx context.Context) (Image, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if path, err := exec.LookPath("pngpaste"); err == nil {
		if out, err := runCommand(ctx, path, "-"); err == nil {
			return validate(out)
		}
	}

	path, err := pasteboardImage(ctx)
	if err != nil {
		return Image{}, err
	}
	defer func() { _ = os.Remove(path) }()
	f, err := os.Open(path)
	if err != nil {
		return Image{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxImageBytes+1))
	closeErr := f.Close()
	if err != nil {
		return Image{}, err
	}
	if closeErr != nil {
		return Image{}, closeErr
	}
	return validate(data)
}

const macOSPasteboardJXA = `function run(argv) {
  ObjC.import("AppKit");
  var outPath = argv[0];
  var pb = $.NSPasteboard.generalPasteboard;
  var img = $.NSImage.alloc.initWithPasteboard(pb);
  if (img.isNil()) { return "no_image"; }
  var tiff = img.TIFFRepresentation;
  if (tiff.isNil()) { return "no_image"; }
  var rep = $.NSBitmapImageRep.imageRepWithData(tiff);
  if (rep.isNil()) { return "no_image"; }
  var pngType = typeof $.NSBitmapImageFileTypePNG !== "undefined" ? $.NSBitmapImageFileTypePNG : 4;
  var png = rep.representationUsingTypeProperties(pngType, $({}));
  if (png.isNil()) { return "no_image"; }
  return png.writeToFileAtomically(outPath, true) ? "ok" : "write_failed";
}`

func pasteboardImage(ctx context.Context) (string, error) {
	f, err := os.CreateTemp("", "mote-clipboard-*.png")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	out, err := runCommand(ctx, "osascript", "-l", "JavaScript", "-e", macOSPasteboardJXA, path)
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		_ = os.Remove(path)
		if err != nil {
			return "", fmt.Errorf("no image found on macOS clipboard: %w", err)
		}
		return "", fmt.Errorf("no image found on macOS clipboard")
	}
	return path, nil
}
