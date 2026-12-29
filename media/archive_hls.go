package media

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultFFmpegBinary is the default executable name for archive HLS remuxing.
	DefaultFFmpegBinary = "ffmpeg"

	// DefaultHLSIdleTimeout is how long an unaccessed HLS session lives before cleanup.
	DefaultHLSIdleTimeout = 60 * time.Second

	// DefaultHLSMaxLifetime is the absolute lifetime cap for an archive HLS session.
	DefaultHLSMaxLifetime = 2 * time.Hour

	// DefaultHLSMaxSessions bounds the number of concurrent archive HLS sessions.
	DefaultHLSMaxSessions = 4

	// DefaultHLSSweepInterval controls how often the background sweeper checks for expired sessions.
	DefaultHLSSweepInterval = 15 * time.Second

	// HLSPlaylistFileName is the primary HLS playlist produced inside each session temp dir.
	HLSPlaylistFileName = "index.m3u8"
)

var (
	// ErrInvalidStreamURL is returned when StartSession receives an empty stream URL.
	ErrInvalidStreamURL = errors.New("stream url is required")

	// ErrArchiveHLSClosed is returned when starting a session after Close().
	ErrArchiveHLSClosed = errors.New("archive HLS manager is closed")

	// ErrFFmpegStartFailed is returned when spawning the ffmpeg remux process fails
	// without leaking signed stream URLs in the error string.
	ErrFFmpegStartFailed = errors.New("failed to start archive remuxer")
)

// Process represents a running ffmpeg remux process.
type Process interface {
	Wait() error
	Kill() error
}

// ProcessRunner abstracts launching an ffmpeg process so unit tests do not depend on host ffmpeg.
type ProcessRunner interface {
	Start(ctx context.Context, binary string, args []string) (Process, error)
}

type execProcessRunner struct{}

type execProcess struct {
	cmd      *exec.Cmd
	waitOnce sync.Once
	waitErr  error
}

func (execProcessRunner) Start(ctx context.Context, binary string, args []string) (Process, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &execProcess{cmd: cmd}, nil
}

func (p *execProcess) Wait() error {
	p.waitOnce.Do(func() {
		p.waitErr = p.cmd.Wait()
	})
	return p.waitErr
}

func (p *execProcess) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return nil
	}
	err := p.cmd.Process.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}

// BuildFFmpegArgs constructs the ffmpeg argument list for remuxing an FLV archive
// stream into an HLS EVENT playlist (index.m3u8 + seg_%05d.ts) in outDir.
// Video is copied without re-encoding; optional audio is transcoded to AAC.
func BuildFFmpegArgs(streamURL, outDir string) []string {
	playlistPath := filepath.Join(outDir, HLSPlaylistFileName)
	segmentPattern := filepath.Join(outDir, "seg_%05d.ts")
	return []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-i", streamURL,
		"-map", "0:v:0",
		"-map", "0:a?",
		"-c:v", "copy",
		"-c:a", "aac",
		"-ar", "44100",
		"-ac", "1",
		"-f", "hls",
		"-hls_time", "2",
		"-hls_list_size", "0",
		"-hls_playlist_type", "event",
		"-hls_flags", "independent_segments+temp_file",
		"-hls_segment_filename", segmentPattern,
		playlistPath,
	}
}

// IsValidHLSFileName reports whether name is a safe single-segment HLS filename
// (rejecting empty names, leading dots, "..", "/", "\", and any characters outside
// [A-Za-z0-9._-]).
func IsValidHLSFileName(name string) bool {
	if name == "" || name[0] == '.' {
		return false
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '.' && c != '-' && c != '_' {
			return false
		}
	}
	return strings.HasSuffix(name, ".m3u8") || strings.HasSuffix(name, ".ts")
}

// ArchiveHLSOptions configures an ArchiveHLS session manager.
type ArchiveHLSOptions struct {
	FFmpegBinary  string
	Runner        ProcessRunner
	TempBaseDir   string
	IdleTimeout   time.Duration
	MaxLifetime   time.Duration
	MaxSessions   int
	SweepInterval time.Duration
	Now           func() time.Time
	Logger        Logger
}

type hlsSession struct {
	id         string
	dir        string
	proc       Process
	cancel     context.CancelFunc
	done       chan struct{}
	createdAt  time.Time
	lastAccess time.Time
}

// ArchiveHLS manages on-demand ffmpeg FLV-to-HLS archive remux sessions, each
// isolated in its own temporary directory with idle expiry and full teardown on Close.
type ArchiveHLS struct {
	ffmpegBinary  string
	runner        ProcessRunner
	tempBaseDir   string
	idleTimeout   time.Duration
	maxLifetime   time.Duration
	maxSessions   int
	sweepInterval time.Duration
	now           func() time.Time
	logger        Logger

	rootCtx    context.Context
	rootCancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	sessions  map[string]*hlsSession
	stopSweep chan struct{}
	sweepWG   sync.WaitGroup
	stopWG    sync.WaitGroup
}

// NewArchiveHLS creates an ArchiveHLS session manager and starts its idle TTL sweeper.
func NewArchiveHLS(opts ArchiveHLSOptions) *ArchiveHLS {
	binary := strings.TrimSpace(opts.FFmpegBinary)
	if binary == "" {
		binary = DefaultFFmpegBinary
	}

	runner := opts.Runner
	if runner == nil {
		runner = execProcessRunner{}
	}

	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultHLSIdleTimeout
	}

	maxLifetime := opts.MaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = DefaultHLSMaxLifetime
	}

	maxSessions := opts.MaxSessions
	if maxSessions <= 0 {
		maxSessions = DefaultHLSMaxSessions
	}

	sweepInterval := opts.SweepInterval
	if sweepInterval <= 0 {
		sweepInterval = DefaultHLSSweepInterval
	}

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	rootCtx, rootCancel := context.WithCancel(context.Background())

	m := &ArchiveHLS{
		ffmpegBinary:  binary,
		runner:        runner,
		tempBaseDir:   opts.TempBaseDir,
		idleTimeout:   idleTimeout,
		maxLifetime:   maxLifetime,
		maxSessions:   maxSessions,
		sweepInterval: sweepInterval,
		now:           nowFn,
		logger:        opts.Logger,
		rootCtx:       rootCtx,
		rootCancel:    rootCancel,
		sessions:      make(map[string]*hlsSession),
		stopSweep:     make(chan struct{}),
	}

	m.sweepWG.Add(1)
	go m.sweepLoop()

	return m
}

func (m *ArchiveHLS) sweepLoop() {
	defer m.sweepWG.Done()
	ticker := time.NewTicker(m.sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopSweep:
			return
		case <-ticker.C:
			m.SweepExpired()
		}
	}
}

// StartSession creates an isolated temp directory, starts an ffmpeg FLV→HLS
// remux process for streamURL, and returns the opaque sessionID.
// streamURL is never logged or exposed in returned errors.
func (m *ArchiveHLS) StartSession(ctx context.Context, streamURL string) (string, error) {
	if strings.TrimSpace(streamURL) == "" {
		return "", ErrInvalidStreamURL
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", ErrArchiveHLSClosed
	}
	m.mu.Unlock()

	sessionID, err := generateSessionID()
	if err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp(m.tempBaseDir, "domru-hls-*")
	if err != nil {
		return "", err
	}

	sessCtx, sessCancel := context.WithCancel(m.rootCtx)
	args := BuildFFmpegArgs(streamURL, dir)
	proc, err := m.runner.Start(sessCtx, m.ffmpegBinary, args)
	if err != nil {
		sessCancel()
		_ = os.RemoveAll(dir)
		m.debugf("archive hls: failed to start ffmpeg for session=%s (%T)", sessionID, err)
		return "", ErrFFmpegStartFailed
	}

	now := m.now()
	sess := &hlsSession{
		id:         sessionID,
		dir:        dir,
		proc:       proc,
		cancel:     sessCancel,
		done:       make(chan struct{}),
		createdAt:  now,
		lastAccess: now,
	}

	// Reap the process asynchronously when it exits so StopSession/Close can wait cleanly.
	go func() {
		defer close(sess.done)
		_ = proc.Wait()
	}()

	var toEvict []*hlsSession
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = m.teardownSession(sess)
		return "", ErrArchiveHLSClosed
	}

	// Evict expired sessions first, then LRU sessions if at capacity.
	for id, existing := range m.sessions {
		if m.isExpiredLocked(existing, now) {
			delete(m.sessions, id)
			m.stopWG.Add(1)
			toEvict = append(toEvict, existing)
		}
	}
	for len(m.sessions) >= m.maxSessions {
		var oldestID string
		var oldest *hlsSession
		for id, existing := range m.sessions {
			if oldest == nil || existing.lastAccess.Before(oldest.lastAccess) {
				oldestID = id
				oldest = existing
			}
		}
		if oldest == nil {
			break
		}
		delete(m.sessions, oldestID)
		m.stopWG.Add(1)
		toEvict = append(toEvict, oldest)
	}

	m.sessions[sessionID] = sess
	m.mu.Unlock()

	for _, evicted := range toEvict {
		go func(s *hlsSession) {
			defer m.stopWG.Done()
			_ = m.teardownSession(s)
		}(evicted)
	}

	return sessionID, nil
}

// ServeFile serves an HLS playlist (.m3u8) or MPEG-TS segment (.ts) from the
// session's isolated directory, updating last-access timestamp and rejecting
// unsafe filenames.
func (m *ArchiveHLS) ServeFile(w http.ResponseWriter, r *http.Request, sessionID, fileName string) {
	if !IsValidHLSFileName(fileName) {
		writeJSONError(w, http.StatusBadRequest, "Invalid HLS filename")
		return
	}

	now := m.now()
	var (
		dir     string
		expired *hlsSession
	)

	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if ok {
		if m.isExpiredLocked(sess, now) {
			delete(m.sessions, sessionID)
			m.stopWG.Add(1)
			expired = sess
			ok = false
		} else {
			sess.lastAccess = now
			dir = sess.dir
		}
	}
	m.mu.Unlock()

	if expired != nil {
		defer m.stopWG.Done()
		_ = m.teardownSession(expired)
	}

	if !ok {
		writeJSONError(w, http.StatusNotFound, "Archive HLS session not found")
		return
	}

	cleanDir := filepath.Clean(dir)
	fullPath := filepath.Join(cleanDir, fileName)
	if filepath.Dir(fullPath) != cleanDir || filepath.Base(fullPath) != fileName {
		writeJSONError(w, http.StatusBadRequest, "Invalid HLS filename")
		return
	}

	data, err := os.ReadFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			writeJSONError(w, http.StatusNotFound, "HLS file not ready")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "Failed to read HLS file")
		return
	}

	contentType := "video/mp2t"
	if strings.HasSuffix(fileName, ".m3u8") {
		contentType = "application/vnd.apple.mpegurl"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(data)
}

// StopSession terminates a single session's ffmpeg process and deletes its temp directory.
// Returns true if the session existed and was stopped.
func (m *ArchiveHLS) StopSession(sessionID string) bool {
	m.mu.Lock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return false
	}
	delete(m.sessions, sessionID)
	m.stopWG.Add(1)
	m.mu.Unlock()

	defer m.stopWG.Done()
	_ = m.teardownSession(sess)
	return true
}

// SweepExpired stops and cleans up all sessions whose idle timeout or max lifetime
// has elapsed. Returns the number of expired sessions removed.
func (m *ArchiveHLS) SweepExpired() int {
	now := m.now()
	var expired []*hlsSession

	m.mu.Lock()
	for id, sess := range m.sessions {
		if m.isExpiredLocked(sess, now) {
			delete(m.sessions, id)
			m.stopWG.Add(1)
			expired = append(expired, sess)
		}
	}
	m.mu.Unlock()

	for _, sess := range expired {
		_ = m.teardownSession(sess)
		m.stopWG.Done()
	}
	return len(expired)
}

// Close stops the background sweeper, kills all active ffmpeg processes, and
// removes all session temporary directories. Safe to call multiple times.
func (m *ArchiveHLS) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		m.sweepWG.Wait()
		m.stopWG.Wait()
		return nil
	}
	m.closed = true
	close(m.stopSweep)

	remaining := make([]*hlsSession, 0, len(m.sessions))
	for id, sess := range m.sessions {
		delete(m.sessions, id)
		m.stopWG.Add(1)
		remaining = append(remaining, sess)
	}
	m.mu.Unlock()

	m.rootCancel()
	m.sweepWG.Wait()

	var errs []error
	for _, sess := range remaining {
		if err := m.teardownSession(sess); err != nil {
			errs = append(errs, err)
		}
		m.stopWG.Done()
	}

	m.stopWG.Wait()
	return errors.Join(errs...)
}

// ActiveSessions returns the count of currently registered HLS sessions.
func (m *ArchiveHLS) ActiveSessions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// SessionDir returns the isolated temp directory path for sessionID if active.
func (m *ArchiveHLS) SessionDir(sessionID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		return "", false
	}
	return sess.dir, true
}

func (m *ArchiveHLS) isExpiredLocked(sess *hlsSession, now time.Time) bool {
	if now.Sub(sess.lastAccess) > m.idleTimeout {
		return true
	}
	if now.Sub(sess.createdAt) > m.maxLifetime {
		return true
	}
	return false
}

func (m *ArchiveHLS) teardownSession(sess *hlsSession) error {
	sess.cancel()
	_ = sess.proc.Kill()
	<-sess.done
	return os.RemoveAll(sess.dir)
}

func (m *ArchiveHLS) debugf(format string, args ...any) {
	if m.logger != nil {
		m.logger.Debugf(format, args...)
	}
}

func generateSessionID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}
