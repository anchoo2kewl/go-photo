// Package photo is image ingest for Go web apps: sniff the real type, decode,
// downscale, re-encode, thumbnail, and write the result somewhere safe.
//
// Designed to be dropped into the same apps as [go-ai], [go-api], [go-draw],
// [go-wiki] and [go-login]. The problem it solves is the one every app with an
// upload button hits on the same afternoon: a phone camera posts 12 MB of JPEG
// with the owner's GPS coordinates in the EXIF, and the app stores it verbatim.
//
// Re-encoding rather than passing bytes through is the point. It strips EXIF
// (which carries location), it guarantees the stored bytes really are the image
// that was decoded rather than a polyglot file with a payload after the marker,
// and it leaves one predictable format to serve.
//
// [go-ai]: https://github.com/anchoo2kewl/go-ai
// [go-api]: https://github.com/anchoo2kewl/go-api
// [go-draw]: https://github.com/anchoo2kewl/go-draw
// [go-wiki]: https://github.com/anchoo2kewl/go-wiki
// [go-login]: https://github.com/anchoo2kewl/go-login
package photo

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // registered so a GIF upload decodes
	"image/jpeg"  // the encoder, and the decoder for the common case
	_ "image/png" // registered so a pasted screenshot decodes
	"net/http"
	"path/filepath"
	"strings"

	"golang.org/x/image/draw"
	// Registered so a WebP upload decodes. Browsers that compress on the
	// client before uploading reach for WebP first, so this is the common
	// path rather than an exotic one. Encoding stays JPEG — x/image has no
	// WebP encoder.
	_ "golang.org/x/image/webp"
)

// ErrUnsupportedType is returned when the bytes are not an image this package
// can decode, and Options.KeepUnsupported is not set.
var ErrUnsupportedType = errors.New("photo: unsupported image type")

// ErrTooLarge is returned when the input exceeds Options.MaxBytes.
var ErrTooLarge = errors.New("photo: image is larger than the limit")

// Defaults applied when an Options field is left at zero.
const (
	// DefaultMaxEdge keeps a photographed document readable — small print on
	// a receipt or a lab printout survives the downscale — while cutting a
	// modern phone's 4000px original to a fraction of its size.
	DefaultMaxEdge = 1600
	// DefaultQuality trades a little fidelity for a large size reduction.
	DefaultQuality = 82
	// DefaultThumbQuality is lower because a thumbnail is never inspected.
	DefaultThumbQuality = 75
)

// Options controls how an image is processed.
//
// The zero value is usable: 1600px longest edge, quality 82, no thumbnail, no
// size limit, and an unsupported file rejected.
type Options struct {
	// MaxEdge is the longest side of the stored image. Images already within
	// it are not upscaled. Zero means DefaultMaxEdge; a negative value
	// disables downscaling.
	MaxEdge int
	// ThumbEdge is the longest side of the thumbnail. Zero means no thumbnail
	// is produced.
	ThumbEdge int
	// Quality is the JPEG quality of the stored image (1-100). Zero means
	// DefaultQuality.
	Quality int
	// ThumbQuality is the JPEG quality of the thumbnail. Zero means
	// DefaultThumbQuality.
	ThumbQuality int
	// MaxBytes rejects an input larger than this. Zero means no limit.
	MaxBytes int64
	// ForceRecompress stores the re-encode even when it is larger than the
	// input, so every stored image is one this package produced.
	//
	// Set it where the guarantee matters more than the bytes: a re-encode is
	// what strips EXIF, so an app that promises uploaded photos carry no
	// location data cannot afford the fallback that keeps a phone's original
	// JPEG because it happened to be smaller.
	ForceRecompress bool
	// KeepUnsupported stores a file that could not be decoded as an image
	// byte-for-byte instead of rejecting it, so an app that accepts PDFs
	// alongside photos does not lose the document.
	//
	// It is off by default: keeping bytes nobody parsed is a decision an app
	// should make deliberately, and one that comes with serving them back
	// under a Content-Type the app chose rather than the uploader.
	KeepUnsupported bool
}

func (o Options) maxEdge() int {
	switch {
	case o.MaxEdge < 0:
		return 0 // no downscaling
	case o.MaxEdge == 0:
		return DefaultMaxEdge
	}
	return o.MaxEdge
}

func (o Options) quality() int {
	if o.Quality <= 0 || o.Quality > 100 {
		return DefaultQuality
	}
	return o.Quality
}

func (o Options) thumbQuality() int {
	if o.ThumbQuality <= 0 || o.ThumbQuality > 100 {
		return DefaultThumbQuality
	}
	return o.ThumbQuality
}

// Image is the result of processing an upload.
type Image struct {
	// Data is what should be stored.
	Data []byte
	// ContentType of Data.
	ContentType string
	// Width and Height of Data. Zero for a file that was kept undecoded.
	Width, Height int
	// OriginalBytes is the size of the input, for reporting how much the
	// upload shrank.
	OriginalBytes int64
	// SHA256 is the hex digest of Data — the stored bytes, not the input, so
	// it can be used as a content-addressed filename.
	SHA256 string
	// Thumb is the thumbnail, or nil when none was asked for or the file was
	// kept undecoded.
	Thumb []byte
	// ThumbWidth and ThumbHeight describe Thumb.
	ThumbWidth, ThumbHeight int
	// Recompressed reports whether Data is a re-encode. It is false when the
	// original bytes were kept — either because the file was not a decodable
	// image, or because re-encoding it came out larger.
	Recompressed bool
}

// Bytes is the size of the stored data.
func (i *Image) Bytes() int64 { return int64(len(i.Data)) }

// Saved reports the fraction of the original size that was saved, from 0 to 1.
// It is zero when nothing was saved.
func (i *Image) Saved() float64 {
	if i.OriginalBytes <= 0 || i.Bytes() >= i.OriginalBytes {
		return 0
	}
	return 1 - float64(i.Bytes())/float64(i.OriginalBytes)
}

// Extension is the file extension for the stored bytes, leading dot included.
func (i *Image) Extension() string { return ExtensionFor(i.ContentType) }

// Process decodes raw, downscales it to fit Options.MaxEdge, re-encodes it as
// JPEG, and optionally produces a thumbnail.
//
// filename is used only as a hint when sniffing an undecodable file's type,
// and may be empty.
//
// The original bytes are kept, rather than the re-encode, when the image did
// not need downscaling and the re-encode came out larger — which happens with
// an already-optimised image, or with noise that JPEG cannot compress. Storing
// the bigger of the two to satisfy a rule about re-encoding would be the wrong
// trade, and the dimensions reported in that case are the original's, since
// that is what is stored.
//
// An image that *was* downscaled keeps its re-encode even so: the point of the
// resize is to stop serving a 4000px original, and a format that happened to
// compress the big version better does not change that. Options.ForceRecompress
// drops the fallback entirely, for an app that needs every stored image to be
// one this package produced.
func Process(raw []byte, filename string, opt Options) (*Image, error) {
	if opt.MaxBytes > 0 && int64(len(raw)) > opt.MaxBytes {
		return nil, fmt.Errorf("%w (%d bytes, limit %d)", ErrTooLarge, len(raw), opt.MaxBytes)
	}

	out := &Image{OriginalBytes: int64(len(raw))}

	img, err := decode(raw)
	if err != nil {
		if !opt.KeepUnsupported {
			return nil, err
		}
		return keep(out, raw, filename, 0, 0), nil
	}

	b := img.Bounds()
	origW, origH := b.Dx(), b.Dy()

	full := Fit(img, opt.maxEdge())
	encoded, err := encodeJPEG(full, opt.quality())
	if err != nil {
		return nil, err
	}
	resized := full != img
	if !opt.ForceRecompress && !resized && len(encoded) >= len(raw) {
		return keep(out, raw, filename, origW, origH), nil
	}

	fb := full.Bounds()
	out.Data, out.ContentType = encoded, "image/jpeg"
	out.Width, out.Height = fb.Dx(), fb.Dy()
	out.Recompressed = true
	out.SHA256 = digest(encoded)

	if opt.ThumbEdge > 0 {
		thumb := Fit(img, opt.ThumbEdge)
		tb, err := encodeJPEG(thumb, opt.thumbQuality())
		if err != nil {
			return nil, err
		}
		tbb := thumb.Bounds()
		out.Thumb, out.ThumbWidth, out.ThumbHeight = tb, tbb.Dx(), tbb.Dy()
	}
	return out, nil
}

// keep fills in an Image that stores its input verbatim.
func keep(out *Image, raw []byte, filename string, w, h int) *Image {
	out.Data = raw
	out.ContentType = DetectContentType(raw, filename)
	out.Width, out.Height = w, h
	out.SHA256 = digest(raw)
	return out
}

func decode(raw []byte) (image.Image, error) {
	// The declared Content-Type on a multipart part is client-controlled, so
	// the magic bytes are the only evidence of what this is. Sniffing first
	// also keeps a decoder from being handed something it was never meant to
	// parse.
	if !LooksLikeImage(raw) {
		return nil, ErrUnsupportedType
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedType, err)
	}
	return img, nil
}

// Fit scales img down so its longest side is at most edge, preserving the
// aspect ratio. An image already within the limit is returned untouched —
// upscaling a small photo only wastes bytes. An edge of zero or less returns
// the image unchanged.
func Fit(img image.Image, edge int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if edge <= 0 || (w <= edge && h <= edge) {
		return img
	}

	var nw, nh int
	if w >= h {
		nw, nh = edge, int(float64(h)*float64(edge)/float64(w))
	} else {
		nh, nw = edge, int(float64(w)*float64(edge)/float64(h))
	}
	nw, nh = atLeast1(nw), atLeast1(nh)

	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	// CatmullRom is slower than bilinear but visibly sharper at the downscale
	// factors phone photos hit, and it is what keeps small print on a
	// photographed document legible. This runs once per upload.
	draw.CatmullRom.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
	return dst
}

func atLeast1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("photo: encode: %w", err)
	}
	return buf.Bytes(), nil
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// LooksLikeImage reports whether the magic bytes are one of the formats this
// package decodes.
func LooksLikeImage(b []byte) bool {
	switch {
	case len(b) < 12:
		return false
	case bytes.HasPrefix(b, []byte{0xFF, 0xD8, 0xFF}): // JPEG
		return true
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")): // PNG
		return true
	case bytes.HasPrefix(b, []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WEBP")):
		return true
	case bytes.HasPrefix(b, []byte("GIF8")): // GIF87a / GIF89a
		return true
	}
	return false
}

// DetectContentType sniffs the type of a file that was not decoded as an
// image, falling back to the filename extension for the formats net/http does
// not recognise. filename may be empty.
func DetectContentType(raw []byte, filename string) string {
	if ct := http.DetectContentType(raw); ct != "application/octet-stream" {
		return ct
	}
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".pdf":
		return "application/pdf"
	case ".heic":
		return "image/heic"
	case ".heif":
		return "image/heif"
	case ".avif":
		return "image/avif"
	}
	return "application/octet-stream"
}

// ExtensionFor maps a content type onto a file extension, leading dot
// included. An unrecognised type gets ".bin" rather than a guess.
func ExtensionFor(contentType string) string {
	switch strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0])) {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/heic":
		return ".heic"
	case "image/heif":
		return ".heif"
	case "image/avif":
		return ".avif"
	case "application/pdf":
		return ".pdf"
	}
	return ".bin"
}
