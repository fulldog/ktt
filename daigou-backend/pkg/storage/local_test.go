package storage

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func jpegBytes(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func get(l Local, key string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	l.Serve(rec, httptest.NewRequest("GET", "/", nil), key)
	return rec
}

func TestSaveStageAndRestore(t *testing.T) {
	l := Local{Dir: filepath.Join(t.TempDir(), "media")}
	data := jpegBytes(t)
	file, err := l.Save(bytes.NewReader(data), "../../photo.JPEG", "image/jpeg")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(file.Key, ".jpg") || file.Type != "image" || file.Size != int64(len(data)) {
		t.Fatalf("metadata: %+v", file)
	}
	other, err := l.Save(bytes.NewReader(data), "photo.jpg", "")
	if err != nil || file.Key == other.Key {
		t.Fatalf("expected independent random keys: %+v, %v", other, err)
	}
	for _, commit := range []bool{false, true} {
		finish, err := l.StageDelete(file.Key)
		if err != nil {
			t.Fatal(err)
		}
		if get(l, file.Key).Code != 404 || get(l, file.Key+".deleting").Code != 404 {
			t.Fatal("staged file was accessible")
		}
		if err := finish(commit); err != nil {
			t.Fatal(err)
		}
		res := get(l, file.Key)
		if !commit && (res.Code != 200 || !bytes.Equal(res.Body.Bytes(), data)) {
			t.Fatal("rollback did not restore image")
		}
		if commit && res.Code != 404 {
			t.Fatal("deleted image still accessible")
		}
	}
}

func TestSaveRejectsInvalidFiles(t *testing.T) {
	l := Local{Dir: t.TempDir()}
	jpg := jpegBytes(t)
	for _, tc := range []struct {
		name, filename, mime string
		body                 io.Reader
	}{
		{"empty", "empty.jpg", "", strings.NewReader("")},
		{"plain text", "fake.mp4", "video/mp4", strings.NewReader("not a video")},
		{"wrong suffix", "fake.png", "", bytes.NewReader(jpg)},
		{"wrong MIME", "pic.jpg", "text/html", bytes.NewReader(jpg)},
		{"truncated image", "pic.jpg", "", bytes.NewReader(jpg[:len(jpg)-10])},
		{"too large", "pic.jpg", "", io.MultiReader(bytes.NewReader(jpg), bytes.NewReader(make([]byte, MaxImageSize)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := l.Save(tc.body, tc.filename, tc.mime); !errors.Is(err, ErrInvalid) {
				t.Fatalf("expected invalid file, got %v", err)
			}
			if entries, err := os.ReadDir(l.Dir); err != nil || len(entries) != 0 {
				t.Fatalf("invalid file left on disk: %v, %v", entries, err)
			}
		})
	}
}

func TestServeOnlyRegularMediaKeys(t *testing.T) {
	base := t.TempDir()
	l := Local{Dir: filepath.Join(base, "media")}
	dirKey := strings.Repeat("a", 32) + ".jpg"
	if err := os.MkdirAll(filepath.Join(l.Dir, dirKey), 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "private.txt")
	if err := os.WriteFile(outside, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", ".", "..", "../private.txt", `..\private.txt`, outside, dirKey, dirKey + ":stream"} {
		if res := get(l, key); res.Code != 404 || strings.Contains(res.Body.String(), "private") {
			t.Fatalf("unexpected response for %q: %v", key, res)
		}
	}
	t.Run("symlink", func(t *testing.T) {
		key := strings.Repeat("b", 32) + ".png"
		if err := os.Symlink(outside, filepath.Join(l.Dir, key)); err != nil {
			t.Skipf("symlink not supported: %v", err)
		}
		if get(l, key).Code != 404 {
			t.Fatal("served symlink")
		}
	})
}
