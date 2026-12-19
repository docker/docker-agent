//go:build !js || !wasm || !docker_agent_wasm_small

package chat

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"

	"golang.org/x/image/draw"
	// Register WebP decoder for image.Decode.
	_ "golang.org/x/image/webp"
)

const (
	// Bound both the longest axis and the pixel buffer before decoding.
	maxDecodedDimension = 20_000
	maxDecodedPixels    = 16_000_000
	// jpegQuality is the default JPEG encoding quality.
	jpegQuality = 80
)

// ErrImageDimensions means the declared input dimensions were rejected before
// pixel decoding. Callers must not fall back to using the original image.
var ErrImageDimensions = errors.New("image dimensions too large")

// ResizeImage takes raw image bytes and ensures they fit within provider limits
// (max 2000×2000 pixels, max 4.5 MB). If the image already fits, it is returned
// unchanged. Otherwise it is scaled down (preserving aspect ratio) and re-encoded.
//
// The function tries to produce the smallest output by comparing PNG and JPEG
// encoding, and progressively reducing JPEG quality and dimensions if needed.
func ResizeImage(data []byte, mimeType string) (*ImageResizeResult, error) {
	// Check the declared dimensions before decoding: the decoder allocates the
	// full pixel buffer up front, so an oversized header must be rejected while
	// only the header has been parsed.
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	img, err := decodeImagePixels(bytes.NewReader(data), cfg)
	if err != nil {
		return nil, err
	}

	bounds := img.Bounds()
	origW, origH := bounds.Dx(), bounds.Dy()

	// If the image already fits within all limits, return unchanged.
	if origW <= MaxImageDimension && origH <= MaxImageDimension && len(data) <= MaxImageBytes {
		return &ImageResizeResult{
			Data:           data,
			MimeType:       mimeType,
			OriginalWidth:  origW,
			OriginalHeight: origH,
			Width:          origW,
			Height:         origH,
			Resized:        false,
		}, nil
	}

	// Scale down to fit within MaxImageDimension, preserving aspect ratio.
	newW, newH := fitDimensions(origW, origH, MaxImageDimension, MaxImageDimension)
	resized := scaleImage(img, newW, newH)

	// Try both PNG and JPEG at default quality, pick the smaller one.
	best, bestMime, err := pickSmallestEncoding(resized)
	if err != nil {
		return nil, fmt.Errorf("picking smallest encoding: %w", err)
	}

	// If still over the byte limit, try JPEG with decreasing quality.
	if len(best) > MaxImageBytes {
		for _, q := range []int{70, 55, 40} {
			encoded, err := encodeJPEG(resized, q)
			if err != nil {
				slog.Debug("JPEG encoding failed", "quality", q, "error", err)
				continue
			}

			if len(encoded) < len(best) {
				best = encoded
				bestMime = "image/jpeg"
			}
			if len(best) <= MaxImageBytes {
				break
			}
		}
	}

	// If still over, progressively reduce dimensions.
	if len(best) > MaxImageBytes {
		for _, scale := range []float64{0.75, 0.50, 0.35, 0.25} {
			scaledW := int(float64(newW) * scale)
			scaledH := int(float64(newH) * scale)
			if scaledW < 1 {
				scaledW = 1
			}
			if scaledH < 1 {
				scaledH = 1
			}
			smaller := scaleImage(img, scaledW, scaledH)
			for _, q := range []int{80, 55, 40} {
				encoded, err := encodeJPEG(smaller, q)
				if err != nil {
					slog.Debug("JPEG encoding failed", "quality", q, "scale", scale, "error", err)
					continue
				}

				if len(encoded) < len(best) {
					best = encoded
					bestMime = "image/jpeg"
					newW, newH = scaledW, scaledH
				}
				if len(best) <= MaxImageBytes {
					break
				}
			}
			if len(best) <= MaxImageBytes {
				break
			}
		}
	}

	if len(best) > MaxImageBytes {
		return nil, fmt.Errorf("image exceeds size limit after all resize attempts: %d bytes (limit %d)", len(best), MaxImageBytes)
	}

	return &ImageResizeResult{
		Data:           best,
		MimeType:       bestMime,
		OriginalWidth:  origW,
		OriginalHeight: origH,
		Width:          newW,
		Height:         newH,
		Resized:        true,
	}, nil
}

// ValidateImageDimensions checks an image header against the pixel decoder's limits.
func ValidateImageDimensions(cfg image.Config) error {
	w, h := cfg.Width, cfg.Height
	if w <= 0 || h <= 0 || w > maxDecodedDimension || h > maxDecodedDimension || w > maxDecodedPixels/h {
		return fmt.Errorf("%w: %dx%d (1..%d per axis, max %d pixels)", ErrImageDimensions, w, h, maxDecodedDimension, maxDecodedPixels)
	}
	return nil
}

func decodeImagePixels(r io.Reader, cfg image.Config) (image.Image, error) {
	if err := ValidateImageDimensions(cfg); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(r)
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	return img, nil
}

// fitDimensions returns new dimensions that fit within maxW×maxH while
// preserving the aspect ratio of w×h.
func fitDimensions(w, h, maxW, maxH int) (int, int) {
	if w <= maxW && h <= maxH {
		return w, h
	}
	ratioW := float64(maxW) / float64(w)
	ratioH := float64(maxH) / float64(h)
	ratio := ratioW
	if ratioH < ratioW {
		ratio = ratioH
	}
	newW := int(float64(w) * ratio)
	newH := int(float64(h) * ratio)
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}
	return newW, newH
}

// scaleImage resizes img to the given dimensions using CatmullRom (bicubic) interpolation.
func scaleImage(img image.Image, w, h int) image.Image {
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Over, nil)
	return dst
}

// pickSmallestEncoding encodes the image as both PNG and JPEG and returns whichever is smaller.
func pickSmallestEncoding(img image.Image) ([]byte, string, error) {
	pngData, errPNG := encodePNG(img)
	jpegData, errJPEG := encodeJPEG(img, jpegQuality)
	if errPNG != nil && errJPEG != nil {
		return nil, "", errors.Join(errPNG, errJPEG)
	}
	if errPNG != nil {
		return jpegData, "image/jpeg", nil
	}
	if errJPEG != nil {
		return pngData, "image/png", nil
	}

	if len(pngData) <= len(jpegData) {
		return pngData, "image/png", nil
	}
	return jpegData, "image/jpeg", nil
}

func encodePNG(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		// Fallback: should not happen for RGBA images.
		return nil, err
	}
	return buf.Bytes(), nil
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
