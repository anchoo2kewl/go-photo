package photo

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gradient makes a compressible image of a given size, so a re-encode is
// reliably smaller than the PNG original.
func gradient(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x % 256), uint8(y % 256), 128, 255})
		}
	}
	return img
}

// noisy makes a photo-like image: PNG stores it badly and JPEG stores it well,
// which is the case the re-encode exists for.
func noisy(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewSource(7))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255})
		}
	}
	return img
}

func pngBytes(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestProcessDownscalesAndReencodes(t *testing.T) {
	raw := pngBytes(t, noisy(2400, 1200))

	img, err := Process(raw, "photo.png", Options{MaxEdge: 600, ThumbEdge: 120})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if img.Width != 600 || img.Height != 300 {
		t.Errorf("dimensions = %dx%d, want 600x300", img.Width, img.Height)
	}
	if img.ContentType != "image/jpeg" {
		t.Errorf("content type = %q, want image/jpeg", img.ContentType)
	}
	if !img.Recompressed {
		t.Error("Recompressed = false, want true")
	}
	if img.Bytes() >= img.OriginalBytes {
		t.Errorf("stored %d bytes from an original of %d; expected it to shrink",
			img.Bytes(), img.OriginalBytes)
	}
	if img.Saved() <= 0 {
		t.Errorf("Saved() = %v, want a positive fraction", img.Saved())
	}
	if len(img.Thumb) == 0 || img.ThumbWidth != 120 {
		t.Errorf("thumbnail = %d bytes at %dpx, want bytes at 120px", len(img.Thumb), img.ThumbWidth)
	}
	if len(img.SHA256) != 64 {
		t.Errorf("SHA256 = %q, want 64 hex characters", img.SHA256)
	}
	// The digest must describe what is stored, not what was uploaded, or a
	// content-addressed filename would collide across different stored bytes.
	if img.SHA256 == digest(raw) {
		t.Error("SHA256 is the digest of the input, want the digest of the stored bytes")
	}
}

func TestProcessDoesNotUpscale(t *testing.T) {
	raw := pngBytes(t, gradient(200, 100))

	img, err := Process(raw, "small.png", Options{MaxEdge: 1600})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if img.Width != 200 || img.Height != 100 {
		t.Errorf("dimensions = %dx%d, want the original 200x100", img.Width, img.Height)
	}
}

// An already-optimised image, or noise, re-encodes larger. Storing the bigger
// of the two to satisfy a rule about re-encoding would be the wrong trade.
func TestProcessKeepsOriginalWhenReencodeIsLarger(t *testing.T) {
	// A small JPEG of noise: JPEG cannot compress it further, so a re-encode
	// at high quality comes out bigger than the low-quality original.
	noise := image.NewRGBA(image.Rect(0, 0, 64, 64))
	rng := rand.New(rand.NewSource(1))
	for y := range 64 {
		for x := range 64 {
			noise.Set(x, y, color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, noise, &jpeg.Options{Quality: 20}); err != nil {
		t.Fatalf("encode: %v", err)
	}
	raw := buf.Bytes()

	img, err := Process(raw, "noise.jpg", Options{MaxEdge: 1600, Quality: 95})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if img.Recompressed {
		t.Fatal("Recompressed = true, want the original bytes kept")
	}
	if !bytes.Equal(img.Data, raw) {
		t.Error("stored bytes differ from the original")
	}
	// The reported dimensions must describe what is stored.
	if img.Width != 64 || img.Height != 64 {
		t.Errorf("dimensions = %dx%d, want the original 64x64", img.Width, img.Height)
	}
}

func TestProcessRejectsNonImages(t *testing.T) {
	pdf := append([]byte("%PDF-1.7\n"), make([]byte, 64)...)

	if _, err := Process(pdf, "receipt.pdf", Options{}); !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("err = %v, want ErrUnsupportedType", err)
	}

	img, err := Process(pdf, "receipt.pdf", Options{KeepUnsupported: true})
	if err != nil {
		t.Fatalf("Process with KeepUnsupported: %v", err)
	}
	if !bytes.Equal(img.Data, pdf) {
		t.Error("stored bytes differ from the original")
	}
	if img.ContentType != "application/pdf" {
		t.Errorf("content type = %q, want application/pdf", img.ContentType)
	}
	if img.Recompressed {
		t.Error("Recompressed = true for a file that was never decoded")
	}
}

// A file whose extension says image but whose bytes do not must be refused,
// because the declared type on an upload is client-controlled.
func TestProcessRejectsMislabelledFile(t *testing.T) {
	_, err := Process([]byte("<?php system($_GET[0]); ?>       "), "avatar.jpg", Options{})
	if !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("err = %v, want ErrUnsupportedType", err)
	}
}

func TestProcessEnforcesMaxBytes(t *testing.T) {
	raw := pngBytes(t, gradient(400, 400))

	_, err := Process(raw, "big.png", Options{MaxBytes: 16})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
}

func TestStoreSaveAndOpen(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir, Options{MaxEdge: 400, ThumbEdge: 80})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	raw := pngBytes(t, gradient(1000, 500))
	saved, err := st.Save(bytes.NewReader(raw), "pool.png", Dated("7", "test_sheet"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	if !strings.HasPrefix(saved.RelPath, "7/") || !strings.HasSuffix(saved.RelPath, ".jpg") {
		t.Errorf("RelPath = %q, want 7/yyyy/mm/test_sheet-...jpg", saved.RelPath)
	}
	if saved.ThumbPath != strings.TrimSuffix(saved.RelPath, ".jpg")+"-thumb.jpg" {
		t.Errorf("ThumbPath = %q, want it beside the image", saved.ThumbPath)
	}
	for _, rel := range []string{saved.RelPath, saved.ThumbPath} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Errorf("stat %s: %v", rel, err)
		}
	}

	f, err := st.Open(saved.RelPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	f.Close()

	if err := st.RemoveWithThumb(saved.RelPath); err != nil {
		t.Fatalf("RemoveWithThumb: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(saved.ThumbPath))); !os.IsNotExist(err) {
		t.Error("thumbnail survived RemoveWithThumb")
	}
}

func TestStoreContentAddressedNaming(t *testing.T) {
	st, err := NewStore(t.TempDir(), Options{MaxEdge: 300})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	raw := pngBytes(t, gradient(800, 800))

	first, err := st.Save(bytes.NewReader(raw), "a.png", ContentAddressed("attachments"))
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	second, err := st.Save(bytes.NewReader(raw), "b.png", ContentAddressed("attachments"))
	if err != nil {
		t.Fatalf("Save again: %v", err)
	}
	// The same bytes must land on the same name, so an app can count the rows
	// referencing it before deleting the file.
	if first.RelPath != second.RelPath {
		t.Errorf("identical uploads stored as %q and %q", first.RelPath, second.RelPath)
	}
	if first.RelPath != "attachments/"+first.SHA256+".jpg" {
		t.Errorf("RelPath = %q, want it named by the digest", first.RelPath)
	}
}

// A stored name comes back out of a database, so it is not trusted input.
func TestStoreRefusesEscapingPaths(t *testing.T) {
	root := t.TempDir()
	st, err := NewStore(filepath.Join(root, "photos"), Options{})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	secret := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secret, []byte("private"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	for _, rel := range []string{"../secret.txt", "a/../../secret.txt", "/../secret.txt"} {
		if _, err := st.Open(rel); err == nil {
			t.Errorf("Open(%q) succeeded, want a refusal", rel)
		}
		if err := st.Remove(rel); err == nil {
			t.Errorf("Remove(%q) succeeded, want a refusal", rel)
		}
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("the file outside the root was removed: %v", err)
	}
}

func TestExtensionFor(t *testing.T) {
	cases := map[string]string{
		"image/jpeg":                ".jpg",
		"image/png":                 ".png",
		"image/webp":                ".webp",
		"application/pdf":           ".pdf",
		"text/plain; charset=utf-8": ".bin",
		"":                          ".bin",
	}
	for ct, want := range cases {
		if got := ExtensionFor(ct); got != want {
			t.Errorf("ExtensionFor(%q) = %q, want %q", ct, got, want)
		}
	}
}

// An app that promises stripped EXIF cannot afford the keep-the-original
// fallback, however few bytes it saves.
func TestProcessForceRecompress(t *testing.T) {
	noise := image.NewRGBA(image.Rect(0, 0, 64, 64))
	rng := rand.New(rand.NewSource(1))
	for y := range 64 {
		for x := range 64 {
			noise.Set(x, y, color.RGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, noise, &jpeg.Options{Quality: 20}); err != nil {
		t.Fatalf("encode: %v", err)
	}
	raw := buf.Bytes()

	img, err := Process(raw, "noise.jpg", Options{Quality: 95, ForceRecompress: true})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if !img.Recompressed {
		t.Fatal("Recompressed = false, want the re-encode kept")
	}
	if bytes.Equal(img.Data, raw) {
		t.Error("stored the original bytes despite ForceRecompress")
	}
	if img.Bytes() <= img.OriginalBytes {
		t.Error("expected this fixture to grow; the test no longer covers the case")
	}
}
