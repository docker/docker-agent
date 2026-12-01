//go:build !js || !wasm || !docker_agent_wasm_small

package chat

import (
	"bytes"
	"fmt"
	"image"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDecodeImageErrorsAreNotDimensionErrors(t *testing.T) {
	t.Parallel()

	_, err := ResizeImage(nil, "image/png")
	require.ErrorIs(t, err, image.ErrFormat)
	require.NotErrorIs(t, err, ErrImageDimensions)

	_, err = decodeImagePixels(bytes.NewReader(nil), image.Config{Width: 1, Height: 1})
	require.ErrorIs(t, err, image.ErrFormat)
	require.NotErrorIs(t, err, ErrImageDimensions)
}

func TestDecodeImagePixelsDimensions(t *testing.T) {
	t.Parallel()

	// Only the config varies. The pixel decoder always has an ordinary tiny PNG.
	data := createTestPNG(t, 2, 1)
	for _, tc := range []struct {
		name          string
		width, height int
		reject        bool
	}{
		{"at width limit", 20_000, 1, false},
		{"at height limit", 1, 20_000, false},
		{"over width limit", 20_001, 1, true},
		{"over height limit", 1, 20_001, true},
		{"at area limit", 4_000, 4_000, false},
		{"over area limit", 13_267, 1_206, true}, // 16_000_002 pixels
		{"zero width", 0, 1, true},
		{"zero height", 1, 0, true},
		{"negative width", -1, 1, true},
		{"negative height", 1, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := bytes.NewReader(data)
			img, err := decodeImagePixels(r, image.Config{Width: tc.width, Height: tc.height})
			if tc.reject {
				require.ErrorIs(t, err, ErrImageDimensions)
				require.ErrorContains(t, err, fmt.Sprintf("image dimensions too large: %dx%d", tc.width, tc.height))
				require.Nil(t, img)
				require.Equal(t, len(data), r.Len(), "rejected dimensions must not start a pixel decode")
				return
			}
			require.NoError(t, err)
			require.Equal(t, image.Rect(0, 0, 2, 1), img.Bounds())
		})
	}
}
