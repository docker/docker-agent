package gemini

// imageOutputMediaFileInstruction is appended to the system instruction of
// image-output chat requests (see wantsImageOutput) so generated images arrive
// with a machine-readable filename: the runtime strips these exact marker
// lines from the reply and uses the paths to name the materialized workspace
// files (pkg/runtime/generated_media_markers.go). The single-image steering
// keeps one request yielding one predictably named file; every blob the model
// actually returns is still persisted.
const imageOutputMediaFileInstruction = `When you generate images, name each one with a marker line, placed alone on its own line, in this exact format:
[media-file: relative/path.ext]
Rules:
- Emit exactly one marker line per generated image, in the same order as the images.
- If the user asked for a specific file name or path, echo it in the marker exactly as requested.
- Otherwise choose a short, meaningful, kebab-case file name.
- Generate a single image unless the user explicitly asks for multiple images or variations.
- Never emit a marker line for an image you did not generate.`

// appendImageOutputMediaFileInstruction appends the marker-protocol
// instruction to a system instruction, preserving what is already there.
func appendImageOutputMediaFileInstruction(systemInstruction *string) *string {
	if systemInstruction == nil || *systemInstruction == "" {
		return new(imageOutputMediaFileInstruction)
	}
	return new(*systemInstruction + "\n\n" + imageOutputMediaFileInstruction)
}
