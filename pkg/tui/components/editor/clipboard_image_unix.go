//go:build !darwin && !windows

package editor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

type clipboardTool struct {
	bin        string
	list, read []string
}

func desktopClipboard() *clipboardTool {
	if bin, err := exec.LookPath("wl-paste"); err == nil && os.Getenv("WAYLAND_DISPLAY") != "" {
		return &clipboardTool{bin, []string{"--list-types"}, []string{"--no-newline", "--type"}}
	}
	if bin, err := exec.LookPath("xclip"); err == nil && os.Getenv("DISPLAY") != "" {
		return &clipboardTool{bin, []string{"-selection", "clipboard", "-o", "-t", "TARGETS"}, []string{"-selection", "clipboard", "-o", "-t"}}
	}
	return nil
}

// Always request an advertised type. An untargeted Wayland read may return
// raw image bytes even when looking for text.
func (tool *clipboardTool) get(ctx context.Context, preferred ...string) ([]byte, error) {
	if tool == nil {
		return nil, nil
	}
	out, err := readClipboardCommand(ctx, tool.bin, tool.list...)
	if err != nil {
		return nil, err
	}
	types := nonEmptyTrimmedLines(string(out))
	for _, want := range preferred {
		for _, mime := range types {
			if strings.EqualFold(mime, want) {
				return readClipboardCommand(ctx, tool.bin, append(tool.read, mime)...)
			}
		}
	}
	return nil, nil
}

func readSystemClipboardImage(ctx context.Context) ([]byte, error) {
	tool := desktopClipboard()
	if tool == nil {
		return nil, errors.New("image and file paste requires wl-paste on Wayland or xclip on X11")
	}
	return tool.get(ctx, "image/png", "image/jpeg", "image/webp", "image/gif")
}

func readSystemClipboardFiles(ctx context.Context) ([]string, error) {
	data, err := desktopClipboard().get(ctx, "text/uri-list")
	return parseURIList(string(data), true), err
}

func readSystemClipboardText(ctx context.Context) (string, error) {
	if tool := desktopClipboard(); tool != nil {
		data, err := tool.get(ctx, "text/plain;charset=utf-8", "text/plain; charset=utf-8", "UTF8_STRING", "text/plain", "STRING", "TEXT")
		return string(data), err
	}
	readText := func(bin string, args ...string) (string, error) {
		data, err := readClipboardCommand(ctx, bin, args...)
		return string(data), err
	}
	if runtime.GOOS == "plan9" {
		return readText("cat", "/dev/snarf")
	}
	if bin, err := exec.LookPath("xsel"); err == nil && os.Getenv("DISPLAY") != "" {
		return readText(bin, "--output", "--clipboard")
	}
	if bin, err := exec.LookPath("termux-clipboard-get"); err == nil {
		return readText(bin)
	}
	if bin, err := exec.LookPath("powershell.exe"); err == nil {
		return readText(bin, "-NoProfile", "-NonInteractive", "-Command",
			"[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false); [Console]::Write((Get-Clipboard -Raw))")
	}
	return "", errors.New("no clipboard reader available")
}
