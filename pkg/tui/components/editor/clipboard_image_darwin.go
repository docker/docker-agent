//go:build darwin

package editor

import (
	"context"
)

const darwinReadClipboardImageScript = `
ObjC.import("AppKit");
function run() {
	var pb = $.NSPasteboard.generalPasteboard;
	var out = $.NSFileHandle.fileHandleWithStandardOutput;
	var types = ["public.png", "public.jpeg", "org.webmproject.webp", "com.compuserve.gif"];
	for (var i = 0; i < types.length; i++) {
		var data = pb.dataForType(types[i]);
		if (data && !data.isNil()) {
			out.writeData(data);
			return;
		}
	}
	var tiff = pb.dataForType("public.tiff");
	if (tiff && !tiff.isNil()) {
		var rep = $.NSBitmapImageRep.imageRepWithData(tiff);
		if (rep && !rep.isNil()) {
			var png = rep.representationUsingTypeProperties($.NSBitmapImageFileTypePNG, $({}));
			if (png && !png.isNil()) out.writeData(png);
		}
	}
}
`

const darwinReadClipboardFilesScript = `
ObjC.import("AppKit");
function run() {
	var pb = $.NSPasteboard.generalPasteboard;
	if (!pb || pb.isNil()) return "";
	var items = pb.pasteboardItems;
	if (!items || items.isNil()) return "";
	var count = items.count;
	var paths = [];
	for (var i = 0; i < count; i++) {
		var item = items.objectAtIndex(i);
		if (!item || item.isNil()) continue;
		var str = item.stringForType("public.file-url");
		if (!str || str.isNil()) continue;
		var url = $.NSURL.URLWithString(str);
		if (!url || url.isNil()) continue;
		var fileUrl = url.filePathURL;
		if (!fileUrl || fileUrl.isNil()) fileUrl = url;
		var p = fileUrl.path;
		if (p && !p.isNil()) paths.push(ObjC.unwrap(p));
	}
	return paths.join("\n");
}
`

func readSystemClipboardImage(ctx context.Context) ([]byte, error) {
	return readClipboardCommand(ctx, "osascript", "-l", "JavaScript", "-e", darwinReadClipboardImageScript)
}

func readSystemClipboardFiles(ctx context.Context) ([]string, error) {
	out, err := readClipboardCommand(ctx, "osascript", "-l", "JavaScript", "-e", darwinReadClipboardFilesScript)
	return nonEmptyTrimmedLines(string(out)), err
}

func readSystemClipboardText(ctx context.Context) (string, error) {
	data, err := readClipboardCommand(ctx, "pbpaste")
	return string(data), err
}
