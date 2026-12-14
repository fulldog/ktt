// Package storage stores uploaded media under server-generated, flat keys.
package storage

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	MaxImageSize = 5 << 20
	MaxVideoSize = 50 << 20
	maxPixels    = 24_000_000
)

var (
	ErrInvalid = errors.New("invalid media file")
	keyPattern = regexp.MustCompile(`^[a-f0-9]{32}\.(jpg|png|mp4)$`)
)

type Local struct {
	Dir string
}

type File struct {
	Key      string
	Type     string
	MIMEType string
	Size     int64
}

// Save checks the bytes independently of the client-supplied name and MIME.
// Multipart clients commonly send application/octet-stream for every file.
func (l Local) Save(src io.Reader, name, declared string) (file File, err error) {
	reader := bufio.NewReader(src)
	header, err := reader.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		return File{}, ErrInvalid
	}
	file.MIMEType = http.DetectContentType(header)
	file.Type = "image"
	ext, limit := "", int64(MaxImageSize)
	switch file.MIMEType {
	case "image/jpeg":
		ext = ".jpg"
	case "image/png":
		ext = ".png"
	case "video/mp4":
		ext, limit, file.Type = ".mp4", MaxVideoSize, "video"
	default:
		return File{}, ErrInvalid
	}
	if suffix := strings.ToLower(filepath.Ext(name)); suffix != "" && suffix != ext && !(ext == ".jpg" && suffix == ".jpeg") {
		return File{}, ErrInvalid
	}
	if declared != "" {
		kind, _, parseErr := mime.ParseMediaType(declared)
		if parseErr != nil || (kind != file.MIMEType && kind != "application/octet-stream") {
			return File{}, ErrInvalid
		}
	}

	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return File{}, err
	}
	file.Key = hex.EncodeToString(id[:]) + ext
	if err := os.MkdirAll(l.Dir, 0700); err != nil {
		return File{}, err
	}
	path := filepath.Join(l.Dir, file.Key)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return File{}, err
	}
	defer func() {
		if closeErr := out.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if err != nil {
			err = errors.Join(err, os.Remove(path))
		}
	}()

	file.Size, err = io.Copy(out, io.LimitReader(reader, limit+1))
	if err != nil {
		var fsErr *os.PathError
		if !errors.As(err, &fsErr) {
			return File{}, ErrInvalid
		}
		return File{}, err
	}
	if file.Size > limit {
		return File{}, ErrInvalid
	}
	if file.Type == "image" {
		// Bound decoded dimensions before allocating a pixel buffer.
		r := io.NewSectionReader(out, 0, file.Size)
		cfg, _, err := image.DecodeConfig(r)
		if err != nil || cfg.Height < 1 || cfg.Width < 1 || cfg.Width > maxPixels/cfg.Height {
			return File{}, ErrInvalid
		}
		if _, _, err := image.Decode(io.NewSectionReader(out, 0, file.Size)); err != nil {
			return File{}, ErrInvalid
		}
	}
	return file, nil
}

func (l Local) Remove(key string) error {
	if !keyPattern.MatchString(key) {
		return ErrInvalid
	}
	return os.Remove(filepath.Join(l.Dir, key))
}

// StageDelete makes the key unreachable before committing the DB transaction.
// The caller must finalize the deletion or restore the object on rollback.
func (l Local) StageDelete(key string) (finish func(committed bool) error, err error) {
	path, _, err := l.regularFile(key)
	if err != nil {
		return nil, err
	}
	staged := path + ".deleting"
	if err := os.Rename(path, staged); err != nil {
		return nil, err
	}
	return func(committed bool) error {
		if committed {
			return os.Remove(staged)
		}
		return os.Rename(staged, path)
	}, nil
}

func (l Local) regularFile(key string) (string, os.FileInfo, error) {
	if !keyPattern.MatchString(key) {
		return "", nil, ErrInvalid
	}
	path := filepath.Join(l.Dir, key)
	info, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, ErrInvalid
	}
	return path, info, nil
}

// Serve uses ServeContent for HEAD and byte ranges, without exposing a file server.
func (l Local) Serve(w http.ResponseWriter, r *http.Request, key string) {
	path, info, err := l.regularFile(key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	current, err := f.Stat()
	if err != nil || !os.SameFile(info, current) {
		http.NotFound(w, r)
		return
	}
	// Do not depend on the host's MIME registry for media playback.
	switch filepath.Ext(key) {
	case ".jpg":
		w.Header().Set("Content-Type", "image/jpeg")
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".mp4":
		w.Header().Set("Content-Type", "video/mp4")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, key, current.ModTime(), f)
}
