package agui

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
)

// protocolVersion is the AG-UI version the server speaks.
const (
	protocolVersion = "1.0"
	protocolMajor   = 1
	protocolMinor   = 0
)

// runStartedEvent is RUN_STARTED with the producer's version declaration,
// which the SDK event cannot carry.
type runStartedEvent struct {
	*events.RunStartedEvent

	ProtocolVersion string `json:"protocolVersion"`
}

func newRunStartedEvent(threadID, runID string) *runStartedEvent {
	return &runStartedEvent{RunStartedEvent: events.NewRunStartedEvent(threadID, runID), ProtocolVersion: protocolVersion}
}

// ToJSON overrides the SDK event's, which would drop the declaration.
func (e *runStartedEvent) ToJSON() ([]byte, error) { return json.Marshal(e) }

var versionPattern = regexp.MustCompile(`^(\d+)\.(\d+)$`)

// checkProtocolVersion reads the client's version declaration. It returns a
// warning for a declaration served without being understood: a newer minor,
// or one that is not MAJOR.MINOR. Only another major line is refused.
func checkProtocolVersion(raw json.RawMessage) (string, error) {
	var body struct {
		Version json.RawMessage `json:"protocolVersion"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("protocolVersion: %w", err)
	}
	// null is how some clients write an absent optional field.
	if len(body.Version) == 0 || string(body.Version) == "null" {
		return "", nil
	}
	var version string
	if err := json.Unmarshal(body.Version, &version); err != nil {
		return "", errors.New("protocolVersion must be a string")
	}
	m := versionPattern.FindStringSubmatch(version)
	if m == nil {
		return "protocolVersion is not a MAJOR.MINOR version: the run is served as AG-UI " + protocolVersion, nil
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	switch {
	case errMajor != nil || errMinor != nil:
		return "protocolVersion cannot be interpreted: the run is served as AG-UI " + protocolVersion, nil
	case major != protocolMajor:
		return "", fmt.Errorf("protocolVersion %q is not supported: this server speaks AG-UI %s", version, protocolVersion)
	case minor > protocolMinor:
		return fmt.Sprintf("protocolVersion %q is newer than this server's: the run is served as AG-UI %s", version, protocolVersion), nil
	}
	return "", nil
}
