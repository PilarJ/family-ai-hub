package core

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

const (
	MaxFileBytes = 20 << 20
	maxFiles     = 200 // per record
	previewSize  = 1280
	maxDecoded   = 128 << 20 // bytes; a small file must not unpack into gigabytes
)

// File is a stored file. Its name is sealed in the database, like its content.
type File struct {
	ID          string    `json:"id"`
	ObjectID    string    `json:"object_id"`
	Role        string    `json:"role,omitempty"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	Size        int64     `json:"size"`
	Preview     bool      `json:"preview"`
	CreatedAt   time.Time `json:"created_at"`
}

type fileMeta struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
}

var errNoKey = domain.ErrUnavailable.WithMessage(i18n.T("Soubory teď nejdou uložit ani otevřít: chybí klíč k šifrování souborů. Spusťte ./hub doctor."))

func sealer(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errNoKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal binds the data to its file and part, so that rows cannot be swapped in
// the database without being noticed.
func seal(key, plain []byte, bind string) ([]byte, error) {
	g, err := sealer(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize(), g.NonceSize()+len(plain)+g.Overhead())
	_, _ = rand.Read(nonce) // never fails
	return g.Seal(nonce, nonce, plain, []byte(bind)), nil
}

func unseal(key, sealed []byte, bind string) ([]byte, error) {
	g, err := sealer(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, errors.New("core: sealed data too short")
	}
	out, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], []byte(bind))
	if err != nil {
		return nil, domain.ErrUnavailable.WithMessage(i18n.T("Soubor nejde rozšifrovat: nesouhlasí klíč, nebo je poškozený."))
	}
	return out, nil
}

// Seal encrypts a secret kept in the database, bound to the row it belongs to,
// with the key and form of stored files.
func Seal(key, plain []byte, bind string) ([]byte, error) { return seal(key, plain, bind) }

// Unseal opens what Seal made for the same row.
func Unseal(key, sealed []byte, bind string) ([]byte, error) { return unseal(key, sealed, bind) }

// mayRead is the same gate for every way to a file: the module is on and the
// caller has the operation that reads its records.
func mayRead(ctx context.Context, c *ops.Call, kind string) error {
	if !c.May(ctx, kinds[kind].Tool) {
		return domain.ErrNotFound
	}
	return nil
}

// AddFile stores a file with a record the caller locked and may change.
func AddFile(ctx context.Context, c *ops.Call, o Object, role, filename string, data []byte) (File, error) {
	var f File
	if err := mayRead(ctx, c, o.Kind); err != nil {
		return f, err
	}
	switch {
	case len(data) == 0:
		return f, domain.ErrInvalid.WithMessage(i18n.T("Soubor je prázdný."))
	case len(data) > MaxFileBytes:
		return f, domain.ErrTooLarge.WithMessage(i18n.T("Soubor může mít nejvýš 20 MB."))
	}
	var count int
	if err := c.Tx.QueryRow(ctx, `SELECT count(*) FROM files WHERE object_id=$1`, o.ID).Scan(&count); err != nil {
		return f, err
	}
	if count >= maxFiles {
		return f, domain.ErrStateConflict.WithMessage(i18n.T("K jednomu záznamu lze přiložit nejvýš 200 souborů."))
	}
	if err := c.Tx.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&f.ID); err != nil {
		return f, err
	}
	// The declared type is not trusted; what is stored is what the data look like.
	meta := fileMeta{cleanFilename(filename), http.DetectContentType(data)}
	rawMeta, err := json.Marshal(meta)
	if err != nil {
		return f, err
	}
	sealedMeta, err := seal(c.FilesKey, rawMeta, f.ID+"/meta")
	if err != nil {
		return f, err
	}
	sealed, err := seal(c.FilesKey, data, f.ID+"/data")
	if err != nil {
		return f, err
	}
	var preview []byte
	small, err := makePreview(ctx, data)
	if err != nil {
		return f, err
	}
	if small != nil {
		if preview, err = seal(c.FilesKey, small, f.ID+"/preview"); err != nil {
			return f, err
		}
	}
	sum := sha256.Sum256(sealed)
	f.ObjectID, f.Role, f.Filename, f.ContentType, f.Size, f.Preview, f.CreatedAt = o.ID, role, meta.Filename, meta.ContentType, int64(len(data)), preview != nil, c.Now
	if _, err := c.Tx.Exec(ctx, `INSERT INTO files(id,object_id,role,meta,size,sha256,data,preview,created_by,created_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, f.ID, o.ID, role, sealedMeta, f.Size, sum[:], sealed, preview, c.ID.Principal.ID, c.Now); err != nil {
		return f, err
	}
	c.TouchPart("file", f.ID, o.SpaceID, o.ID)
	return f, Event(ctx, c, o.ID, "file.added", map[string]any{"file": f.ID, "role": role})
}

// Files of a record the caller already loaded.
func Files(ctx context.Context, c *ops.Call, objectID string) ([]File, error) {
	rows, err := c.Tx.Query(ctx, `SELECT id::text, object_id::text, role, meta, size, preview IS NOT NULL, created_at
		FROM files WHERE object_id=$1 ORDER BY created_at, id`, objectID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (f File, err error) {
		var meta []byte
		if err := r.Scan(&f.ID, &f.ObjectID, &f.Role, &meta, &f.Size, &f.Preview, &f.CreatedAt); err != nil {
			return f, err
		}
		return f, f.open(c, meta)
	})
}

func (f *File) open(c *ops.Call, sealed []byte) error {
	f.CreatedAt = f.CreatedAt.UTC()
	if len(c.FilesKey) == 0 {
		f.Filename = i18n.T("soubor") // the public process lists files without being able to read them
		return nil
	}
	raw, err := unseal(c.FilesKey, sealed, f.ID+"/meta")
	if err != nil {
		return err
	}
	var m fileMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	f.Filename, f.ContentType = m.Filename, m.ContentType
	return nil
}

// OpenFile checks the right to the record at this moment and returns the file,
// or its preview without metadata. A shared device never gets the original.
func OpenFile(ctx context.Context, c *ops.Call, fileID string, preview bool) (File, []byte, error) {
	var f File
	if !ValidID(fileID) {
		return f, nil, domain.ErrNotFound
	}
	if c.ID.Principal.SharedDevice() && !preview {
		return f, nil, domain.ErrNotFound
	}
	column, part := "f.data", "/data"
	if preview {
		column, part = "f.preview", "/preview"
	}
	var meta, sealed []byte
	var kind, space string
	err := c.Tx.QueryRow(ctx, `SELECT f.id::text, f.object_id::text, f.role, f.meta, f.size, f.preview IS NOT NULL, f.created_at, `+column+`, o.kind, o.space_id::text
		FROM files f JOIN objects o ON o.id=f.object_id WHERE f.id=@file AND `+Visible("o"), Args(c, pgx.NamedArgs{"file": fileID})).
		Scan(&f.ID, &f.ObjectID, &f.Role, &meta, &f.Size, &f.Preview, &f.CreatedAt, &sealed, &kind, &space)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sealed == nil) {
		return f, nil, domain.ErrNotFound
	}
	if err != nil {
		return f, nil, err
	}
	if err := mayRead(ctx, c, kind); err != nil {
		return File{}, nil, err
	}
	if err := see(ctx, c, kind, f.ObjectID); err != nil {
		return File{}, nil, err
	}
	if err := f.open(c, meta); err != nil {
		return f, nil, err
	}
	data, err := unseal(c.FilesKey, sealed, f.ID+part)
	if err != nil {
		return f, nil, err
	}
	if preview {
		f.ContentType = "image/jpeg"
	}
	c.TouchPart("file", f.ID, space, f.ObjectID)
	return f, data, nil
}

// ErrFilesKey: the key does not belong to the stored files. It names none.
var ErrFilesKey = errors.New(i18n.T("klíč k souborům k uloženým souborům nepatří, nebo chybí: nejdou rozšifrovat (nebo jsou poškozené)"))

// CheckFiles says how many files are stored and whether the key opens them:
// name, content and preview of every one. For a restore, before it is confirmed;
// a database of a release without files has none.
func CheckFiles(ctx context.Context, db interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}, key []byte) (int, error) {
	var exists bool
	if err := db.QueryRow(ctx, `SELECT to_regclass('public.files') IS NOT NULL`).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	rows, err := db.Query(ctx, `SELECT id::text FROM files ORDER BY id`)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	// One file at a time: together they need not fit in memory.
	for _, id := range ids {
		var meta, data, preview []byte
		if err := db.QueryRow(ctx, `SELECT meta, data, preview FROM files WHERE id=$1`, id).Scan(&meta, &data, &preview); err != nil {
			return len(ids), err
		}
		for part, sealed := range map[string][]byte{"/meta": meta, "/data": data, "/preview": preview} {
			if part == "/preview" && sealed == nil {
				continue
			}
			if _, err := unseal(key, sealed, id+part); err != nil {
				return len(ids), ErrFilesKey
			}
		}
	}
	return len(ids), nil
}

// DeleteFile removes a file of a record the caller may change.
func DeleteFile(ctx context.Context, c *ops.Call, fileID string) (o Object, err error) {
	if !ValidID(fileID) {
		return o, domain.ErrNotFound
	}
	var objectID string
	err = c.Tx.QueryRow(ctx, `SELECT object_id::text FROM files WHERE id=$1`, fileID).Scan(&objectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, domain.ErrNotFound
	}
	if err != nil {
		return o, err
	}
	if o, err = LockWritable(ctx, c, "", objectID, 0); err != nil {
		return o, err
	}
	if err := mayRead(ctx, c, o.Kind); err != nil {
		return Object{}, err
	}
	if _, err := c.Tx.Exec(ctx, `DELETE FROM files WHERE id=$1`, fileID); err != nil {
		return o, err
	}
	c.TouchPart("file", fileID, o.SpaceID, o.ID)
	return o, Event(ctx, c, o.ID, "file.deleted", map[string]any{"file": fileID})
}

func cleanFilename(name string) string {
	name = path.Base(strings.ReplaceAll(strings.ToValidUTF8(name, ""), `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || strings.ContainsRune(`/<>:"|?*;`, r) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeft(strings.TrimSpace(name), ".")
	if r := []rune(name); len(r) > 100 {
		name = string(r[len(r)-100:]) // keeps the extension
	}
	if name == "" {
		return i18n.T("soubor")
	}
	return name
}

// makePreview draws the picture anew: smaller, turned the right way, and
// without the place and camera data of the original. nil = no preview. Phones
// make up to 50 megapixels, 75 MB when unpacked.
func makePreview(ctx context.Context, data []byte) ([]byte, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxDecoded/cfg.Height || decodedBytes(cfg, format, data) > maxDecoded {
		return nil, nil
	}
	select {
	case drawing <- struct{}{}:
		defer func() { <-drawing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, nil
	}
	turn := 1
	if format == "jpeg" {
		turn = orientation(data)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if turn >= 5 {
		w, h = h, w
	}
	scale := max(1, float64(max(w, h))/previewSize)
	dw, dh := max(1, int(float64(w)/scale)), max(1, int(float64(h)/scale))
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := range dh {
		for x := range dw {
			dst.SetRGBA(x, y, average(src, b, turn, w, h, scale, x, y))
		}
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil, nil
	}
	return out.Bytes(), nil
}

// drawing lets one picture at a time take the memory.
var drawing = make(chan struct{}, 1)

// decodedBytes is the memory the decoder of Go allocates for the whole
// picture, also what it holds twice while it converts colours.
func decodedBytes(cfg image.Config, format string, data []byte) int {
	pixels := cfg.Width * cfg.Height
	if format == "jpeg" {
		return jpegBytes(cfg, data)
	}
	each := 4
	switch cfg.ColorModel {
	case color.RGBA64Model, color.NRGBA64Model, color.Gray16Model:
		each = 8
	}
	// Two buffers of one row, in every pass of an interlaced PNG; that one
	// also draws each pass on its own before it puts it into the whole.
	total := each*pixels + 16*cfg.Width
	if format == "png" && len(data) > 28 && data[28] == 1 {
		total = 2*each*pixels + 48*cfg.Width
	}
	return total
}

// jpegBytes reads the frame header the way the decoder finds it. The planes
// are rounded up to whole blocks, a progressive picture keeps all coefficients
// as well, and RGB or four colours are drawn once more into the result.
func jpegBytes(cfg image.Config, data []byte) int {
	pixels := cfg.Width * cfg.Height
	unknown := 16 * pixels // not understood: the most it could be
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xff || data[i+1] == 0xff { // skipped by the decoder too
			i++
			continue
		}
		marker := data[i+1]
		if marker == 0 || marker >= 0xd0 && marker <= 0xd7 { // without a length
			i += 2
			continue
		}
		size := int(data[i+2])<<8 | int(data[i+3])
		if size < 2 || i+2+size > len(data) || marker == 0xda || marker == 0xd9 {
			break
		}
		seg := data[i+4 : i+2+size]
		i += 2 + size
		if marker != 0xc0 && marker != 0xc1 && marker != 0xc2 {
			continue
		}
		if len(seg) < 6 || seg[5] != 1 && seg[5] != 3 && seg[5] != 4 || len(seg) < 6+3*int(seg[5]) {
			break
		}
		n := int(seg[5])
		var h, v [4]int
		maxH, maxV := 1, 1
		for c := range n {
			h[c], v[c] = int(seg[7+3*c]>>4), int(seg[7+3*c]&15)
			if h[c] < 1 || h[c] > 4 || v[c] < 1 || v[c] > 4 {
				return unknown
			}
			if n == 1 {
				h[c], v[c] = 1, 1
			}
			maxH, maxV = max(maxH, h[c]), max(maxV, v[c])
		}
		mcus := ((cfg.Width + 8*maxH - 1) / (8 * maxH)) * ((cfg.Height + 8*maxV - 1) / (8 * maxV))
		full := mcus * 64 * maxH * maxV // one plane at full size
		total := full
		if n > 1 {
			chroma := full // an unusual sampling keeps every plane whole
			if h[1] == h[2] && v[1] == v[2] && h[0] == maxH && v[0] == maxV {
				switch across, down := maxH/h[1], maxV/v[1]; across<<4 | down {
				case 0x11, 0x12, 0x21, 0x22, 0x41, 0x42:
					chroma = full / (across * down)
				}
			}
			total += 2 * chroma
		}
		if n == 4 {
			total += mcus * 64 * h[3] * v[3] // black
		}
		if n == 4 || n == 3 && (cfg.ColorModel == color.RGBAModel || string([]byte{seg[6], seg[9], seg[12]}) == "RGB" || adobeRGB(data)) {
			total += 4 * pixels
		}
		if marker == 0xc2 {
			for c := range n {
				total += mcus * h[c] * v[c] * 256
			}
		}
		return total
	}
	return unknown
}

// adobeRGB finds an Adobe segment saying the colours are not YCbCr. It may
// come behind the first scan, where DecodeConfig no longer looks.
func adobeRGB(data []byte) bool {
	for {
		i := bytes.Index(data, []byte{0xff, 0xee})
		if i < 0 || i+16 > len(data) {
			return false
		}
		if string(data[i+4:i+9]) == "Adobe" && data[i+15] == 0 {
			return true
		}
		data = data[i+2:]
	}
}

// uploads lets two requests with files at a time take the memory for them.
var uploads = make(chan struct{}, 2)

// HoldUpload waits for its turn to read a request with files. The caller
// releases it once the files are stored.
func HoldUpload(ctx context.Context) (release func(), err error) {
	select {
	case uploads <- struct{}{}:
		return func() { <-uploads }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// average takes up to nine samples of the source under one target pixel.
func average(src image.Image, b image.Rectangle, turn, w, h int, scale float64, x, y int) color.RGBA {
	var r, g, bl, n uint32
	for i := range 3 {
		for j := range 3 {
			sx := min(w-1, int((float64(x)+(float64(i)+0.5)/3)*scale))
			sy := min(h-1, int((float64(y)+(float64(j)+0.5)/3)*scale))
			ox, oy := sx, sy
			switch turn {
			case 2:
				ox = w - 1 - sx
			case 3:
				ox, oy = w-1-sx, h-1-sy
			case 4:
				oy = h - 1 - sy
			case 5:
				ox, oy = sy, sx
			case 6:
				ox, oy = sy, w-1-sx
			case 7:
				ox, oy = h-1-sy, w-1-sx
			case 8:
				ox, oy = h-1-sy, sx
			}
			cr, cg, cb, ca := src.At(b.Min.X+ox, b.Min.Y+oy).RGBA()
			white := 0xffff - ca // transparent parts on white
			r, g, bl, n = r+cr+white, g+cg+white, bl+cb+white, n+1
		}
	}
	return color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), 255}
}

// orientation reads the EXIF tag 0x0112 of a JPEG; 1 when there is none.
func orientation(data []byte) int {
	for i := 2; i+4 <= len(data) && data[i] == 0xff; {
		size := int(data[i+2])<<8 | int(data[i+3])
		if size < 2 || i+2+size > len(data) || data[i+1] == 0xda {
			break
		}
		seg := data[i+4 : i+2+size]
		i += 2 + size
		if data[i-size-1] != 0xe1 || len(seg) < 14 || string(seg[:6]) != "Exif\x00\x00" {
			continue
		}
		t := seg[6:]
		u16 := func(p int) int { return int(t[p])<<8 | int(t[p+1]) }
		if t[0] == 'I' {
			u16 = func(p int) int { return int(t[p+1])<<8 | int(t[p]) }
		}
		u32 := func(p int) int { return u16(p)<<16 | u16(p+2) }
		if t[0] == 'I' {
			u32 = func(p int) int { return u16(p+2)<<16 | u16(p) }
		}
		start := u32(4)
		if start < 8 || start+2 > len(t) {
			return 1
		}
		for n, p := u16(start), start+2; n > 0 && p+12 <= len(t); n, p = n-1, p+12 {
			if u16(p) == 0x0112 {
				if v := u16(p + 8); v >= 1 && v <= 8 {
					return v
				}
				return 1
			}
		}
		return 1
	}
	return 1
}

// ServeFile sends a file as a download; only a preview, which the Hub drew
// itself, may be shown on this origin.
func ServeFile(w http.ResponseWriter, f File, data []byte, preview bool) {
	disposition := "inline"
	if !preview {
		if disposition = mime.FormatMediaType("attachment", map[string]string{"filename": f.Filename}); disposition == "" {
			disposition = "attachment"
		}
	}
	h := w.Header()
	h.Set("Content-Type", f.ContentType)
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
