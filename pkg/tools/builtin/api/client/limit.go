package client

import "unicode/utf8"

const maxOutputSize = 30000

func limitOutput(output string) string {
	if len(output) <= maxOutputSize {
		return output
	}
	end := maxOutputSize
	for end > 0 && !utf8.RuneStart(output[end]) {
		end--
	}
	return output[:end] + "\n\n[Output truncated: exceeded 30,000 character limit]"
}
