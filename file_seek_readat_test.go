package erofs_test

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math"
	"sync"
	"testing"

	erofs "github.com/erofs/go-erofs"
	"github.com/erofs/go-erofs/internal/erofstest"
)

// Tests in this file exercise Seek+ReadAt against an image built by the Go
// writer (erofs.Create). The matching E2E layer that uses the C mkfs.erofs
// reference impl lives in erofs_test.go via erofstest.SeekReadAt TestCase.

func buildSeekReadAtFixture(t testing.TB) fs.FS {
	t.Helper()

	var buf testBuffer
	w := erofs.Create(&buf)

	mustWriteFile := func(name string, content []byte, mode fs.FileMode) {
		f, err := w.Create(name)
		if err != nil {
			t.Fatalf("erofs.Create(%q): %v", name, err)
		}
		if len(content) > 0 {
			if _, err := f.Write(content); err != nil {
				_ = f.Close()
				t.Fatalf("Write(%q): %v", name, err)
			}
		}
		if err := f.Chmod(mode); err != nil {
			_ = f.Close()
			t.Fatalf("Chmod(%q): %v", name, err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("file.Close(%q): %v", name, err)
		}
	}

	// Layout matches the SeekReadAt TestCase fixture in internal/erofstest.
	mustWriteFile("/seq-1m.bin", erofstest.SeqContent(1<<20), 0o644)
	mustWriteFile("/seq-32k.bin", erofstest.SeqContent(32<<10), 0o644)
	mustWriteFile("/hello.txt", []byte("hello world!"), 0o644)
	mustWriteFile("/empty.bin", nil, 0o644)

	if err := w.Close(); err != nil {
		t.Fatalf("Writer.Close: %v", err)
	}

	fsys, err := erofs.Open(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("erofs.Open: %v", err)
	}
	return fsys
}

func asReaderAtSeekerLocal(t testing.TB, fsys fs.FS, path string) (fs.File, io.ReaderAt, io.Seeker) {
	t.Helper()
	f, err := fsys.Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	ra, ok := f.(io.ReaderAt)
	if !ok {
		_ = f.Close()
		t.Fatalf("Open(%q): result %T does not implement io.ReaderAt", path, f)
	}
	sk, ok := f.(io.Seeker)
	if !ok {
		_ = f.Close()
		t.Fatalf("Open(%q): result %T does not implement io.Seeker", path, f)
	}
	return f, ra, sk
}

func TestFile_SeekReadAt_GoWriter(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	erofstest.CheckSeekReadAt(t, fsys)
}

func TestFileUnit_Seek_InvalidWhence(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, _, sk := asReaderAtSeekerLocal(t, fsys, "/hello.txt")
	defer func() { _ = f.Close() }()

	for _, whence := range []int{-1, 3, 99, 100} {
		if _, err := sk.Seek(0, whence); err == nil {
			t.Errorf("Seek(0, whence=%d) returned nil error; want non-nil", whence)
		}
	}
}

func TestFileUnit_Seek_OverflowMatrix(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, _, sk := asReaderAtSeekerLocal(t, fsys, "/seq-32k.bin")
	defer func() { _ = f.Close() }()

	cases := []struct {
		name      string
		setupBase int64
		offset    int64
		whence    int
		wantErr   bool
	}{
		{"start=0,offset=-1", 0, -1, io.SeekStart, true},
		{"start=0,offset=MaxInt64-no-overflow-from-zero", 0, math.MaxInt64, io.SeekStart, false},
		{"current=large,offset=large_positive_overflow", 1 << 60, math.MaxInt64, io.SeekCurrent, true},
		{"current=0,offset=MinInt64", 0, math.MinInt64, io.SeekCurrent, true},
		{"end_minus_size_plus_1", 0, -(32<<10 + 1), io.SeekEnd, true},
		{"end_zero_no_error", 0, 0, io.SeekEnd, false},
	}
	for _, tc := range cases {
		if _, err := sk.Seek(tc.setupBase, io.SeekStart); err != nil {
			t.Fatalf("setup Seek(%d): %v", tc.setupBase, err)
		}
		_, err := sk.Seek(tc.offset, tc.whence)
		gotErr := err != nil
		if gotErr != tc.wantErr {
			t.Errorf("%s: gotErr=%v err=%v, wantErr=%v", tc.name, gotErr, err, tc.wantErr)
		}
	}
}

func TestFileUnit_ReadAt_NegativeOffset(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, ra, _ := asReaderAtSeekerLocal(t, fsys, "/hello.txt")
	defer func() { _ = f.Close() }()

	for _, off := range []int64{-1, -100, math.MinInt64} {
		buf := make([]byte, 4)
		n, err := ra.ReadAt(buf, off)
		if err == nil {
			t.Errorf("ReadAt(off=%d) returned nil error; want non-nil", off)
		}
		if n != 0 {
			t.Errorf("ReadAt(off=%d) n=%d; want 0", off, n)
		}
	}
}

func TestFileUnit_ReadAt_EmptyBuffer(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, ra, _ := asReaderAtSeekerLocal(t, fsys, "/seq-1m.bin")
	defer func() { _ = f.Close() }()

	for _, off := range []int64{0, 100, 1 << 30} {
		var empty []byte
		n, err := ra.ReadAt(empty, off)
		if n != 0 || err != nil {
			t.Errorf("ReadAt(empty, off=%d): (%d, %v), want (0, nil)", off, n, err)
		}
	}
}

// TestFileUnit_AfterClose: Close is idempotent and post-Close ReadAt must not panic.
func TestFileUnit_AfterClose(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, ra, sk := asReaderAtSeekerLocal(t, fsys, "/hello.txt")

	if _, err := sk.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Errorf("second Close: %v (want nil)", err)
	}
	defer func() {
		if v := recover(); v != nil {
			t.Fatalf("ReadAt after Close panicked: %v", v)
		}
	}()
	buf := make([]byte, 4)
	_, _ = ra.ReadAt(buf, 0)
}

// TestFileUnit_ReadAt_MidBlockTail: single ReadAt that starts mid-block,
// spans a boundary, lands inside the next block.
func TestFileUnit_ReadAt_MidBlockTail(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	f, ra, _ := asReaderAtSeekerLocal(t, fsys, "/seq-32k.bin")
	defer func() { _ = f.Close() }()

	const start = int64(4090) // last 6 bytes of block 0
	const length = 12
	buf := make([]byte, length)
	n, err := ra.ReadAt(buf, start)
	if err != nil || n != length {
		t.Fatalf("ReadAt(off=%d, n=%d): n=%d err=%v", start, length, n, err)
	}
	for i := range length {
		want := byte((start + int64(i)) & 0xff)
		if buf[i] != want {
			t.Errorf("byte +%d: got %#02x want %#02x", i, buf[i], want)
		}
	}
}

// TestFileUnit_OpenMissingPath: Open of a missing path returns fs.ErrNotExist
// rather than panicking — regression check after the file struct layout change.
func TestFileUnit_OpenMissingPath(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	if _, err := fsys.Open("does/not/exist"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open of missing path: err=%v, want fs.ErrNotExist", err)
	}
}

func TestFileUnit_Close_RaceFreeWithFirstReadAt(t *testing.T) {
	fsys := buildSeekReadAtFixture(t)
	for trial := 0; trial < 50; trial++ {
		f, err := fsys.Open("/seq-32k.bin")
		if err != nil {
			t.Fatal(err)
		}
		ra := f.(io.ReaderAt)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			buf := make([]byte, 256)
			_, _ = ra.ReadAt(buf, 0)
		}()
		go func() {
			defer wg.Done()
			_ = f.Close()
		}()
		wg.Wait()
	}
}
