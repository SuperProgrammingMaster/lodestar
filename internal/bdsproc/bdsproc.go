// Package bdsproc runs bedrock_server.exe as a child process: its console goes to a log file (with a time
// on each line) and to the caller, lines typed into the gateway's window are passed to it, and Stop sends
// "stop" so the world is saved before it exits.
package bdsproc

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Server is a running BDS.
type Server struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	mu   sync.Mutex
	done chan struct{}
	err  error
	log  *slog.Logger

	ready   chan struct{}
	once    sync.Once
	tail    []string
	onLines []func(string)
}

// OnLine registers a function called (on the reader goroutine) with every console line BDS prints.
func (s *Server) OnLine(f func(line string)) {
	if f == nil {
		return
	}
	s.mu.Lock()
	s.onLines = append(s.onLines, f)
	s.mu.Unlock()
}

// Start launches dir/bedrock_server.exe. Console lines are written to logFile (if not empty) and, when
// echo is not nil, to echo.
func Start(dir, logFile string, echo io.Writer, log *slog.Logger) (*Server, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	exe := filepath.Join(dir, "bedrock_server.exe")
	if _, err := os.Stat(exe); err != nil {
		return nil, fmt.Errorf("no BDS at %s (run scripts\\setup-bds.ps1): %w", exe, err)
	}
	cmd := exec.Command(exe)
	cmd.Dir = dir
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = cmd.Stdout
	prepare(cmd)
	var lf *os.File
	if logFile != "" {
		_ = os.MkdirAll(filepath.Dir(logFile), 0o755)
		if lf, err = os.OpenFile(logFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err != nil {
			return nil, err
		}
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	bindToJob(cmd)
	s := &Server{cmd: cmd, in: in, done: make(chan struct{}), ready: make(chan struct{}), log: log}
	go func() {
		sc := bufio.NewScanner(out)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			stamp := time.Now().Format("2006-01-02 15:04:05")
			if lf != nil {
				fmt.Fprintf(lf, "%s %s\n", stamp, line)
			}
			if echo != nil {
				fmt.Fprintf(echo, "[BDS] %s\n", line)
			}
			s.mu.Lock()
			s.tail = append(s.tail, line)
			if len(s.tail) > 200 {
				s.tail = s.tail[len(s.tail)-200:]
			}
			hooks := make([]func(string), len(s.onLines))
			copy(hooks, s.onLines)
			s.mu.Unlock()
			for _, hook := range hooks {
				hook(line)
			}
			if strings.Contains(line, "Server started") {
				s.once.Do(func() { close(s.ready) })
			}
		}
	}()
	go func() {
		s.err = cmd.Wait()
		if lf != nil {
			_ = lf.Close()
		}
		close(s.done)
	}()
	return s, nil
}

// WaitReady waits until BDS prints "Server started".
func (s *Server) WaitReady(ctx context.Context, timeout time.Duration) error {
	select {
	case <-s.ready:
		return nil
	case <-s.done:
		return fmt.Errorf("BDS exited during start-up: %v (last lines: %s)", s.err, strings.Join(s.Tail(8), " | "))
	case <-time.After(timeout):
		return fmt.Errorf("BDS did not finish starting within %v", timeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Tail returns the last n console lines.
func (s *Server) Tail(n int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > len(s.tail) {
		n = len(s.tail)
	}
	return append([]string(nil), s.tail[len(s.tail)-n:]...)
}

// Command types a console command into BDS.
func (s *Server) Command(line string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := io.WriteString(s.in, strings.TrimSpace(line)+"\n")
	return err
}

// Done is closed when BDS exits.
func (s *Server) Done() <-chan struct{} { return s.done }

// Stop saves and stops BDS ("stop"), killing it if it does not exit within 30 s.
func (s *Server) Stop() {
	select {
	case <-s.done:
		return
	default:
	}
	_ = s.Command("stop")
	select {
	case <-s.done:
	case <-time.After(30 * time.Second):
		if s.log != nil {
			s.log.Warn("BDS did not stop within 30 s, killing it")
		}
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

// PassConsole copies lines typed into r (the gateway window) to BDS until r ends. Lines starting with
// "/" lose the slash. It returns when ctx ends.
func (s *Server) PassConsole(ctx context.Context, r io.Reader) {
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case l, ok := <-lines:
			if !ok {
				return
			}
			l = strings.TrimPrefix(strings.TrimSpace(l), "/")
			if l == "" {
				continue
			}
			if l == "stop" {
				if s.log != nil {
					s.log.Info("type Ctrl+C in this window to stop the gateway and BDS together")
				}
			}
			_ = s.Command(l)
		}
	}
}
