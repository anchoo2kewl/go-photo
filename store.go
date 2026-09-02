package photo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// ErrOutsideRoot is returned when a stored path would escape the store's root
// directory. It is the error a crafted filename from the database produces,
// so it is worth logging rather than swallowing.
var ErrOutsideRoot = errors.New("photo: path outside the store root")

// Store writes processed images beneath a single root directory.
//
// It owns the filesystem side only. Which user an image belongs to, and what
// it is of, are the app's business and belong in the app's database — the
// store is handed a Namer and told where to put the bytes.
type Store struct {
	root string
	opt  Options
}

// NewStore creates a store rooted at dir, creating the directory if needed.
func NewStore(dir string, opt Options) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("photo: store needs a root directory")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("photo: create root: %w", err)
	}
	return &Store{root: dir, opt: opt}, nil
}

// Root returns the directory the store writes into.
func (s *Store) Root() string { return s.root }

// Options returns the processing options the store applies.
func (s *Store) Options() Options { return s.opt }

// Namer decides where a processed image is stored, as a slash-separated path
// relative to the store root, extension included. It is called after
// processing, so Image.SHA256 and Image.ContentType are available to it.
type Namer func(*Image) string

// ContentAddressed names a file by the digest of its stored bytes, under dir
// (which may be empty for the store root).
//
// Identical uploads collapse onto one file, which is usually what an app
// wants — and is why an app using it must count the rows pointing at a name
// before deleting the file behind it.
func ContentAddressed(dir string) Namer {
	return func(img *Image) string {
		return path.Join(dir, img.SHA256+img.Extension())
	}
}

// Dated names a file dir/yyyy/mm/kind-<nanos>-<hash8>.<ext>, which keeps a
// directory listing browsable as the count grows and sorts naturally by time.
// dir is typically the owner's id, so one account's images stay together.
func Dated(dir, kind string) Namer {
	return func(img *Image) string {
		now := time.Now().UTC()
		base := fmt.Sprintf("%s-%d-%s", kind, now.UnixNano(), short(img.SHA256))
		if kind == "" {
			base = fmt.Sprintf("%d-%s", now.UnixNano(), short(img.SHA256))
		}
		return path.Join(dir, now.Format("2006"), now.Format("01"), base+img.Extension())
	}
}

func short(hash string) string {
	if len(hash) > 8 {
		return hash[:8]
	}
	return hash
}

// Saved is an image that has been written to disk.
type Saved struct {
	*Image
	// RelPath is the stored image's path relative to the store root, in slash
	// form. It is what an app should persist.
	RelPath string
	// ThumbPath is the thumbnail's path, or empty when none was produced.
	ThumbPath string
}

// Save reads r, processes it, and writes the result under the name the Namer
// chooses. A nil Namer means ContentAddressed("").
//
// filename is a hint used only for type sniffing, and may be empty.
func (s *Store) Save(r io.Reader, filename string, namer Namer) (*Saved, error) {
	limit := s.opt.MaxBytes
	if limit <= 0 {
		limit = 1 << 62
	}
	// Read one byte past the limit, so an oversized upload is rejected rather
	// than silently truncated into a corrupt image.
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("photo: read: %w", err)
	}
	img, err := Process(raw, filename, s.opt)
	if err != nil {
		return nil, err
	}
	return s.SaveImage(img, namer)
}

// SaveImage writes an already-processed image, for an app that wants to
// inspect or reject it before it hits the disk — passing the bytes to a vision
// model, say, and storing them only if the answer was usable.
func (s *Store) SaveImage(img *Image, namer Namer) (*Saved, error) {
	if namer == nil {
		namer = ContentAddressed("")
	}
	rel := filepath.ToSlash(namer(img))
	full, err := s.Path(rel)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return nil, fmt.Errorf("photo: create dir: %w", err)
	}
	if err := writeFile(full, img.Data); err != nil {
		return nil, err
	}

	out := &Saved{Image: img, RelPath: rel}
	if len(img.Thumb) > 0 {
		out.ThumbPath = thumbPathFor(rel)
		thumbFull, err := s.Path(out.ThumbPath)
		if err != nil {
			return nil, err
		}
		if err := writeFile(thumbFull, img.Thumb); err != nil {
			// Don't leave the full image orphaned when the thumbnail fails.
			_ = os.Remove(full)
			return nil, err
		}
	}
	return out, nil
}

// thumbPathFor derives the thumbnail's path from the image's, so the two stay
// adjacent in a listing and an app needs to remember only one naming rule.
func thumbPathFor(rel string) string {
	ext := path.Ext(rel)
	return strings.TrimSuffix(rel, ext) + "-thumb.jpg"
}

// Path resolves a stored relative path to an absolute one, refusing anything
// that escapes the root.
//
// A stored name comes back out of a database, so it is not trusted input. A
// name that tries to climb out is rejected rather than quietly rewritten into
// something inside the root: silently rewriting turns a sign of tampering into
// a successful read of an unrelated file.
func (s *Store) Path(rel string) (string, error) {
	slash := filepath.ToSlash(rel)
	if strings.TrimSpace(slash) == "" {
		return "", fmt.Errorf("%w: empty path", ErrOutsideRoot)
	}
	if strings.HasPrefix(slash, "/") {
		return "", fmt.Errorf("%w: %q is absolute", ErrOutsideRoot, rel)
	}
	clean := path.Clean(slash)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q", ErrOutsideRoot, rel)
	}

	full := filepath.Join(s.root, filepath.FromSlash(clean))
	root := filepath.Clean(s.root)
	// Belt and braces: the checks above should have caught it, and this costs
	// nothing next to the syscall that follows.
	if full != root && !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("%w: %q", ErrOutsideRoot, rel)
	}
	return full, nil
}

// Open returns a reader for a stored path.
func (s *Store) Open(rel string) (*os.File, error) {
	full, err := s.Path(rel)
	if err != nil {
		return nil, err
	}
	return os.Open(full)
}

// Remove deletes stored files, ignoring empty names and missing files.
//
// It returns the first real error, having attempted every path — a failure to
// delete one image should not leave the rest behind.
func (s *Store) Remove(paths ...string) error {
	var firstErr error
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		full, err := s.Path(p)
		if err == nil {
			err = os.Remove(full)
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// RemoveWithThumb deletes a stored image together with its thumbnail.
func (s *Store) RemoveWithThumb(rel string) error {
	if strings.TrimSpace(rel) == "" {
		return nil
	}
	return s.Remove(rel, thumbPathFor(rel))
}

func writeFile(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("photo: write %s: %w", path, err)
	}
	return nil
}
