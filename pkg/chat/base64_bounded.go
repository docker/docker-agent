package chat

import (
	"encoding/base64"
	"errors"
)

// ErrInlineDataTooLarge is returned when a base64 payload would decode to more
// than the requested byte limit.
var ErrInlineDataTooLarge = errors.New("inline data too large")

// DecodeBase64Bounded decodes a base64 string while bounding the decoded result
// to at most limit bytes. It performs a cheap pre-check on the encoded length
// and a post-check on the decoded length, so callers can distinguish a size
// violation from a malformed payload with errors.Is(err, ErrInlineDataTooLarge).
// Because base64 works in 3-byte groups, base64.DecodeString may allocate up to
// two bytes over limit before the post-check rejects the result.
func DecodeBase64Bounded(encoded string, limit int) ([]byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(limit) {
		return nil, ErrInlineDataTooLarge
	}

	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}

	if len(data) > limit {
		return nil, ErrInlineDataTooLarge
	}

	return data, nil
}
