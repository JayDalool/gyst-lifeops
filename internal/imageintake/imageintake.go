// Package imageintake takes in a user-supplied photo safely (Issue #217).
//
// The upload is read into memory only: nothing is written to disk, not even
// the multipart spill file that ParseMultipartForm would create. The real type
// is sniffed from the bytes (the client's Content-Type and file name are
// never trusted), the image is checked for decompression bombs before it is
// decoded, then decoded and re-encoded as a JPEG of at most MaxEdge pixels on
// the long edge. Re-encoding drops EXIF (including GPS), ICC data, comments
// and anything appended after the image, which also defuses polyglot files.
//
// Reusable by the barcode scanner (#210).
package imageintake

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png" // registers the PNG decoder
	"io"
	"mime"
	"mime/multipart"
	"net/http"

	xdraw "golang.org/x/image/draw"
)

const (
	// MaxUpload is the cap on the uploaded file itself.
	MaxUpload = 8 << 20
	// maxBody leaves room for the multipart framing around the file.
	maxBody = MaxUpload + 64<<10
	// MaxEdge is the long edge, in pixels, of the re-encoded JPEG.
	MaxEdge = 1024
	// MaxPixels caps the decoded size (width*height) before any full decode,
	// so a tiny file that expands to gigabytes (decompression bomb) is refused.
	MaxPixels = 40_000_000
	// jpegQuality is the re-encode quality.
	jpegQuality = 85
	// maxParts bounds how many multipart parts are inspected.
	maxParts = 8
)

// Errors are safe to show to the user; they never carry file content.
var (
	ErrNotMultipart = errors.New("Send the photo as a file upload")
	ErrNoFile       = errors.New("Choose a photo first")
	ErrTooLarge     = errors.New("That photo is too large. The limit is 8 MB")
	ErrUnsupported  = errors.New("That photo type isn't supported. Use JPEG or PNG (iPhone: Settings > Camera > Formats > Most Compatible)")
	ErrCorrupt      = errors.New("That photo couldn't be read. Try another one")
	ErrDimensions   = errors.New("That photo's dimensions are too large. Try a smaller photo")
	// ErrTooBigAfterResize: even the lowest quality of a size-capped profile is
	// over its byte cap (GYST-245).
	ErrTooBigAfterResize = errors.New("That photo is too detailed to keep. Try a simpler one")
)

// Options is one output profile. The zero value is the camera profile
// (MaxEdge, quality 85, no byte cap), so Normalize and ReadUpload keep their
// bytes exactly (GYST-245: the analyze path stays at 1024 px).
type Options struct {
	// MaxEdge is the long edge in pixels; 0 means the package MaxEdge.
	MaxEdge int
	// MaxBytes caps the encoded size; 0 means no cap. Quality steps down
	// through qualityLadder until the JPEG fits.
	MaxBytes int
}

// qualityLadder is tried in order for a profile with MaxBytes.
var qualityLadder = []int{85, 75, 65, 55, 45}

// StoredPhoto is the profile of a photo kept on a saved food (GYST-245, 19A F2):
// 800 px on the long edge and at most 250 KB.
var StoredPhoto = Options{MaxEdge: 800, MaxBytes: 250000}

// Kind is a sniffed image type.
type Kind string

const (
	KindJPEG    Kind = "jpeg"
	KindPNG     Kind = "png"
	KindHEIC    Kind = "heic" // recognised only to be refused
	KindWebP    Kind = "webp" // recognised only to be refused (decoder has unfixed advisories on Go 1.25)
	KindUnknown Kind = ""
)

// Sniff identifies the image type from the leading bytes only.
func Sniff(b []byte) Kind {
	switch {
	case len(b) >= 3 && b[0] == 0xFF && b[1] == 0xD8 && b[2] == 0xFF:
		return KindJPEG
	case len(b) >= 8 && bytes.Equal(b[:8], []byte("\x89PNG\r\n\x1a\n")):
		return KindPNG
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return KindWebP
	case len(b) >= 12 && string(b[4:8]) == "ftyp":
		switch string(b[8:12]) {
		case "heic", "heix", "heim", "heis", "hevc", "hevx", "mif1", "msf1":
			return KindHEIC
		}
	}
	return KindUnknown
}

// ReadUpload reads the single file part named field from a multipart POST,
// entirely in memory, and returns the normalised JPEG. It streams the body
// with MultipartReader so nothing is spilled to a temp file.
func ReadUpload(w http.ResponseWriter, r *http.Request, field string) ([]byte, error) {
	return ReadUploadAs(w, r, field, Options{})
}

// ReadUploadAs is ReadUpload with an output profile.
func ReadUploadAs(w http.ResponseWriter, r *http.Request, field string, o Options) ([]byte, error) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, ErrNotMultipart
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	mr := multipart.NewReader(r.Body, params["boundary"])
	for i := 0; i < maxParts; i++ {
		part, err := mr.NextPart()
		if err == io.EOF {
			return nil, ErrNoFile
		}
		if err != nil {
			return nil, readErr(err)
		}
		if part.FormName() != field || part.FileName() == "" {
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 1<<10))
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(part, MaxUpload+1))
		if err != nil {
			return nil, readErr(err)
		}
		if len(raw) > MaxUpload {
			return nil, ErrTooLarge
		}
		return NormalizeAs(raw, o)
	}
	return nil, ErrNoFile
}

func readErr(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return ErrTooLarge
	}
	return ErrCorrupt
}

// Normalize validates raw image bytes and returns a metadata-free JPEG no
// larger than MaxEdge on its long edge.
func Normalize(raw []byte) (out []byte, err error) { return NormalizeAs(raw, Options{}) }

// NormalizeAs is Normalize with an output profile.
func NormalizeAs(raw []byte, o Options) (out []byte, err error) {
	// Belt and braces: a decoder panic on hostile input becomes an ordinary
	// "unreadable" error instead of a crashed request.
	defer func() {
		if recover() != nil {
			out, err = nil, ErrCorrupt
		}
	}()
	if len(raw) == 0 {
		return nil, ErrNoFile
	}
	if len(raw) > MaxUpload {
		return nil, ErrTooLarge
	}
	kind := Sniff(raw)
	switch kind {
	case KindHEIC, KindWebP, KindUnknown:
		return nil, ErrUnsupported
	}
	// Dimensions come from the header, before any pixel buffer exists.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || string(kind) != format {
		return nil, ErrCorrupt
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 1<<16 || cfg.Height > 1<<16 ||
		int64(cfg.Width)*int64(cfg.Height) > MaxPixels {
		return nil, ErrDimensions
	}
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil || string(kind) != format {
		return nil, ErrCorrupt
	}
	orient := 1
	if kind == KindJPEG {
		orient = jpegOrientation(raw)
	}
	return encode(src, orient, o)
}

// encode flattens onto white (JPEG has no alpha), scales to MaxEdge and
// writes a fresh JPEG with no metadata.
func encode(src image.Image, orient int, o Options) ([]byte, error) {
	edge := o.MaxEdge
	if edge <= 0 {
		edge = MaxEdge
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > edge || h > edge {
		if w >= h {
			h, w = max(1, h*edge/w), edge
		} else {
			w, h = max(1, w*edge/h), edge
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
	oriented := applyOrientation(dst, orient)
	if o.MaxBytes <= 0 {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, oriented, &jpeg.Options{Quality: jpegQuality}); err != nil {
			return nil, ErrCorrupt
		}
		return out.Bytes(), nil
	}
	for _, q := range qualityLadder {
		var out bytes.Buffer
		if err := jpeg.Encode(&out, oriented, &jpeg.Options{Quality: q}); err != nil {
			return nil, ErrCorrupt
		}
		if out.Len() <= o.MaxBytes {
			return out.Bytes(), nil
		}
	}
	return nil, ErrTooBigAfterResize
}
