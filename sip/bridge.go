package sip

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	// TSPacketSize is the fixed MPEG-TS packet length (188 bytes, sync byte 0x47).
	TSPacketSize = 188
	// DefaultBridgeKeepaliveGap triggers G.711 silence injection after 40ms without downlink audio.
	DefaultBridgeKeepaliveGap = 40 * time.Millisecond
	bridgeKeepaliveTick       = 20 * time.Millisecond
	bridgeReadChunkSize       = 4096
	bridgeClientWriteTimeout  = 2 * time.Second
	bridgeClientReqTimeout    = 5 * time.Second
	bridgeClientQueueCap      = 64
)

// Process abstracts an ffmpeg child process so AudioBridge can be unit-tested
// with deterministic in-memory pipes without spawning a real ffmpeg binary.
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	Wait() error
	Kill() error
}

// ProcessRunner launches an external process (defaulting to os/exec).
type ProcessRunner func(ctx context.Context, name string, args ...string) (Process, error)

type execProcess struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
}

func (p *execProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *execProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *execProcess) Wait() error           { return p.cmd.Wait() }
func (p *execProcess) Kill() error {
	if p.cmd.Process == nil {
		return nil
	}
	return p.cmd.Process.Kill()
}

// DefaultProcessRunner spawns a real OS subprocess via exec.CommandContext.
func DefaultProcessRunner(ctx context.Context, name string, args ...string) (Process, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	return &execProcess{
		cmd:    cmd,
		stdin:  stdin,
		stdout: stdout,
	}, nil
}

// DetectLANIP returns the primary outbound LAN IPv4 address reachable by go2rtc,
// falling back to "127.0.0.1" when offline or sandboxed.
func DetectLANIP() string {
	conn, err := net.DialTimeout("udp4", "8.8.8.8:80", 500*time.Millisecond)
	if err != nil {
		return "127.0.0.1"
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok && addr.IP != nil {
		return addr.IP.String()
	}
	return "127.0.0.1"
}

// FFmpegArgs returns the exact ffmpeg CLI arguments to transcode raw 8 kHz mono
// G.711 (mulaw/alaw) from stdin to MPEG-TS/AAC on stdout.
func FFmpegArgs(payloadType int) []string {
	codecFmt := "mulaw"
	if payloadType == PayloadTypePCMA {
		codecFmt = "alaw"
	}
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-f", codecFmt, "-ar", "8000", "-ac", "1", "-i", "pipe:0",
		"-c:a", "aac", "-f", "mpegts", "pipe:1",
	}
}

// BridgeOption customizes an AudioBridge.
type BridgeOption func(*AudioBridge)

// WithProcessRunner injects a custom ffmpeg process runner (primarily for tests).
func WithProcessRunner(runner ProcessRunner) BridgeOption {
	return func(b *AudioBridge) {
		if runner != nil {
			b.runner = runner
		}
	}
}

// WithKeepaliveGap overrides the silence-keepalive gap duration (default 40ms).
func WithKeepaliveGap(d time.Duration) BridgeOption {
	return func(b *AudioBridge) {
		if d > 0 {
			b.keepaliveGap = d
		}
	}
}

// WithListenAddr overrides the HTTP bind address (default "0.0.0.0:0").
func WithListenAddr(addr string) BridgeOption {
	return func(b *AudioBridge) {
		if addr != "" {
			b.listenAddr = addr
		}
	}
}

type bridgeClient struct {
	conn net.Conn
	ch   chan []byte
}

// AudioBridge transcodes G.711 downlink frames through ffmpeg into MPEG-TS/AAC
// and serves strictly 188-byte TS-packet-aligned chunks over a persistent HTTP
// listener that survives arbitrary consumer connects/disconnects/reconnects.
type AudioBridge struct {
	hostIP       string
	payloadType  int
	listenAddr   string
	keepaliveGap time.Duration
	runner       ProcessRunner
	silence      []byte

	mu        sync.Mutex
	started   bool
	stopped   bool
	port      int
	listener  net.Listener
	proc      Process
	cancel    context.CancelFunc
	clients   map[*bridgeClient]struct{}
	stdinMu   sync.Mutex
	lastWrite time.Time

	wg sync.WaitGroup
}

// NewAudioBridge creates an AudioBridge for hostIP (defaults to DetectLANIP() if empty)
// and G.711 payloadType (PayloadTypePCMU or PayloadTypePCMA).
func NewAudioBridge(hostIP string, payloadType int, opts ...BridgeOption) *AudioBridge {
	if hostIP == "" {
		hostIP = DetectLANIP()
	}
	if payloadType != PayloadTypePCMA {
		payloadType = PayloadTypePCMU
	}
	b := &AudioBridge{
		hostIP:       hostIP,
		payloadType:  payloadType,
		listenAddr:   "0.0.0.0:0",
		keepaliveGap: DefaultBridgeKeepaliveGap,
		runner:       DefaultProcessRunner,
		silence:      SilenceFrame(payloadType),
		clients:      make(map[*bridgeClient]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(b)
		}
	}
	return b
}

// Port returns the OS-assigned TCP port once Start has succeeded.
func (b *AudioBridge) Port() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.port
}

// Go2RTCSrc returns the HTTP MPEG-TS source URL ("http://<hostIP>:<port>") for go2rtc.
func (b *AudioBridge) Go2RTCSrc() string {
	b.mu.Lock()
	port := b.port
	host := b.hostIP
	b.mu.Unlock()
	return fmt.Sprintf("http://%s:%d", host, port)
}

// Start launches ffmpeg, binds the persistent HTTP listener on an OS-chosen port,
// and starts the broadcast and silence-keepalive goroutines.
func (b *AudioBridge) Start(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	b.mu.Lock()
	if b.started {
		b.mu.Unlock()
		return nil
	}
	if b.stopped {
		b.mu.Unlock()
		return errors.New("audio bridge already stopped")
	}

	runCtx, cancel := context.WithCancel(context.Background())
	proc, err := b.runner(runCtx, "ffmpeg", FFmpegArgs(b.payloadType)...)
	if err != nil {
		cancel()
		b.mu.Unlock()
		return fmt.Errorf("failed to start ffmpeg audio bridge: %w", err)
	}

	ln, err := net.Listen("tcp", b.listenAddr)
	if err != nil {
		cancel()
		_ = proc.Kill()
		_ = proc.Wait()
		b.mu.Unlock()
		return fmt.Errorf("failed to bind audio bridge HTTP listener: %w", err)
	}

	b.started = true
	b.cancel = cancel
	b.proc = proc
	b.listener = ln
	b.port = ln.Addr().(*net.TCPAddr).Port
	b.wg.Add(3)
	b.mu.Unlock()

	go b.acceptLoop(runCtx, ln)
	go b.broadcastLoop(runCtx, proc)
	go b.keepaliveLoop(runCtx)
	return nil
}

// FeedDownlink writes one G.711 downlink frame immediately to ffmpeg stdin.
func (b *AudioBridge) FeedDownlink(frame []byte) {
	if len(frame) == 0 {
		return
	}
	b.writeStdin(frame)
}

func (b *AudioBridge) writeStdin(frame []byte) {
	b.stdinMu.Lock()
	defer b.stdinMu.Unlock()

	b.mu.Lock()
	proc := b.proc
	stopped := b.stopped
	b.mu.Unlock()
	if stopped || proc == nil || proc.Stdin() == nil {
		return
	}
	if _, err := proc.Stdin().Write(frame); err == nil {
		b.lastWrite = time.Now()
	}
}

func (b *AudioBridge) acceptLoop(ctx context.Context, ln net.Listener) {
	defer b.wg.Done()
	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		b.wg.Add(1)
		go b.handleClient(ctx, conn)
	}
}

func (b *AudioBridge) handleClient(ctx context.Context, conn net.Conn) {
	defer b.wg.Done()
	defer conn.Close()

	// Drain HTTP request headers (tolerating short probes without full headers).
	_ = conn.SetReadDeadline(time.Now().Add(bridgeClientReqTimeout))
	reader := bufio.NewReaderSize(conn, 1024)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		if line == "\r\n" || line == "\n" || strings.TrimSpace(line) == "" {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})

	_ = conn.SetWriteDeadline(time.Now().Add(bridgeClientWriteTimeout))
	_, err := conn.Write([]byte(
		"HTTP/1.0 200 OK\r\n" +
			"Content-Type: video/mp2t\r\n" +
			"Connection: close\r\n\r\n",
	))
	if err != nil {
		return
	}

	client := &bridgeClient{
		conn: conn,
		ch:   make(chan []byte, bridgeClientQueueCap),
	}

	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return
	}
	b.clients[client] = struct{}{}
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.clients, client)
		b.mu.Unlock()
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-client.ch:
			if !ok {
				return
			}
			_ = conn.SetWriteDeadline(time.Now().Add(bridgeClientWriteTimeout))
			if _, err := conn.Write(chunk); err != nil {
				return
			}
		}
	}
}

func (b *AudioBridge) broadcastLoop(ctx context.Context, proc Process) {
	defer b.wg.Done()
	stdout := proc.Stdout()
	if stdout == nil {
		return
	}

	buf := make([]byte, bridgeReadChunkSize)
	var pending []byte
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			pending = append(pending, buf[:n]...)
			whole := len(pending) - (len(pending) % TSPacketSize)
			if whole > 0 {
				chunk := make([]byte, whole)
				copy(chunk, pending[:whole])
				rem := len(pending) - whole
				copy(pending[:rem], pending[whole:])
				pending = pending[:rem]
				b.fanoutChunk(chunk)
			}
		}
		if err != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		default:
		}
	}
}

func (b *AudioBridge) fanoutChunk(chunk []byte) {
	b.mu.Lock()
	clients := make([]*bridgeClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.mu.Unlock()

	for _, c := range clients {
		select {
		case c.ch <- chunk:
		default:
			// Slow/stalled consumer: disconnect it without blocking ffmpeg or other consumers.
			_ = c.conn.Close()
		}
	}
}

func (b *AudioBridge) keepaliveLoop(ctx context.Context) {
	defer b.wg.Done()
	ticker := time.NewTicker(bridgeKeepaliveTick)
	defer ticker.Stop()

	// Prime ffmpeg immediately on startup so PAT/PMT are emitted without waiting
	// for RTP latching.
	b.writeStdin(b.silence)

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			b.stdinMu.Lock()
			last := b.lastWrite
			b.stdinMu.Unlock()
			if last.IsZero() || time.Since(last) > b.keepaliveGap {
				b.writeStdin(b.silence)
			}
		}
	}
}

// Stop stops the HTTP listener, disconnects clients, terminates ffmpeg, and
// waits for all goroutines to exit. Idempotent.
func (b *AudioBridge) Stop() error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return nil
	}
	b.stopped = true
	cancel := b.cancel
	ln := b.listener
	proc := b.proc
	b.listener = nil
	b.proc = nil
	clients := make([]*bridgeClient, 0, len(b.clients))
	for c := range b.clients {
		clients = append(clients, c)
	}
	b.clients = make(map[*bridgeClient]struct{})
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
	for _, c := range clients {
		_ = c.conn.Close()
	}

	if proc != nil {
		b.stdinMu.Lock()
		if proc.Stdin() != nil {
			_ = proc.Stdin().Close()
		}
		b.stdinMu.Unlock()

		// Bounded watchdog in case the child ignores cancel/stdin EOF and keeps stdout open.
		stopKill := make(chan struct{})
		killDone := make(chan struct{})
		go func() {
			defer close(killDone)
			t := time.NewTimer(2 * time.Second)
			defer t.Stop()
			select {
			case <-stopKill:
			case <-t.C:
				_ = proc.Kill()
			}
		}()

		// Wait for broadcastLoop (and all bridge goroutines) to finish reading
		// stdout to EOF BEFORE calling proc.Wait(), per os/exec.Cmd.StdoutPipe().
		b.wg.Wait()
		close(stopKill)
		<-killDone

		waitDone := make(chan struct{})
		go func() {
			_ = proc.Wait()
			close(waitDone)
		}()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
			_ = proc.Kill()
			<-waitDone
		}
		return nil
	}

	b.wg.Wait()
	return nil
}
