package messages

// Input messages control editor input and attachments.
type (
	// AttachFileMsg attaches a file directly or opens file picker if empty/directory.
	AttachFileMsg struct{ FilePath string }

	// InsertFileRefMsg inserts @filepath reference into editor.
	InsertFileRefMsg struct{ FilePath string }

	// StartShellMsg starts an interactive shell.
	StartShellMsg struct{}

	// OpenURLMsg opens a URL in the browser.
	OpenURLMsg struct{ URL string }
)
