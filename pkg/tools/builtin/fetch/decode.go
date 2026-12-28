//go:build !js || !wasm || !docker_agent_wasm_small

package fetch

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

// decodeBody converts a text/* body to UTF-8. Other media types are returned
// unchanged.
func decodeBody(body []byte, contentType string) string {
	mediaType := strings.ToLower(contentType)
	if !strings.HasPrefix(mediaType, "text/") {
		return string(body)
	}

	sniffed := body
	if !strings.HasPrefix(mediaType, "text/html") {
		// A <meta> tag only declares the encoding of an HTML document: hide
		// the tags that other text quotes.
		sniffed = bytes.ReplaceAll(body, []byte("<"), []byte(" "))
	}
	enc, name, certain := charset.DetermineEncoding(sniffed, contentType)
	// "replacement" would discard the whole body.
	if name == "utf-8" || name == "replacement" {
		return string(body)
	}
	// Without a BOM or a charset in the header, the encoding is a guess based
	// on the first 1024 bytes: don't let it garble a body that is valid UTF-8.
	if !certain && isUTF8(body) {
		return string(body)
	}

	decoded, err := enc.NewDecoder().Bytes(body)
	if err != nil {
		return string(body)
	}
	return strings.TrimPrefix(string(decoded), "\ufeff")
}

func isUTF8(body []byte) bool {
	if len(body) == maxBodySize {
		// The size limit may have cut the last rune.
		for i := 1; i < utf8.UTFMax; i++ {
			if tail := body[len(body)-i:]; utf8.RuneStart(tail[0]) {
				if !utf8.FullRune(tail) {
					body = body[:len(body)-i]
				}
				break
			}
		}
	}
	return utf8.Valid(body)
}
