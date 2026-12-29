package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeProcess struct {
	done   chan struct{}
	once   sync.Once
	killed atomic.Bool
	waited atomic.Bool
}

func newFakeProcess() *fakeProcess {
	return &fakeProcess{done: make(chan struct{})}
}

func (p *fakeProcess) Wait() error {
	<-p.done
	p.waited.Store(true)
	return nil
}

func (p *fakeProcess) Kill() error {
	p.killed.Store(true)
	p.once.Do(func() { close(p.done) })
	return nil
}

func (p *fakeProcess) finishNaturally() {
	p.once.Do(func() { close(p.done) })
}

type fakeRunner struct {
	mu       sync.Mutex
	startErr error
	started  []startedCall
	onStart  func(binary string, args []string, proc *fakeProcess)
}

type startedCall struct {
	binary string
	args   []string
	proc   *fakeProcess
}

func (r *fakeRunner) Start(ctx context.Context, binary string, args []string) (Process, error) {
	r.mu.Lock()
	err := r.startErr
	onStart := r.onStart
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	proc := newFakeProcess()
	go func() {
		<-ctx.Done()
		_ = proc.Kill()
	}()
	r.mu.Lock()
	r.started = append(r.started, startedCall{
		binary: binary,
		args:   append([]string(nil), args...),
		proc:   proc,
	})
	r.mu.Unlock()
	if onStart != nil {
		onStart(binary, args, proc)
	}
	return proc, nil
}

func (r *fakeRunner) calls() []startedCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]startedCall(nil), r.started...)
}

func TestBuildFFmpegArgs(t *testing.T) {
	streamURL := "https://archive.example.invalid/live.flv?token=secret123"
	outDir := "/tmp/hls-session-1"
	args := BuildFFmpegArgs(streamURL, outDir)

	expectPairs := [][2]string{
		{"-i", streamURL},
		{"-map", "0:v:0"},
		{"-map", "0:a?"},
		{"-c:v", "copy"},
		{"-c:a", "aac"},
		{"-f", "hls"},
		{"-hls_playlist_type", "event"},
		{"-hls_segment_filename", filepath.Join(outDir, "seg_%05d.ts")},
	}
	for _, pair := range expectPairs {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == pair[0] && args[i+1] == pair[1] {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("BuildFFmpegArgs missing pair %q %q in %v", pair[0], pair[1], args)
		}
	}

	wantPlaylist := filepath.Join(outDir, HLSPlaylistFileName)
	if args[len(args)-1] != wantPlaylist {
		t.Fatalf("last arg = %q, want %q", args[len(args)-1], wantPlaylist)
	}
	if !slices.Contains(args, "-nostdin") {
		t.Fatalf("expected -nostdin in args: %v", args)
	}
}

func TestIsValidHLSFileName(t *testing.T) {
	valid := []string{
		"index.m3u8",
		"seg_00000.ts",
		"segment-12.ts",
		"A_B-9.m3u8",
	}
	for _, name := range valid {
		if !IsValidHLSFileName(name) {
			t.Errorf("IsValidHLSFileName(%q) = false, want true", name)
		}
	}

	invalid := []string{
		"",
		".",
		"..",
		"../index.m3u8",
		"..\\index.m3u8",
		"sub/index.m3u8",
		"sub\\seg_00001.ts",
		"seg..001.ts",
		".hidden.m3u8",
		"index.m3u8.tmp",
		"seg_00001.mp4",
		"seg 00001.ts",
		"seg;rm.ts",
		"seg\x00.ts",
	}
	for _, name := range invalid {
		if IsValidHLSFileName(name) {
			t.Errorf("IsValidHLSFileName(%q) = true, want false", name)
		}
	}
}

func TestArchiveHLS_SessionLifecycleFileServingAndPathTraversal(t *testing.T) {
	runner := &fakeRunner{}
	tempRoot := t.TempDir()
	mgr := NewArchiveHLS(ArchiveHLSOptions{
		FFmpegBinary:  "/usr/bin/ffmpeg-mock",
		Runner:        runner,
		TempBaseDir:   tempRoot,
		IdleTimeout:   time.Minute,
		SweepInterval: time.Hour,
	})
	defer func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("Close() error: %v", err)
		}
	}()

	sessionID, err := mgr.StartSession(context.Background(), "https://op.example/archive.flv?sig=secret")
	if err != nil {
		t.Fatalf("StartSession error: %v", err)
	}
	if sessionID == "" {
		t.Fatal("expected non-empty sessionID")
	}

	dir, ok := mgr.SessionDir(sessionID)
	if !ok {
		t.Fatal("SessionDir returned false for active session")
	}
	if !strings.HasPrefix(dir, tempRoot) {
		t.Fatalf("session dir %q not inside tempRoot %q", dir, tempRoot)
	}

	// Write mock HLS playlist and TS segment into the session's isolated directory.
	playlistContent := "#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:2.0,\nseg_00000.ts\n"
	segmentContent := []byte{0x47, 0x40, 0x00, 0x10, 0xaa, 0xbb}
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(playlistContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "seg_00000.ts"), segmentContent, 0o600); err != nil {
		t.Fatal(err)
	}

	// Serve playlist (.m3u8).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/hls/"+sessionID+"/index.m3u8", nil)
	mgr.ServeFile(rec, req, sessionID, "index.m3u8")
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/vnd.apple.mpegurl" {
		t.Fatalf("playlist Content-Type = %q, want application/vnd.apple.mpegurl", got)
	}
	if rec.Body.String() != playlistContent {
		t.Fatalf("playlist body = %q, want %q", rec.Body.String(), playlistContent)
	}

	// Serve MPEG-TS segment (.ts).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/hls/"+sessionID+"/seg_00000.ts", nil)
	mgr.ServeFile(rec, req, sessionID, "seg_00000.ts")
	if rec.Code != http.StatusOK {
		t.Fatalf("segment status = %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Type"); got != "video/mp2t" {
		t.Fatalf("segment Content-Type = %q, want video/mp2t", got)
	}
	if string(rec.Body.Bytes()) != string(segmentContent) {
		t.Fatalf("segment body mismatch")
	}

	// Missing segment returns 404.
	rec = httptest.NewRecorder()
	mgr.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), sessionID, "seg_99999.ts")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing segment status = %d, want 404", rec.Code)
	}

	// Path traversal and unsafe filenames rejected with 400.
	for _, bad := range []string{"../etc/passwd", "..\\seg.ts", "sub/index.m3u8", "index.m3u8.tmp", "a b.ts", ".."} {
		rec = httptest.NewRecorder()
		mgr.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), sessionID, bad)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("ServeFile(%q) status = %d, want 400", bad, rec.Code)
		}
	}

	// Natural ffmpeg EOF does NOT delete temp dir while session is active.
	calls := runner.calls()
	if len(calls) != 1 || calls[0].binary != "/usr/bin/ffmpeg-mock" {
		t.Fatalf("unexpected runner calls: %+v", calls)
	}
	calls[0].proc.finishNaturally()
	rec = httptest.NewRecorder()
	mgr.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), sessionID, "index.m3u8")
	if rec.Code != http.StatusOK {
		t.Fatalf("playlist after natural ffmpeg exit status = %d, want 200", rec.Code)
	}

	// StopSession kills/reaps process and removes temp dir.
	if !mgr.StopSession(sessionID) {
		t.Fatal("StopSession returned false for active session")
	}
	if mgr.StopSession(sessionID) {
		t.Fatal("second StopSession should return false")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected temp dir %q to be deleted after StopSession, stat err=%v", dir, err)
	}

	// Serving stopped session returns 404.
	rec = httptest.NewRecorder()
	mgr.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), sessionID, "index.m3u8")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("stopped session status = %d, want 404", rec.Code)
	}
}

func TestArchiveHLS_IdleExpiryTouchAndCloseCleanup(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	runner := &fakeRunner{}
	tempRoot := t.TempDir()
	mgr := NewArchiveHLS(ArchiveHLSOptions{
		Runner:        runner,
		TempBaseDir:   tempRoot,
		IdleTimeout:   60 * time.Second,
		MaxLifetime:   10 * time.Minute,
		MaxSessions:   4,
		SweepInterval: time.Hour,
		Now:           nowFn,
	})

	s1, err := mgr.StartSession(context.Background(), "https://op.example/s1.flv")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := mgr.StartSession(context.Background(), "https://op.example/s2.flv")
	if err != nil {
		t.Fatal(err)
	}
	dir1, _ := mgr.SessionDir(s1)
	dir2, _ := mgr.SessionDir(s2)
	if err := os.WriteFile(filepath.Join(dir1, "index.m3u8"), []byte("#EXTM3U\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Advance 40s and touch s1 via ServeFile so s1 stays alive while s2 becomes idle.
	advance(40 * time.Second)
	rec := httptest.NewRecorder()
	mgr.ServeFile(rec, httptest.NewRequest(http.MethodGet, "/", nil), s1, "index.m3u8")
	if rec.Code != http.StatusOK {
		t.Fatalf("s1 ServeFile status = %d, want 200", rec.Code)
	}

	// Advance another 30s (total 70s since s2 last access, 30s since s1 last access).
	advance(30 * time.Second)
	swept := mgr.SweepExpired()
	if swept != 1 {
		t.Fatalf("SweepExpired() = %d, want 1", swept)
	}
	if mgr.ActiveSessions() != 1 {
		t.Fatalf("ActiveSessions() = %d, want 1", mgr.ActiveSessions())
	}
	if _, err := os.Stat(dir2); !os.IsNotExist(err) {
		t.Fatalf("expired s2 dir %q should be removed", dir2)
	}
	if _, err := os.Stat(dir1); err != nil {
		t.Fatalf("touched s1 dir %q should still exist: %v", dir1, err)
	}
	calls := runner.calls()
	if !calls[1].proc.killed.Load() {
		t.Fatal("expected expired s2 process to be killed")
	}

	// Close() kills remaining sessions, cleans up all temp dirs, and is idempotent.
	if err := mgr.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}
	if err := mgr.Close(); err != nil {
		t.Fatalf("second Close() error: %v", err)
	}
	if !calls[0].proc.killed.Load() {
		t.Fatal("expected remaining s1 process to be killed on Close()")
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("expected s1 dir %q to be deleted on Close()", dir1)
	}
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("ActiveSessions() after Close() = %d, want 0", mgr.ActiveSessions())
	}

	// StartSession after Close() returns ErrArchiveHLSClosed.
	if _, err := mgr.StartSession(context.Background(), "https://op.example/s3.flv"); !errors.Is(err, ErrArchiveHLSClosed) {
		t.Fatalf("StartSession after Close err = %v, want ErrArchiveHLSClosed", err)
	}
}

func TestArchiveHLS_BackgroundSweeperAndLRUEvictionAndStartFailure(t *testing.T) {
	// 1. Background sweeper cleans up idle sessions automatically.
	runner := &fakeRunner{}
	tempRoot := t.TempDir()
	mgr := NewArchiveHLS(ArchiveHLSOptions{
		Runner:        runner,
		TempBaseDir:   tempRoot,
		IdleTimeout:   25 * time.Millisecond,
		SweepInterval: 10 * time.Millisecond,
		MaxSessions:   2,
	})
	defer func() { _ = mgr.Close() }()

	s1, err := mgr.StartSession(context.Background(), "https://op.example/a.flv")
	if err != nil {
		t.Fatal(err)
	}
	dir1, _ := mgr.SessionDir(s1)

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		_, statErr := os.Stat(dir1)
		if mgr.ActiveSessions() == 0 && os.IsNotExist(statErr) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if mgr.ActiveSessions() != 0 {
		t.Fatalf("background sweeper did not expire idle session; active=%d", mgr.ActiveSessions())
	}
	if _, err := os.Stat(dir1); !os.IsNotExist(err) {
		t.Fatalf("background sweeper did not remove temp dir %q", dir1)
	}

	// 2. MaxSessions LRU eviction keeps session count bounded.
	mgr2 := NewArchiveHLS(ArchiveHLSOptions{
		Runner:        runner,
		TempBaseDir:   tempRoot,
		IdleTimeout:   time.Minute,
		SweepInterval: time.Hour,
		MaxSessions:   2,
	})
	defer func() { _ = mgr2.Close() }()

	a, err := mgr2.StartSession(context.Background(), "https://op.example/1.flv")
	if err != nil {
		t.Fatal(err)
	}
	_, err = mgr2.StartSession(context.Background(), "https://op.example/2.flv")
	if err != nil {
		t.Fatal(err)
	}
	_, err = mgr2.StartSession(context.Background(), "https://op.example/3.flv")
	if err != nil {
		t.Fatal(err)
	}
	if mgr2.ActiveSessions() != 2 {
		t.Fatalf("ActiveSessions() = %d, want 2 after LRU eviction", mgr2.ActiveSessions())
	}
	if _, ok := mgr2.SessionDir(a); ok {
		t.Fatal("expected oldest session a to be evicted")
	}

	// 3. Start failure cleans up temp dir and never leaks signed URL.
	const secret = "SECRET_FLV_TOKEN_42"
	failRoot := t.TempDir()
	logger := &captureLogger{}
	failMgr := NewArchiveHLS(ArchiveHLSOptions{
		Runner:        &fakeRunner{startErr: errors.New("exec failed: " + secret)},
		TempBaseDir:   failRoot,
		SweepInterval: time.Hour,
		Logger:        logger,
	})
	defer func() { _ = failMgr.Close() }()

	_, err = failMgr.StartSession(context.Background(), "https://op.example/a.flv?token="+secret)
	if !errors.Is(err, ErrFFmpegStartFailed) {
		t.Fatalf("err = %v, want ErrFFmpegStartFailed", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logger.allText(), secret) {
		t.Fatal("signed stream URL leaked on StartSession failure")
	}
	entries, err := os.ReadDir(failRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected temp dir to be cleaned up on start failure, found %d entries", len(entries))
	}

	// 4. Empty streamURL rejected cleanly.
	if _, err := failMgr.StartSession(context.Background(), "   "); !errors.Is(err, ErrInvalidStreamURL) {
		t.Fatalf("empty streamURL err = %v, want ErrInvalidStreamURL", err)
	}
}
