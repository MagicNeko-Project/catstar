package cli

import (
	"context"
	"io"
	"os"
	"sync"
	"time"
)

// openFileWithContext runs a potentially blocking open (e.g. a FIFO without a peer)
// so context cancellation returns promptly instead of wedging in openat(2).
// If the open completes after cancellation, the returned file is closed automatically.
func openFileWithContext(ctx context.Context, openFn func() (*os.File, error)) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ctx.Done() == nil {
		return openFn()
	}

	type result struct {
		f   *os.File
		err error
	}
	ch := make(chan result)
	go func() {
		f, err := openFn()
		select {
		case ch <- result{f: f, err: err}:
		case <-ctx.Done():
			if f != nil {
				_ = f.Close()
			}
		}
	}()

	select {
	case res := <-ch:
		if ctx.Err() != nil {
			if res.f != nil {
				_ = res.f.Close()
			}
			return nil, ctx.Err()
		}
		return res.f, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type errReader struct{ err error }

func (e errReader) Read(_ []byte) (int, error) { return 0, e.err }

type errWriter struct{ err error }

func (e errWriter) Write(_ []byte) (int, error) { return 0, e.err }

// cancelableReader returns a reader that unblocks on ctx cancellation along with
// a cleanup function that must be called after reads stop.
// Regular files and non-cancelable contexts incur zero extra overhead; pollable
// *os.File descriptors use SetReadDeadline; non-pollable descriptors (such as
// inherited stdin pipes) fall back to a dedicated worker goroutine.
func cancelableReader(ctx context.Context, r io.Reader) (io.Reader, func()) {
	if err := ctx.Err(); err != nil {
		return errReader{err: err}, func() {}
	}
	if ctx.Done() == nil {
		return r, func() {}
	}
	if f, ok := r.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			return f, func() {}
		}
		if f.SetReadDeadline(time.Time{}) == nil {
			done := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				defer close(done)
				_ = f.SetReadDeadline(time.Now())
			})
			var once sync.Once
			return f, func() {
				once.Do(func() {
					if !stop() {
						<-done
						_ = f.SetReadDeadline(time.Time{})
					}
				})
			}
		}
	}

	cr := &contextReader{
		ctx:   ctx,
		reqCh: make(chan int),
		resCh: make(chan readResult),
		done:  make(chan struct{}),
	}
	go func() {
		defer close(cr.done)
		var buf []byte
		for size := range cr.reqCh {
			if len(buf) < size {
				buf = make([]byte, size)
			}
			n, err := r.Read(buf[:size])
			select {
			case cr.resCh <- readResult{data: buf[:n], err: err}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return cr, cr.close
}

type readResult struct {
	data []byte
	err  error
}

type contextReader struct {
	ctx       context.Context
	reqCh     chan int
	resCh     chan readResult
	done      chan struct{}
	closeOnce sync.Once
}

func (cr *contextReader) Read(p []byte) (int, error) {
	if err := cr.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	select {
	case cr.reqCh <- len(p):
	case <-cr.ctx.Done():
		return 0, cr.ctx.Err()
	}
	select {
	case res := <-cr.resCh:
		if err := cr.ctx.Err(); err != nil {
			return 0, err
		}
		return copy(p, res.data), res.err
	case <-cr.ctx.Done():
		return 0, cr.ctx.Err()
	}
}

func (cr *contextReader) close() {
	cr.closeOnce.Do(func() {
		close(cr.reqCh)
		select {
		case <-cr.done:
		case <-cr.ctx.Done():
		}
	})
}

// cancelableWriter returns a writer that unblocks on ctx cancellation along with
// a cleanup function that must be called after writes stop.
// Regular files and non-cancelable contexts incur zero extra overhead; pollable
// *os.File descriptors use SetWriteDeadline; non-pollable descriptors (such as
// inherited stdout pipes) fall back to a dedicated worker goroutine.
func cancelableWriter(ctx context.Context, w io.Writer) (io.Writer, func()) {
	if err := ctx.Err(); err != nil {
		return errWriter{err: err}, func() {}
	}
	if ctx.Done() == nil {
		return w, func() {}
	}
	if f, ok := w.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Mode().IsRegular() {
			return f, func() {}
		}
		if f.SetWriteDeadline(time.Time{}) == nil {
			done := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				defer close(done)
				_ = f.SetWriteDeadline(time.Now())
			})
			var once sync.Once
			return f, func() {
				once.Do(func() {
					if !stop() {
						<-done
						_ = f.SetWriteDeadline(time.Time{})
					}
				})
			}
		}
	}

	cw := &contextWriter{
		ctx:   ctx,
		reqCh: make(chan []byte),
		resCh: make(chan writeResult),
		done:  make(chan struct{}),
	}
	go func() {
		defer close(cw.done)
		for data := range cw.reqCh {
			n, err := w.Write(data)
			select {
			case cw.resCh <- writeResult{n: n, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return cw, cw.close
}

type writeResult struct {
	n   int
	err error
}

type contextWriter struct {
	ctx       context.Context
	buf       []byte
	reqCh     chan []byte
	resCh     chan writeResult
	done      chan struct{}
	closeOnce sync.Once
}

func (cw *contextWriter) Write(p []byte) (int, error) {
	if err := cw.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if len(cw.buf) < len(p) {
		cw.buf = make([]byte, len(p))
	}
	nCopy := copy(cw.buf, p)
	select {
	case cw.reqCh <- cw.buf[:nCopy]:
	case <-cw.ctx.Done():
		return 0, cw.ctx.Err()
	}
	select {
	case res := <-cw.resCh:
		if err := cw.ctx.Err(); err != nil {
			return res.n, err
		}
		return res.n, res.err
	case <-cw.ctx.Done():
		return 0, cw.ctx.Err()
	}
}

func (cw *contextWriter) close() {
	cw.closeOnce.Do(func() {
		close(cw.reqCh)
		select {
		case <-cw.done:
		case <-cw.ctx.Done():
		}
	})
}
