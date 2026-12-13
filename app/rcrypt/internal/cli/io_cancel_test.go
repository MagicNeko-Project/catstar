package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type blockingReader struct {
	unblock chan struct{}
	entered chan struct{}
}

func (b *blockingReader) Read(_ []byte) (int, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.unblock
	return 0, errors.New("unblocked")
}

type blockingWriter struct {
	unblock chan struct{}
	entered chan struct{}
}

func (b *blockingWriter) Write(_ []byte) (int, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-b.unblock
	return 0, errors.New("unblocked")
}

// partialEOFReader returns non-zero bytes paired with io.EOF on its final read.
type partialEOFReader struct {
	chunks [][]byte
	idx    int
}

func (r *partialEOFReader) Read(p []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, io.EOF
	}
	chunk := r.chunks[r.idx]
	r.idx++
	n := copy(p, chunk)
	if r.idx == len(r.chunks) {
		return n, io.EOF
	}
	return n, nil
}

type shortWriter struct {
	limit int
	buf   bytes.Buffer
}

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit {
		w.buf.Write(p[:w.limit])
		return w.limit, nil
	}
	w.buf.Write(p)
	return len(p), nil
}

func TestCancelableIONormalAndDeadlinePaths(t *testing.T) {
	t.Run("contextReader preserves partial reads and n>0 with EOF", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		src := &partialEOFReader{chunks: [][]byte{[]byte("hello "), []byte("world")}}
		r, stop := cancelableReader(ctx, src)
		defer stop()

		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		if string(got) != "hello world" {
			t.Fatalf("got %q, want %q", got, "hello world")
		}
	})

	t.Run("contextWriter preserves short writes and completes cleanly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		dst := &shortWriter{limit: 4}
		w, stop := cancelableWriter(ctx, dst)
		defer stop()

		n, err := w.Write([]byte("abcdef"))
		if err != nil || n != 4 {
			t.Fatalf("Write = (%d, %v), want (4, nil)", n, err)
		}
		if dst.buf.String() != "abcd" {
			t.Fatalf("shortWriter buf = %q, want abcd", dst.buf.String())
		}
	})

	t.Run("pollable os.Pipe cancels and clears expired deadline on cleanup", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer pr.Close()
		defer pw.Close()
		if pr.SetReadDeadline(time.Time{}) != nil {
			t.Skip("os.Pipe does not support deadlines on this platform")
		}

		ctx, cancel := context.WithCancel(context.Background())
		r, stop := cancelableReader(ctx, pr)

		errCh := make(chan error, 1)
		go func() {
			var b [16]byte
			_, rErr := r.Read(b[:])
			errCh <- rErr
		}()

		time.Sleep(30 * time.Millisecond)
		cancel()

		select {
		case rErr := <-errCh:
			if rErr == nil {
				t.Fatal("expected deadline/cancel error on blocked os.Pipe read")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pollable os.Pipe read did not unblock on cancel")
		}

		// Cleanup must clear the expired deadline so the borrowed pipe remains usable.
		stop()
		if _, err := pw.Write([]byte("ok")); err != nil {
			t.Fatalf("pipe write after cleanup: %v", err)
		}
		var buf [2]byte
		if n, err := pr.Read(buf[:]); err != nil || n != 2 || string(buf[:]) != "ok" {
			t.Fatalf("pipe poisoned after cleanup: n=%d buf=%q err=%v", n, buf[:n], err)
		}
	})

	t.Run("pre-canceled ctx fails inspect even on regular file", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "data.bin")
		if err := os.WriteFile(f, make([]byte, 64), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		h := newHarness(nil)
		if code := h.app.Run(ctx, []string{"inspect", f}); code == exitOK {
			t.Fatal("expected pre-canceled inspect to fail")
		}
		if !strings.Contains(h.stderr.String(), "context canceled") {
			t.Fatalf("expected context canceled on stderr, got: %q", h.stderr.String())
		}
	})
}

func TestCancelBlockedStdioInProcess(t *testing.T) {
	env := map[string]string{"RCRYPT_PASSWORD": "pw", "RCRYPT_SALT": "salt"}

	t.Run("blocked stdin to file cleans up temp file", func(t *testing.T) {
		dir := t.TempDir()
		outPath := filepath.Join(dir, "out.enc")
		br := &blockingReader{unblock: make(chan struct{}), entered: make(chan struct{}, 1)}
		t.Cleanup(func() { close(br.unblock) })

		h := newHarness(env)
		h.app.Stdin = br

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- h.app.Run(ctx, []string{"enc", "-o", outPath})
		}()

		select {
		case <-br.entered:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for stdin Read")
		}
		cancel()

		select {
		case code := <-done:
			if code != exitErr {
				t.Fatalf("exit = %d, want %d", code, exitErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("enc blocked on stdin did not return after ctx cancel")
		}

		if !strings.Contains(h.stderr.String(), "context canceled") {
			t.Fatalf("stderr = %q, want context canceled", h.stderr.String())
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover files after canceled stdin -> -o: %v", entries)
		}
	})

	t.Run("blocked stdout write cancels promptly", func(t *testing.T) {
		bw := &blockingWriter{unblock: make(chan struct{}), entered: make(chan struct{}, 1)}
		t.Cleanup(func() { close(bw.unblock) })

		h := newHarness(env)
		h.stdin.WriteString("hello-stdout-cancel")
		h.app.Stdout = bw

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- h.app.Run(ctx, []string{"enc"})
		}()

		select {
		case <-bw.entered:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for stdout Write")
		}
		cancel()

		select {
		case code := <-done:
			if code != exitErr {
				t.Fatalf("exit = %d, want %d", code, exitErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("enc blocked on stdout did not return after ctx cancel")
		}
		if !strings.Contains(h.stderr.String(), "context canceled") {
			t.Fatalf("stderr = %q, want context canceled", h.stderr.String())
		}
	})

	t.Run("blocked inspect on stdin cancels promptly", func(t *testing.T) {
		br := &blockingReader{unblock: make(chan struct{}), entered: make(chan struct{}, 1)}
		t.Cleanup(func() { close(br.unblock) })

		h := newHarness(nil)
		h.app.Stdin = br

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)
		go func() {
			done <- h.app.Run(ctx, []string{"inspect"})
		}()

		select {
		case <-br.entered:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("timed out waiting for inspect stdin Read")
		}
		cancel()

		select {
		case code := <-done:
			if code != exitErr {
				t.Fatalf("exit = %d, want %d", code, exitErr)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("inspect blocked on stdin did not return after ctx cancel")
		}
		if !strings.Contains(h.stderr.String(), "context canceled") {
			t.Fatalf("stderr = %q, want context canceled", h.stderr.String())
		}
	})

	t.Run("cancelable context encrypt/decrypt streaming round-trip", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		plain := bytes.Repeat([]byte("stream-data-"), 8000)
		hEnc := newHarness(env)
		hEnc.stdin.Write(plain)
		if code := hEnc.app.Run(ctx, []string{"enc"}); code != exitOK {
			t.Fatalf("enc with cancelable ctx failed: exit=%d stderr=%s", code, hEnc.stderr.String())
		}

		hDec := newHarness(env)
		hDec.stdin.Write(hEnc.stdout.Bytes())
		if code := hDec.app.Run(ctx, []string{"dec"}); code != exitOK {
			t.Fatalf("dec with cancelable ctx failed: exit=%d stderr=%s", code, hDec.stderr.String())
		}
		if !bytes.Equal(hDec.stdout.Bytes(), plain) {
			t.Fatal("round-trip payload mismatch under cancelable ctx")
		}
	})
}
