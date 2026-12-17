package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/MagicNeko-Project/segproxy/internal/format"
)

func TestParseHelpers(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"1024", 1024},
		{"256MiB", 256 << 20},
		{"1.5GiB", int64(1.5 * 1024 * 1024 * 1024)},
		{"512M", 512 << 20},
		{"13.5GiB", int64(13.5 * 1024 * 1024 * 1024)},
	}
	for _, tc := range cases {
		got, err := parseByteSize(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("parseByteSize(%q) = (%d, %v), want %d", tc.in, got, err, tc.want)
		}
	}

	cnt, pct, err := parseSampleSpec("25")
	if err != nil || cnt != 25 || pct != 0 {
		t.Fatalf("parseSampleSpec(25) = (%d, %v, %v)", cnt, pct, err)
	}
	if _, _, err := parseSampleSpec("NaN%"); err == nil {
		t.Fatal("expected NaN% to be rejected")
	}
	if _, err := parseByteSize("InfGiB"); err == nil {
		t.Fatal("expected InfGiB to be rejected")
	}
}

func TestParseSinceReadsBareIntegersAsUnixSeconds(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"0", 0},
		{"1700000000", 1700000000},
	} {
		got, err := parseSince(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("parseSince(%q) = (%d, %v), want %d", tc.raw, got, err, tc.want)
		}
	}
}

// faultWebDAVServer is an in-process WebDAV server supporting MKCOL, PUT, GET(+Range), DELETE, and PROPFIND Depth:1,
// plus latency injection and mid-PUT blocking/counting hooks.
type faultWebDAVServer struct {
	mu      sync.Mutex
	dirs    map[string]bool
	files   map[string][]byte
	modTime map[string]time.Time

	latencyNs     atomic.Int64
	blockSegPut   atomic.Bool
	segPutStarted chan struct{}
	segPutRelease chan struct{}
	putHookOnce   sync.Once
	srv           *httptest.Server
}

func newFaultWebDAVServer() *faultWebDAVServer {
	f := &faultWebDAVServer{
		dirs:          map[string]bool{"/": true},
		files:         make(map[string][]byte),
		modTime:       make(map[string]time.Time),
		segPutStarted: make(chan struct{}),
		segPutRelease: make(chan struct{}),
	}
	f.srv = httptest.NewServer(f)
	return f
}

func (f *faultWebDAVServer) URL() string { return f.srv.URL }
func (f *faultWebDAVServer) Close()      { f.srv.Close() }

func (f *faultWebDAVServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if lat := time.Duration(f.latencyNs.Load()); lat > 0 {
		time.Sleep(lat)
	}
	clean := path.Clean("/" + strings.TrimLeft(r.URL.Path, "/"))

	switch r.Method {
	case "MKCOL":
		f.mu.Lock()
		exists := f.dirs[clean]
		f.dirs[clean] = true
		f.mu.Unlock()
		if exists {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusCreated)

	case http.MethodPut:
		if r.ContentLength < 0 || len(r.TransferEncoding) > 0 {
			http.Error(w, "Content-Length required", http.StatusBadRequest)
			return
		}
		if f.blockSegPut.Load() && strings.HasPrefix(clean, "/segments/") {
			f.putHookOnce.Do(func() { close(f.segPutStarted) })
			select {
			case <-f.segPutRelease:
			case <-r.Context().Done():
				return
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.mu.Lock()
		f.files[clean] = body
		f.modTime[clean] = time.Now().UTC()
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)

	case http.MethodGet:
		f.mu.Lock()
		data, ok := f.files[clean]
		mt := f.modTime[clean]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", mt, bytes.NewReader(data))

	case http.MethodDelete:
		f.mu.Lock()
		_, ok := f.files[clean]
		delete(f.files, clean)
		delete(f.modTime, clean)
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case "PROPFIND":
		prefix := clean
		if prefix != "/" {
			prefix += "/"
		}
		f.mu.Lock()
		dirExists := f.dirs[clean]
		type item struct {
			name string
			size int
			mt   time.Time
		}
		var items []item
		for k, v := range f.files {
			if after, ok := strings.CutPrefix(k, prefix); ok {
				rest := after
				if rest != "" && !strings.Contains(rest, "/") {
					items = append(items, item{name: rest, size: len(v), mt: f.modTime[k]})
				}
			}
		}
		f.mu.Unlock()
		if !dirExists {
			http.NotFound(w, r)
			return
		}
		sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })

		var buf bytes.Buffer
		buf.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
		fmt.Fprintf(&buf, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
			escapeDAVHref(prefix))
		for _, it := range items {
			fmt.Fprintf(&buf, `<D:response><D:href>%s</D:href><D:propstat><D:prop><D:getcontentlength>%d</D:getcontentlength><D:getlastmodified>%s</D:getlastmodified><D:resourcetype/></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
				escapeDAVHref(prefix+it.name), it.size, it.mt.Format(http.TimeFormat))
		}
		buf.WriteString(`</D:multistatus>`)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write(buf.Bytes())

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func escapeDAVHref(p string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte((&url.URL{Path: p}).EscapedPath()))
	return b.String()
}

func buildSegproxyBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "segproxy")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build segproxy failed: %v\n%s", err, out)
	}
	return binPath
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type segproxyProc struct {
	cmd       *exec.Cmd
	listen    string
	adminSock string
	dataDir   string
	mu        sync.Mutex
	waitErr   error
	done      chan struct{}
}

func startSegproxy(t *testing.T, binPath, dataDir, dataRemote, keyFile string, extraArgs ...string) *segproxyProc {
	t.Helper()
	listen := freeTCPAddr(t)
	adminSock := filepath.Join(dataDir, "admin.sock")

	args := []string{
		"serve",
		"--listen", listen,
		"--admin-sock", adminSock,
		"--data-dir", dataDir,
		"--data-remote", dataRemote,
	}
	if keyFile != "" {
		args = append(args, "--catalog-backup-key-file", keyFile)
	}
	args = append(args, extraArgs...)

	var logBuf safeBuffer
	cmd := exec.Command(binPath, args...)
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start segproxy failed: %v", err)
	}

	p := &segproxyProc{
		cmd:       cmd,
		listen:    listen,
		adminSock: adminSock,
		dataDir:   dataDir,
		done:      make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.waitErr = err
		p.mu.Unlock()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = p.kill()
		}
	})

	// Wait for admin socket to respond 200 OK.
	client := unixHTTPClient(adminSock)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-p.done:
			t.Fatalf("segproxy exited prematurely: err=%v\nlogs:\n%s", p.waitErr, logBuf.String())
		default:
		}
		resp, err := client.Get("http://unix/status")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return p
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = p.kill()
	t.Fatalf("timed out waiting for segproxy admin socket; logs:\n%s", logBuf.String())
	return nil
}

func (p *segproxyProc) stopGraceful(t *testing.T) {
	t.Helper()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Fatalf("timed out stopping segproxy")
	}
	p.mu.Lock()
	err := p.waitErr
	p.mu.Unlock()
	if err != nil {
		t.Fatalf("segproxy graceful exit error: %v", err)
	}
}

func (p *segproxyProc) kill() error {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.waitErr
}

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func runRestic(t *testing.T, repoURL, passFile, cacheDir string, args ...string) string {
	t.Helper()
	fullArgs := append([]string{"-r", repoURL, "--password-file", passFile, "--cache-dir", cacheDir}, args...)
	cmd := exec.Command("restic", fullArgs...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restic %v failed: %v\n%s", args, err, out)
	}
	return string(out)
}

func writeSampleTree(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func verifyRestoredTree(t *testing.T, restoredRoot string, srcRoot string, files map[string][]byte) {
	t.Helper()
	for rel, want := range files {
		p := filepath.Join(restoredRoot, srcRoot, rel)
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read restored %s: %v", p, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("restored %s mismatch: got len %d, want len %d", rel, len(got), len(want))
		}
	}
}

func TestE2EResticLifecycleAndRecovery(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic binary not installed; skipping real-restic E2E gate")
	}

	binPath := buildSegproxyBinary(t)
	dav := newFaultWebDAVServer()
	defer dav.Close()

	keyFile := filepath.Join(t.TempDir(), "meta.key")
	var keyBytes [32]byte
	_, _ = rand.Read(keyBytes[:])
	if err := os.WriteFile(keyFile, keyBytes[:], 0o600); err != nil {
		t.Fatal(err)
	}
	passFile := filepath.Join(t.TempDir(), "restic.pass")
	if err := os.WriteFile(passFile, []byte("e2e-secret-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resticCache := filepath.Join(t.TempDir(), "restic-cache")

	// Scenario 1: Mid-flush SIGKILL recovery and orphan segment sweep.
	dataDir := filepath.Join(t.TempDir(), "segdata")
	proc := startSegproxy(t, binPath, dataDir, dav.URL(), keyFile,
		"--segment-size", "64MiB", "--segment-max-size", "128MiB",
		"--tombstone-grace", "2s")
	repoURL := "rest:http://" + proc.listen + "/"

	runRestic(t, repoURL, passFile, resticCache, "init")

	src1 := filepath.Join(t.TempDir(), "src1")
	payload1 := make([]byte, 384*1024)
	_, _ = rand.Read(payload1)
	files1 := map[string][]byte{
		"alpha.bin": payload1,
		"notes.txt": []byte("snapshot-one-notes"),
	}
	writeSampleTree(t, src1, files1)

	// Upload backup into STAGED, then block WebDAV PUT and SIGKILL mid-flush.
	runRestic(t, repoURL, passFile, resticCache, "backup", src1)
	dav.blockSegPut.Store(true)
	flushDone := make(chan error, 1)
	go func() {
		flushDone <- exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).Run()
	}()
	select {
	case <-dav.segPutStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for blocked segment PUT")
	}

	_ = proc.kill() // SIGKILL mid-PUT.
	<-flushDone
	dav.blockSegPut.Store(false)
	close(dav.segPutRelease)

	// Plant a >24h orphan .seg on remote to verify compactor GC sweeps it later.
	var oldULID format.ULIDGenerator
	orphanID := oldULID.Next(time.Now().Add(-48 * time.Hour))
	dav.mu.Lock()
	dav.files["/segments/"+orphanID+".seg"] = []byte("orphan-bytes")
	dav.modTime["/segments/"+orphanID+".seg"] = time.Now().Add(-48 * time.Hour)
	dav.mu.Unlock()

	// Restart segproxy, finish clean backup + flush + compact.
	proc = startSegproxy(t, binPath, dataDir, dav.URL(), keyFile,
		"--segment-size", "256KiB", "--segment-max-size", "2MiB",
		"--tombstone-grace", "2s")
	repoURL = "rest:http://" + proc.listen + "/"
	runRestic(t, repoURL, passFile, resticCache, "backup", src1)
	if out, err := exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).CombinedOutput(); err != nil {
		t.Fatalf("flush failed: %v\n%s", err, out)
	}
	if out, err := exec.Command(binPath, "compact", "--admin-sock", proc.adminSock).CombinedOutput(); err != nil {
		t.Fatalf("compact failed: %v\n%s", err, out)
	}
	dav.mu.Lock()
	_, orphanStillThere := dav.files["/segments/"+orphanID+".seg"]
	dav.mu.Unlock()
	if orphanStillThere {
		t.Fatal("expected crash-orphan segment to be swept by compact")
	}

	// Verify command passes cleanly.
	if out, err := exec.Command(binPath, "verify", "--admin-sock", proc.adminSock, "--sample", "100%").CombinedOutput(); err != nil {
		t.Fatalf("verify failed: %v\n%s", err, out)
	}

	// Scenario 2: Reversible forget --prune, undelete, and restic repair index.
	src2 := filepath.Join(t.TempDir(), "src2")
	payload2 := make([]byte, 300*1024)
	_, _ = rand.Read(payload2)
	files2 := map[string][]byte{"beta.bin": payload2}
	writeSampleTree(t, src2, files2)
	runRestic(t, repoURL, passFile, resticCache, "backup", src2)
	_ = exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).Run()

	// Forget & prune first snapshot (matching src1 path).
	snapsJSON := runRestic(t, repoURL, passFile, resticCache, "snapshots", "--path", src1, "--json")
	var snapList []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(snapsJSON), &snapList); err != nil || len(snapList) == 0 {
		t.Fatalf("failed to parse snapshot ID for %s: err=%v raw=%s", src1, err, snapsJSON)
	}
	targetSnapID := snapList[0].ID
	runRestic(t, repoURL, passFile, resticCache, "forget", targetSnapID, "--prune", "--max-unused", "unlimited")
	snapsAfterForget := runRestic(t, repoURL, passFile, resticCache, "snapshots", "--path", src1)
	if strings.Contains(snapsAfterForget, targetSnapID[:8]) {
		t.Fatalf("expected %s snapshot forgotten, got:\n%s", targetSnapID, snapsAfterForget)
	}

	// Undelete within grace window and repair index so targetSnapID restores byte-for-byte.
	if out, err := exec.Command(binPath, "undelete", "--admin-sock", proc.adminSock, "--since", "1h").CombinedOutput(); err != nil {
		t.Fatalf("undelete failed: %v\n%s", err, out)
	}
	runRestic(t, repoURL, passFile, resticCache, "repair", "index")
	snapsAfterUndelete := runRestic(t, repoURL, passFile, resticCache, "snapshots", "--path", src1)
	if !strings.Contains(snapsAfterUndelete, targetSnapID[:8]) {
		t.Fatalf("expected %s snapshot revived after undelete, got:\n%s", targetSnapID, snapsAfterUndelete)
	}
	restoreUndeleted := filepath.Join(t.TempDir(), "restore-undeleted")
	runRestic(t, repoURL, passFile, resticCache, "restore", targetSnapID, "--target", restoreUndeleted)
	verifyRestoredTree(t, restoreUndeleted, src1, files1)

	// Explicitly flush repaired index and metadata before stopping and testing cold bootstrap.
	if out, err := exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).CombinedOutput(); err != nil {
		t.Fatalf("pre-bootstrap flush failed: %v\n%s", err, out)
	}
	proc.stopGraceful(t)

	// Scenario 3: Cold bootstrap rebuild from wiped data-dir.
	bootDir := filepath.Join(t.TempDir(), "boot-data")
	if out, err := exec.Command(binPath, "bootstrap", "--data-dir", bootDir, "--data-remote", dav.URL(), "--catalog-backup-key-file", keyFile).CombinedOutput(); err != nil {
		t.Fatalf("bootstrap failed: %v\n%s", err, out)
	}
	procBoot := startSegproxy(t, binPath, bootDir, dav.URL(), keyFile)
	bootRepo := "rest:http://" + procBoot.listen + "/"
	runRestic(t, bootRepo, passFile, filepath.Join(t.TempDir(), "rc-boot"), "check", "--read-data")
	restoreBoot := filepath.Join(t.TempDir(), "restore-boot")
	runRestic(t, bootRepo, passFile, filepath.Join(t.TempDir(), "rc-boot2"), "restore", "latest", "--path", src2, "--target", restoreBoot)
	verifyRestoredTree(t, restoreBoot, src2, files2)

	// Scenario 4: Pre-publish split-brain fence when remote meta-{seq} advances out-of-band.
	dav.mu.Lock()
	var highestMeta string
	for k := range dav.files {
		if strings.HasPrefix(k, "/meta/meta-") {
			if k > highestMeta {
				highestMeta = k
			}
		}
	}
	dav.files["/meta/meta-000000000999.db.zst.enc"] = append([]byte(nil), dav.files[highestMeta]...)
	dav.modTime["/meta/meta-000000000999.db.zst.enc"] = time.Now().UTC()
	dav.mu.Unlock()

	flushOutput, err := exec.Command(binPath, "flush", "--admin-sock", procBoot.adminSock).CombinedOutput()
	if err == nil {
		t.Fatal("expected flush to fail when split-brain fence triggers")
	}
	if !strings.Contains(string(flushOutput), "\nhint: the newest catalog backup on the catalog remote was not published from this data directory") {
		t.Fatalf("expected the daemon's hint to reach the flush command, got:\n%s", flushOutput)
	}
	select {
	case <-procBoot.done:
	case <-time.After(10 * time.Second):
		_ = procBoot.kill()
		t.Fatal("expected fenced segproxy to exit automatically")
	}
	procBoot.mu.Lock()
	fenceExitErr := procBoot.waitErr
	procBoot.mu.Unlock()
	if fenceExitErr == nil {
		t.Fatal("expected fenced segproxy to exit non-zero")
	}

	// Scenario 5: Catastrophic bootstrap --from-segments with all remote meta/* deleted.
	dav.mu.Lock()
	for k := range dav.files {
		if strings.HasPrefix(k, "/meta/") {
			delete(dav.files, k)
		}
	}
	dav.mu.Unlock()

	rebuildDir := filepath.Join(t.TempDir(), "rebuild-data")
	if out, err := exec.Command(binPath, "bootstrap", "--from-segments", "--data-dir", rebuildDir, "--data-remote", dav.URL(), "--catalog-backup-key-file", keyFile).CombinedOutput(); err != nil {
		t.Fatalf("bootstrap --from-segments failed: %v\n%s", err, out)
	}
	procReb := startSegproxy(t, binPath, rebuildDir, dav.URL(), keyFile)
	rebRepo := "rest:http://" + procReb.listen + "/"
	runRestic(t, rebRepo, passFile, filepath.Join(t.TempDir(), "rc-reb"), "check", "--read-data")
	restoreReb := filepath.Join(t.TempDir(), "restore-reb")
	runRestic(t, rebRepo, passFile, filepath.Join(t.TempDir(), "rc-reb2"), "restore", "latest", "--path", src1, "--target", restoreReb)
	verifyRestoredTree(t, restoreReb, src1, files1)
	procReb.stopGraceful(t)

	// Scenario 6: Backpressure and concurrent backup, restore, and compact under latency.
	davLatent := newFaultWebDAVServer()
	davLatent.latencyNs.Store(int64(40 * time.Millisecond))
	defer davLatent.Close()

	fuzzDir := filepath.Join(t.TempDir(), "fuzz-data")
	procFuzz := startSegproxy(t, binPath, fuzzDir, davLatent.URL(), keyFile,
		"--segment-size", "128KiB", "--segment-max-size", "512KiB",
		"--staging-cap", "256KiB", "--disk-cap", "32MiB",
		"--tombstone-grace", "1s")
	fuzzRepo := "rest:http://" + procFuzz.listen + "/"
	fuzzCache := filepath.Join(t.TempDir(), "rc-fuzz")
	runRestic(t, fuzzRepo, passFile, fuzzCache, "init")

	srcFuzz := filepath.Join(t.TempDir(), "src-fuzz")
	fuzzPayload := make([]byte, 400*1024)
	_, _ = rand.Read(fuzzPayload)
	writeSampleTree(t, srcFuzz, map[string][]byte{"fuzz.bin": fuzzPayload})
	runRestic(t, fuzzRepo, passFile, fuzzCache, "backup", srcFuzz)

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	wg.Go(func() {
		for i := range 2 {
			cmd := exec.Command("restic", "-r", fuzzRepo, "--password-file", passFile, "--cache-dir", filepath.Join(t.TempDir(), "rc-r"), "restore", "latest", "--target", filepath.Join(t.TempDir(), fmt.Sprintf("rest-%d", i)))
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("concurrent restore %d: %v\n%s", i, err, out)
				return
			}
		}
	})
	wg.Go(func() {
		for i := range 2 {
			fDir := filepath.Join(t.TempDir(), fmt.Sprintf("b-%d", i))
			b := make([]byte, 300*1024)
			_, _ = rand.Read(b)
			writeSampleTree(t, fDir, map[string][]byte{"chunk.bin": b})
			cmd := exec.Command("restic", "-r", fuzzRepo, "--password-file", passFile, "--cache-dir", filepath.Join(t.TempDir(), "rc-b"), "backup", fDir)
			if out, err := cmd.CombinedOutput(); err != nil {
				errs <- fmt.Errorf("concurrent backup %d: %v\n%s", i, err, out)
				return
			}
		}
	})
	wg.Go(func() {
		time.Sleep(1200 * time.Millisecond)
		if out, err := exec.Command(binPath, "compact", "--admin-sock", procFuzz.adminSock).CombinedOutput(); err != nil {
			errs <- fmt.Errorf("concurrent compact: %v\n%s", err, out)
		}
	})
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	runRestic(t, fuzzRepo, passFile, fuzzCache, "check", "--read-data")
	procFuzz.stopGraceful(t)
}

func TestE2ERcloneServeWebDAVSmoke(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone not installed")
	}

	binPath := buildSegproxyBinary(t)
	remoteRoot := filepath.Join(t.TempDir(), "rclone-remote")
	if err := os.MkdirAll(remoteRoot, 0o750); err != nil {
		t.Fatal(err)
	}
	webdavAddr := freeTCPAddr(t)

	rcloneCtx, cancelRclone := context.WithCancel(context.Background())
	defer cancelRclone()
	rcloneCmd := exec.CommandContext(rcloneCtx, "rclone", "serve", "webdav", remoteRoot,
		"--addr", webdavAddr, "--vfs-cache-mode", "off", "--no-modtime")
	if err := rcloneCmd.Start(); err != nil {
		t.Fatalf("start rclone serve webdav: %v", err)
	}
	defer func() {
		cancelRclone()
		_ = rcloneCmd.Wait()
	}()

	webdavURL := "http://" + webdavAddr
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", webdavAddr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	dataDir := filepath.Join(t.TempDir(), "segdata")
	proc := startSegproxy(t, binPath, dataDir, webdavURL, "", "--flush-on-snapshot")
	defer proc.stopGraceful(t)

	passFile := filepath.Join(t.TempDir(), "pass")
	_ = os.WriteFile(passFile, []byte("rclone-smoke-pw\n"), 0o600)
	cacheDir := filepath.Join(t.TempDir(), "rc")
	repoURL := "rest:http://" + proc.listen + "/"

	runRestic(t, repoURL, passFile, cacheDir, "init")
	srcDir := filepath.Join(t.TempDir(), "data")
	sample := map[string][]byte{"hello.txt": []byte("rclone serve webdav end-to-end payload")}
	writeSampleTree(t, srcDir, sample)
	runRestic(t, repoURL, passFile, cacheDir, "backup", srcDir)
	runRestic(t, repoURL, passFile, cacheDir, "check", "--read-data")

	restoreDir := filepath.Join(t.TempDir(), "restored")
	runRestic(t, repoURL, passFile, cacheDir, "restore", "latest", "--target", restoreDir)
	verifyRestoredTree(t, restoreDir, srcDir, sample)

	if out, err := exec.Command(binPath, "verify", "--admin-sock", proc.adminSock, "--sample", "100%").CombinedOutput(); err != nil {
		t.Fatalf("verify against rclone failed: %v\n%s", err, out)
	}

	// Escape-hatch export: extract standard restic local repository from remote segments
	// and verify restic check --read-data + restore directly with zero segproxy involvement.
	exportDest := filepath.Join(t.TempDir(), "exported-restic-repo")
	if out, err := exec.Command(binPath, "export", "--dest", exportDest, "--data-remote", webdavURL).CombinedOutput(); err != nil {
		t.Fatalf("export against rclone failed: %v\n%s", err, out)
	}
	runRestic(t, exportDest, passFile, filepath.Join(t.TempDir(), "rc-exp"), "check", "--read-data")
	exportRestore := filepath.Join(t.TempDir(), "restored-from-export")
	runRestic(t, exportDest, passFile, filepath.Join(t.TempDir(), "rc-exp2"), "restore", "latest", "--target", exportRestore)
	verifyRestoredTree(t, exportRestore, srcDir, sample)
}

func TestE2EMultiRepoPrivateReposAndExport(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}

	binPath := buildSegproxyBinary(t)
	dav := newFaultWebDAVServer()
	defer dav.Close()

	shaHash := func(pw string) string {
		sum := sha1.Sum([]byte(pw))
		return "{SHA}" + base64.StdEncoding.EncodeToString(sum[:])
	}
	htFile := filepath.Join(t.TempDir(), "htpasswd")
	if err := os.WriteFile(htFile, []byte("alice:"+shaHash("alice-secret")+"\nbob:"+shaHash("bob-secret")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "segdata")
	proc := startSegproxy(t, binPath, dataDir, dav.URL(), "", "--htpasswd", htFile, "--private-repos")
	defer proc.stopGraceful(t)

	alicePass := filepath.Join(t.TempDir(), "alice.pass")
	bobPass := filepath.Join(t.TempDir(), "bob.pass")
	_ = os.WriteFile(alicePass, []byte("alice-repo-pw\n"), 0o600)
	_ = os.WriteFile(bobPass, []byte("bob-repo-pw\n"), 0o600)

	aliceRepo := fmt.Sprintf("rest:http://alice:alice-secret@%s/alice/laptop/", proc.listen)
	bobRepo := fmt.Sprintf("rest:http://bob:bob-secret@%s/bob/nas/", proc.listen)
	aliceCache := filepath.Join(t.TempDir(), "rc-alice")
	bobCache := filepath.Join(t.TempDir(), "rc-bob")

	runRestic(t, aliceRepo, alicePass, aliceCache, "init")
	runRestic(t, bobRepo, bobPass, bobCache, "init")

	srcAlice := filepath.Join(t.TempDir(), "src-alice")
	aliceFiles := map[string][]byte{"doc.txt": []byte("alice private backup payload")}
	writeSampleTree(t, srcAlice, aliceFiles)
	runRestic(t, aliceRepo, alicePass, aliceCache, "backup", srcAlice)

	srcBob := filepath.Join(t.TempDir(), "src-bob")
	bobFiles := map[string][]byte{"notes.txt": []byte("bob private backup payload")}
	writeSampleTree(t, srcBob, bobFiles)
	runRestic(t, bobRepo, bobPass, bobCache, "backup", srcBob)

	// Cross-user access must be rejected with 403.
	req, _ := http.NewRequest(http.MethodGet, "http://"+proc.listen+"/alice/laptop/config", nil)
	req.SetBasicAuth("bob", "bob-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bob reading alice/laptop/config status = %d, want 403", resp.StatusCode)
	}

	// Flush both repos into shared remote segment(s) and verify export --repo alice/laptop.
	if out, err := exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).CombinedOutput(); err != nil {
		t.Fatalf("flush failed: %v\n%s", err, out)
	}
	runRestic(t, aliceRepo, alicePass, aliceCache, "check", "--read-data")
	runRestic(t, bobRepo, bobPass, bobCache, "check", "--read-data")

	exportAlice := filepath.Join(t.TempDir(), "exported-alice")
	if out, err := exec.Command(binPath, "export", "--repo", "alice/laptop", "--dest", exportAlice, "--data-remote", dav.URL()).CombinedOutput(); err != nil {
		t.Fatalf("export alice/laptop failed: %v\n%s", err, out)
	}
	runRestic(t, exportAlice, alicePass, filepath.Join(t.TempDir(), "rc-exp-alice"), "check", "--read-data")
	restoreAlice := filepath.Join(t.TempDir(), "restored-alice")
	runRestic(t, exportAlice, alicePass, filepath.Join(t.TempDir(), "rc-exp-alice2"), "restore", "latest", "--target", restoreAlice)
	verifyRestoredTree(t, restoreAlice, srcAlice, aliceFiles)
}

func TestE2EAllReposExportAndDeleteRepoLifecycle(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic not installed")
	}

	binPath := buildSegproxyBinary(t)
	dav := newFaultWebDAVServer()
	defer dav.Close()

	dataDir := filepath.Join(t.TempDir(), "segdata")
	proc := startSegproxy(t, binPath, dataDir, dav.URL(), "")
	defer proc.stopGraceful(t)

	rootPass := filepath.Join(t.TempDir(), "root.pass")
	alicePass := filepath.Join(t.TempDir(), "alice.pass")
	_ = os.WriteFile(rootPass, []byte("root-repo-pw\n"), 0o600)
	_ = os.WriteFile(alicePass, []byte("alice-repo-pw\n"), 0o600)

	rootRepo := fmt.Sprintf("rest:http://%s/", proc.listen)
	aliceRepo := fmt.Sprintf("rest:http://%s/alice/laptop/", proc.listen)
	rootCache := filepath.Join(t.TempDir(), "rc-root")
	aliceCache := filepath.Join(t.TempDir(), "rc-alice")

	runRestic(t, rootRepo, rootPass, rootCache, "init")
	runRestic(t, aliceRepo, alicePass, aliceCache, "init")

	srcRoot := filepath.Join(t.TempDir(), "src-root")
	rootFiles := map[string][]byte{"root.txt": []byte("root repo payload")}
	writeSampleTree(t, srcRoot, rootFiles)
	runRestic(t, rootRepo, rootPass, rootCache, "backup", srcRoot)

	srcAlice := filepath.Join(t.TempDir(), "src-alice")
	aliceFiles := map[string][]byte{"laptop.txt": []byte("alice laptop payload")}
	writeSampleTree(t, srcAlice, aliceFiles)
	runRestic(t, aliceRepo, alicePass, aliceCache, "backup", srcAlice)

	if out, err := exec.Command(binPath, "flush", "--admin-sock", proc.adminSock).CombinedOutput(); err != nil {
		t.Fatalf("flush failed: %v\n%s", err, out)
	}

	// Export coexisting root "" and named "alice/laptop" in a single --all-repos pass.
	exportAll := filepath.Join(t.TempDir(), "exported-all")
	if out, err := exec.Command(binPath, "export", "--all-repos", "--dest", exportAll, "--data-remote", dav.URL()).CombinedOutput(); err != nil {
		t.Fatalf("export --all-repos failed: %v\n%s", err, out)
	}

	// Verify real restic CLI checks both root (with sibling alice/ dir) and alice/laptop cleanly.
	runRestic(t, exportAll, rootPass, filepath.Join(t.TempDir(), "rc-exp-root"), "check", "--read-data")
	runRestic(t, filepath.Join(exportAll, "alice", "laptop"), alicePass, filepath.Join(t.TempDir(), "rc-exp-alice"), "check", "--read-data")

	// Verify --all-repos --resume is idempotent.
	outResume, err := exec.Command(binPath, "export", "--all-repos", "--resume", "--dest", exportAll, "--data-remote", dav.URL()).Output()
	if err != nil {
		t.Fatalf("export --all-repos --resume failed: %v\n%s", err, outResume)
	}
	var resumeReport struct {
		ObjectsExported       int64 `json:"objects_exported"`
		ObjectsAlreadyPresent int64 `json:"objects_already_present"`
	}
	if err := json.Unmarshal(outResume, &resumeReport); err != nil {
		t.Fatalf("parse resume report: %v\n%s", err, outResume)
	}
	if resumeReport.ObjectsExported != 0 || resumeReport.ObjectsAlreadyPresent == 0 {
		t.Fatalf("resume report = %+v, want ObjectsExported=0 ObjectsAlreadyPresent>0", resumeReport)
	}

	// Delete alice/laptop via admin socket: alice/laptop becomes unavailable while root remains intact.
	if out, err := exec.Command(binPath, "delete-repo", "--admin-sock", proc.adminSock, "--repo", "alice/laptop").CombinedOutput(); err != nil {
		t.Fatalf("delete-repo failed: %v\n%s", err, out)
	}
	cmdFail := exec.Command("restic", "-r", aliceRepo, "--password-file", alicePass, "--cache-dir", filepath.Join(t.TempDir(), "rc-alice-del"), "snapshots")
	if out, err := cmdFail.CombinedOutput(); err == nil {
		t.Fatalf("expected restic snapshots on deleted repo to fail, got:\n%s", out)
	}
	runRestic(t, rootRepo, rootPass, rootCache, "check", "--read-data")

	// Undelete alice/laptop restores full restic check --read-data integrity.
	if out, err := exec.Command(binPath, "undelete", "--admin-sock", proc.adminSock, "--repo", "alice/laptop").CombinedOutput(); err != nil {
		t.Fatalf("undelete failed: %v\n%s", err, out)
	}
	runRestic(t, aliceRepo, alicePass, filepath.Join(t.TempDir(), "rc-alice-revived"), "check", "--read-data")
}

func TestSDNotifyServeLifecycle(t *testing.T) {
	binPath := buildSegproxyBinary(t)
	dav := newFaultWebDAVServer()
	t.Cleanup(dav.Close)

	notifySock := filepath.Join(shortSocketDir(t), "n.sock")
	notifyConn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifySock, Net: "unixgram"})
	if err != nil {
		t.Fatalf("listen notify socket: %v", err)
	}

	msgCh := make(chan string, 8)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := make([]byte, 256)
		for {
			n, err := notifyConn.Read(buf)
			if err != nil {
				return
			}
			msgCh <- string(buf[:n])
		}
	}()
	t.Cleanup(func() {
		_ = notifyConn.Close()
		<-readerDone
	})

	dataDir := filepath.Join(t.TempDir(), "segdata")
	listen := freeTCPAddr(t)
	adminSock := filepath.Join(dataDir, "admin.sock")

	var logBuf safeBuffer
	cmd := exec.Command(binPath,
		"serve",
		"--listen", listen,
		"--admin-sock", adminSock,
		"--data-dir", dataDir,
		"--data-remote", dav.URL(),
	)
	cmd.Env = append(os.Environ(), "NOTIFY_SOCKET="+notifySock)
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start segproxy: %v", err)
	}

	var (
		waitMu  sync.Mutex
		waitErr error
	)
	done := make(chan struct{})
	go func() {
		err := cmd.Wait()
		waitMu.Lock()
		waitErr = err
		waitMu.Unlock()
		close(done)
	}()
	t.Cleanup(func() {
		select {
		case <-done:
		default:
			_ = cmd.Process.Kill()
			<-done
		}
	})

	// Wait strictly for READY=1 without polling the HTTP or admin listeners.
	select {
	case msg := <-msgCh:
		if msg != "READY=1" {
			t.Fatalf("first notify datagram = %q, want %q", msg, "READY=1")
		}
	case <-done:
		waitMu.Lock()
		err := waitErr
		waitMu.Unlock()
		t.Fatalf("segproxy exited before READY=1: %v\nlogs:\n%s", err, logBuf.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for READY=1\nlogs:\n%s", logBuf.String())
	}

	// Both listeners must already accept connections immediately upon READY=1.
	httpResp, err := http.Post("http://"+listen+"/?create=true", "", nil)
	if err != nil {
		t.Fatalf("HTTP listener not ready upon READY=1: %v", err)
	}
	_ = httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP create status = %d, want 200", httpResp.StatusCode)
	}

	adminResp, err := unixHTTPClient(adminSock).Get("http://unix/status")
	if err != nil {
		t.Fatalf("admin socket not ready upon READY=1: %v", err)
	}
	_ = adminResp.Body.Close()
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("admin /status status = %d, want 200", adminResp.StatusCode)
	}

	// Send SIGTERM and verify STOPPING=1 arrives before graceful exit.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM: %v", err)
	}
	select {
	case msg := <-msgCh:
		if msg != "STOPPING=1" {
			t.Fatalf("second notify datagram = %q, want %q", msg, "STOPPING=1")
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for STOPPING=1\nlogs:\n%s", logBuf.String())
	}
	select {
	case <-done:
		waitMu.Lock()
		err := waitErr
		waitMu.Unlock()
		if err != nil {
			t.Fatalf("segproxy graceful exit error: %v\nlogs:\n%s", err, logBuf.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for segproxy exit\nlogs:\n%s", logBuf.String())
	}

	// Non-serve subcommands must not emit sd_notify datagrams.
	verCmd := exec.Command(binPath, "version")
	verCmd.Env = append(os.Environ(), "NOTIFY_SOCKET="+notifySock)
	if out, err := verCmd.CombinedOutput(); err != nil {
		t.Fatalf("segproxy version failed: %v\n%s", err, out)
	}

	// Failed startup must emit neither READY=1 nor STOPPING=1.
	failCmd := exec.Command(binPath,
		"serve",
		"--listen", freeTCPAddr(t),
		"--data-dir", filepath.Join(t.TempDir(), "fail-data"),
		"--data-remote", dav.URL(),
		"--tls-cert", filepath.Join(t.TempDir(), "missing.crt"),
		"--tls-key", filepath.Join(t.TempDir(), "missing.key"),
	)
	failCmd.Env = append(os.Environ(), "NOTIFY_SOCKET="+notifySock)
	if out, err := failCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected failed startup with missing TLS cert, got exit 0:\n%s", out)
	}
	select {
	case msg := <-msgCh:
		t.Fatalf("unexpected notify datagram %q on non-serve or failed startup", msg)
	case <-time.After(200 * time.Millisecond):
	}
}
