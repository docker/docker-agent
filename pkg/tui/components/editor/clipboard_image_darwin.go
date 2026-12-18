//go:build darwin

package editor

import "context"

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
	var items = pb.pasteboardItems;
	if (!items || items.isNil()) return "";
	var urls = [];
	for (var i = 0; i < items.count; i++) {
		var str = items.objectAtIndex(i).stringForType("public.file-url");
		if (!str || str.isNil()) continue;
		var url = $.NSURL.URLWithString(str);
		if (!url || url.isNil() || !url.isFileURL) continue;
		var file = url.filePathURL;
		if (file && !file.isNil()) urls.push(ObjC.unwrap(file.absoluteString));
	}
	return urls.join("\n");
}
`

func readSystemClipboardImage(ctx context.Context) ([]byte, error) {
	return readClipboardCommand(ctx, "osascript", "-l", "JavaScript", "-e", darwinReadClipboardImageScript)
}

func readSystemClipboardFiles(ctx context.Context) ([]string, error) {
	out, err := readClipboardCommand(ctx, "osascript", "-l", "JavaScript", "-e", darwinReadClipboardFilesScript)
	return parseURIList(string(out), true), err
}

func readSystemClipboardText(ctx context.Context) (string, error) {
	data, err := readClipboardCommand(ctx, "pbpaste")
	return string(data), err
}
