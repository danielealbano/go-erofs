package erofstest

import (
	"errors"
	"io"
	"io/fs"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// SeqContent returns a buffer where output[i] == byte(i & 0xff).
func SeqContent(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i & 0xff)
	}
	return b
}

func expectedSeqByte(off int64) byte {
	return byte(off & 0xff)
}

// SeekReadAt verifies io.Seeker / io.ReaderAt on fs.File values from fsys.Open.
// Fixture: /seq-1m.bin (1 MiB), /seq-32k.bin (32 KiB), /hello.txt, /empty.bin.
var SeekReadAt TestCase = &testCase{
	tar: func() WriterToTar {
		tc := TarContext{}.WithModTime(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
		return TarAll(
			tc.File("/seq-1m.bin", SeqContent(1<<20), 0644),
			tc.File("/seq-32k.bin", SeqContent(32<<10), 0644),
			tc.File("/hello.txt", []byte("hello world!"), 0644),
			tc.File("/empty.bin", nil, 0644),
		)
	},
	verify: func(t testing.TB, fsys fs.FS) {
		t.Helper()
		CheckSeekReadAt(t, fsys)
	},
}

// CheckSeekReadAt runs the full Seek+ReadAt verification suite against the
// SeekReadAt fixture layout on fsys. Reusable from out-of-package tests.
func CheckSeekReadAt(t testing.TB, fsys fs.FS) {
	t.Helper()
	checkInterfaces(t, fsys)
	checkSeekStartCurrentEnd(t, fsys)
	checkSeekRejectsNegativeAndOverflow(t, fsys)
	checkReadAtRandomOffsets(t, fsys)
	checkReadAtAcrossBlockBoundaries(t, fsys)
	checkReadAtCursorIndependence(t, fsys)
	checkReadAtEOF(t, fsys)
	checkReadAtEmptyFile(t, fsys)
	checkReadAtConcurrent(t, fsys)
	checkHelloRoundtrip(t, fsys)
}

func asReaderAtSeeker(t testing.TB, fsys fs.FS, path string) (fs.File, io.ReaderAt, io.Seeker) {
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

func checkInterfaces(t testing.TB, fsys fs.FS) {
	t.Helper()
	for _, path := range []string{"seq-1m.bin", "seq-32k.bin", "hello.txt", "empty.bin"} {
		f, _, _ := asReaderAtSeeker(t, fsys, path)
		_ = f.Close()
	}
}

func checkSeekStartCurrentEnd(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, _, sk := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	const fileSize = int64(1 << 20)

	cases := []struct {
		name    string
		whence  int
		offset  int64
		want    int64
		readPos int64 // -1 expects EOF on subsequent Read
	}{
		{"SeekStart_zero", io.SeekStart, 0, 0, 0},
		{"SeekStart_mid", io.SeekStart, 12345, 12345, 12345},
		{"SeekEnd_minus1", io.SeekEnd, -1, fileSize - 1, fileSize - 1},
		{"SeekEnd_minus256", io.SeekEnd, -256, fileSize - 256, fileSize - 256},
		{"SeekEnd_zero", io.SeekEnd, 0, fileSize, -1},
	}

	for _, tc := range cases {
		got, err := sk.Seek(tc.offset, tc.whence)
		if err != nil {
			t.Errorf("Seek(%s, %d, %d): %v", tc.name, tc.offset, tc.whence, err)
			continue
		}
		if got != tc.want {
			t.Errorf("Seek(%s, %d, %d) = %d, want %d", tc.name, tc.offset, tc.whence, got, tc.want)
			continue
		}
		buf := make([]byte, 1)
		n, rerr := f.Read(buf)
		if tc.readPos < 0 {
			if n != 0 || !errors.Is(rerr, io.EOF) {
				t.Errorf("Read after past-EOF Seek(%s): (%d, %v), want (0, EOF)", tc.name, n, rerr)
			}
			continue
		}
		if n != 1 || (rerr != nil && !errors.Is(rerr, io.EOF)) {
			t.Errorf("Read after Seek(%s): n=%d err=%v", tc.name, n, rerr)
			continue
		}
		if got, want := buf[0], expectedSeqByte(tc.readPos); got != want {
			t.Errorf("Seek(%s) Read at %d: got %#02x, want %#02x", tc.name, tc.readPos, got, want)
		}
	}

	// Chained SeekCurrent: 100 + 50 == 150, then Read 1 byte and verify.
	if _, err := sk.Seek(100, io.SeekStart); err != nil {
		t.Fatalf("Seek start: %v", err)
	}
	if _, err := sk.Seek(50, io.SeekCurrent); err != nil {
		t.Fatalf("Seek current+50: %v", err)
	}
	pos, err := sk.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatalf("Seek tell: %v", err)
	}
	if pos != 150 {
		t.Errorf("Seek chain: got pos %d, want 150", pos)
	}
	buf := make([]byte, 1)
	n, _ := f.Read(buf)
	if n != 1 || buf[0] != expectedSeqByte(150) {
		t.Errorf("Read after Seek chain: n=%d byte=%#02x want %#02x", n, buf[0], expectedSeqByte(150))
	}
}

func checkSeekRejectsNegativeAndOverflow(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, _, sk := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	if _, err := sk.Seek(-1, io.SeekStart); err == nil {
		t.Error("Seek(-1, SeekStart) should fail; got nil error")
	}
	if _, err := sk.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := sk.Seek(-1, io.SeekCurrent); err == nil {
		t.Error("Seek(-1, SeekCurrent at 0) should fail; got nil error")
	}
	if _, err := sk.Seek(-(1 << 21), io.SeekEnd); err == nil {
		t.Error("Seek past start via SeekEnd should fail; got nil error")
	}
	// Force overflow by chaining: seek to 1<<60, then add MaxInt64.
	if _, err := sk.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := sk.Seek(1<<60, io.SeekCurrent); err != nil {
		t.Fatal(err)
	}
	if _, err := sk.Seek(math.MaxInt64, io.SeekCurrent); err == nil {
		t.Error("Seek with int64 overflow should fail; got nil error")
	}
	if _, err := sk.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := sk.Seek(math.MinInt64, io.SeekCurrent); err == nil {
		t.Error("Seek with int64 underflow should fail; got nil error")
	}
	if _, err := sk.Seek(0, 99); err == nil {
		t.Error("Seek with invalid whence should fail; got nil error")
	}
}

func checkReadAtRandomOffsets(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	const fileSize = int64(1 << 20)

	offsets := []int64{
		0, 1, 255, 256, 4095, 4096, 8191, 8192, fileSize / 2, fileSize - 1,
	}
	// 64 deterministic pseudo-random offsets via a stable LCG.
	state := int64(0xC0FFEE)
	for range 64 {
		state = state*1103515245 + 12345
		off := (state >> 16) & 0x7fffffff % fileSize
		offsets = append(offsets, off)
	}
	for _, off := range offsets {
		for _, size := range []int{1, 7, 4096, 4097, 8192} {
			if off+int64(size) > fileSize {
				continue
			}
			buf := make([]byte, size)
			n, err := ra.ReadAt(buf, off)
			if err != nil {
				t.Errorf("ReadAt(off=%d, size=%d): %v", off, size, err)
				continue
			}
			if n != size {
				t.Errorf("ReadAt(off=%d, size=%d): n=%d want %d", off, size, n, size)
				continue
			}
			for i, got := range buf {
				if want := expectedSeqByte(off + int64(i)); got != want {
					t.Errorf("ReadAt(off=%d size=%d) +%d: got %#02x want %#02x",
						off, size, i, got, want)
					break
				}
			}
		}
	}
}

func checkReadAtAcrossBlockBoundaries(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	for _, startOff := range []int64{0, 1, 4090, 4096, 4097, 8190, 8192, 8194} {
		for _, size := range []int{4096, 4097, 8192, 8193, 16384} {
			buf := make([]byte, size)
			n, err := ra.ReadAt(buf, startOff)
			if err != nil {
				t.Errorf("ReadAt(off=%d, size=%d): %v", startOff, size, err)
				continue
			}
			if n != size {
				t.Errorf("ReadAt(off=%d, size=%d): n=%d want %d", startOff, size, n, size)
				continue
			}
			for i, got := range buf {
				if want := expectedSeqByte(startOff + int64(i)); got != want {
					t.Errorf("boundary off=%d size=%d +%d: got %#02x want %#02x",
						startOff, size, i, got, want)
					break
				}
			}
		}
	}
}

func checkReadAtCursorIndependence(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, sk := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	// Seek to 1000 + Read 100 → cursor at 1100.
	if _, err := sk.Seek(1000, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	read1 := make([]byte, 100)
	if n, err := f.Read(read1); n != 100 || err != nil {
		t.Fatalf("first Read: n=%d err=%v", n, err)
	}

	// ReadAt at unrelated offset must not move the cursor.
	readAtBuf := make([]byte, 200)
	if n, err := ra.ReadAt(readAtBuf, 500_000); n != 200 || err != nil {
		t.Fatalf("ReadAt: n=%d err=%v", n, err)
	}
	for i, got := range readAtBuf {
		if want := expectedSeqByte(500_000 + int64(i)); got != want {
			t.Errorf("ReadAt content mismatch +%d: got %#02x want %#02x", i, got, want)
			break
		}
	}

	// Next Read MUST resume at 1100, not 500_200.
	read2 := make([]byte, 100)
	if n, err := f.Read(read2); n != 100 || err != nil {
		t.Fatalf("second Read: n=%d err=%v", n, err)
	}
	for i, got := range read2 {
		if want := expectedSeqByte(1100 + int64(i)); got != want {
			t.Errorf("cursor preserved? Read +%d: got %#02x want %#02x (ReadAt mutated cursor)",
				i, got, want)
			break
		}
	}

	pos, err := sk.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatal(err)
	}
	if pos != 1200 {
		t.Errorf("cursor position: got %d, want 1200", pos)
	}
}

func checkReadAtEOF(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	const fileSize = int64(1 << 20)

	buf := make([]byte, 16)
	if n, err := ra.ReadAt(buf, fileSize); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt(off=fileSize): (%d, %v), want (0, EOF)", n, err)
	}
	if n, err := ra.ReadAt(buf, fileSize+1024); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt(off=fileSize+1024): (%d, %v), want (0, EOF)", n, err)
	}
	if n, err := ra.ReadAt(buf, fileSize-8); n != 8 || !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt(off=size-8) partial: (%d, %v), want (8, EOF)", n, err)
	} else {
		for i := range 8 {
			if want := expectedSeqByte(fileSize - 8 + int64(i)); buf[i] != want {
				t.Errorf("partial at +%d: got %#02x want %#02x", i, buf[i], want)
			}
		}
	}

	var empty []byte
	if n, err := ra.ReadAt(empty, 100); n != 0 || err != nil {
		t.Errorf("ReadAt(empty buf): (%d, %v), want (0, nil)", n, err)
	}

	if n, err := ra.ReadAt(buf, -1); err == nil || n != 0 {
		t.Errorf("ReadAt(off=-1): (%d, %v), want (0, non-nil error)", n, err)
	}
}

func checkReadAtEmptyFile(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "empty.bin")
	defer func() { _ = f.Close() }()

	for _, off := range []int64{0, 1, 1024} {
		buf := make([]byte, 8)
		n, err := ra.ReadAt(buf, off)
		if n != 0 || !errors.Is(err, io.EOF) {
			t.Errorf("empty.bin ReadAt(off=%d): (%d, %v), want (0, EOF)", off, n, err)
		}
	}
}

func checkReadAtConcurrent(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "seq-1m.bin")
	defer func() { _ = f.Close() }()

	const (
		numGoroutines = 32
		readsPerG     = 100
		readSize      = 257
		fileSize      = int64(1 << 20)
	)

	var (
		wg     sync.WaitGroup
		errCnt atomic.Int32
	)
	for g := range numGoroutines {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			buf := make([]byte, readSize)
			for k := range readsPerG {
				off := (int64(gid)*1009 + int64(k)*7919) % (fileSize - readSize)
				if off < 0 {
					off = -off
				}
				n, err := ra.ReadAt(buf, off)
				if err != nil || n != readSize {
					t.Errorf("g=%d k=%d ReadAt(off=%d): n=%d err=%v", gid, k, off, n, err)
					errCnt.Add(1)
					return
				}
				for i, got := range buf {
					if want := expectedSeqByte(off + int64(i)); got != want {
						t.Errorf("g=%d k=%d off=%d +%d: got %#02x want %#02x",
							gid, k, off, i, got, want)
						errCnt.Add(1)
						return
					}
				}
			}
		}(g)
	}
	wg.Wait()
	if errCnt.Load() != 0 {
		t.Fatalf("%d concurrent ReadAt errors", errCnt.Load())
	}
}

func checkHelloRoundtrip(t testing.TB, fsys fs.FS) {
	t.Helper()
	f, ra, _ := asReaderAtSeeker(t, fsys, "hello.txt")
	defer func() { _ = f.Close() }()

	const want = "hello world!"

	buf := make([]byte, len(want))
	if n, err := ra.ReadAt(buf, 0); n != len(want) || err != nil {
		t.Fatalf("ReadAt full: n=%d err=%v", n, err)
	}
	if string(buf) != want {
		t.Errorf("ReadAt full content: %q, want %q", buf, want)
	}

	buf = make([]byte, 5)
	if n, err := ra.ReadAt(buf, 6); n != 5 || err != nil {
		t.Fatalf("ReadAt slice: n=%d err=%v", n, err)
	}
	if string(buf) != "world" {
		t.Errorf("ReadAt slice content: %q, want %q", buf, "world")
	}

	buf = make([]byte, 4)
	n, err := ra.ReadAt(buf, int64(len(want)-1))
	if !errors.Is(err, io.EOF) {
		t.Errorf("ReadAt EOF: err=%v want io.EOF", err)
	}
	if n != 1 || buf[0] != '!' {
		t.Errorf("ReadAt last byte: n=%d byte=%c", n, buf[0])
	}
}
