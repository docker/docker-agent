//go:build windows

package editor

import (
	"context"
)

func windowsClipboard(ctx context.Context, script string) ([]byte, error) {
	const setup = `
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)
Add-Type -AssemblyName System.Windows.Forms
`
	return readClipboardCommand(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", setup+script)
}

func readSystemClipboardImage(ctx context.Context) ([]byte, error) {
	return windowsClipboard(ctx, `
Add-Type -AssemblyName System.Drawing
$img = [System.Windows.Forms.Clipboard]::GetImage()
if ($null -ne $img) {
	$ms = New-Object System.IO.MemoryStream
	try {
		$img.Save($ms, [System.Drawing.Imaging.ImageFormat]::Png)
		$ms.WriteTo([Console]::OpenStandardOutput())
	} finally {
		$ms.Dispose()
		$img.Dispose()
	}
}`)
}

func readSystemClipboardFiles(ctx context.Context) ([]string, error) {
	data, err := windowsClipboard(ctx, "[System.Windows.Forms.Clipboard]::GetFileDropList()")
	return nonEmptyTrimmedLines(string(data)), err
}

func readSystemClipboardText(ctx context.Context) (string, error) {
	data, err := windowsClipboard(ctx, "[Console]::Write([System.Windows.Forms.Clipboard]::GetText())")
	return string(data), err
}
