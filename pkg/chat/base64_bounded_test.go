package chat

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeBase64Bounded(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		encoded   string
		limit     int
		want      string
		wantErr   error
		malformed bool
	}{
		{"empty", "", 3, "", nil, false},
		{"exact boundary", "Zm9v", 3, "foo", nil, false},
		{"padded under limit", "Zg==", 3, "f", nil, false},
		{"pre-check rejects oversized", "Zm9vA", 3, "", ErrInlineDataTooLarge, false},
		{"post-check rejects oversized", "Zm9v", 2, "", ErrInlineDataTooLarge, false},
		{"zero limit empty ok", "", 0, "", nil, false},
		{"zero limit rejects any", "Zg==", 0, "", ErrInlineDataTooLarge, false},
		{"malformed is not oversize", "!!!", 3, "", nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data, err := DecodeBase64Bounded(tc.encoded, tc.limit)
			switch {
			case tc.wantErr != nil:
				require.ErrorIs(t, err, tc.wantErr)
			case tc.malformed:
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrInlineDataTooLarge)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.want, string(data))
			}
		})
	}
}
