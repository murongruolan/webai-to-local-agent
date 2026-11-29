package core

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Logger struct {
	logDir   string
	mu       sync.Mutex
	ring     []string
	maxRing  int
	logCh    chan string
	onAppend func(line string)
}

func NewLogger(logDir string) *Logger {
	l := &Logger{
		logDir:  logDir,
		maxRing: 300,
		logCh:   make(chan string, 4096),
	}
	go l.worker()
	go l.cleanOldLogs()
	return l
}

func (l *Logger) SetHook(fn func(line string)) {
	l.mu.Lock()
	l.onAppend = fn
	l.mu.Unlock()
}

func (l *Logger) FileOnly(line string) {
	select {
	case l.logCh <- line + "\n":
	default:
	}
}

func (l *Logger) Logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	now := time.Now()
	full := now.Format("2006-01-02 15:04:05.000") + " " + msg
	short := now.Format("15:04:05") + " " + msg

	l.mu.Lock()
	l.ring = append(l.ring, short)
	if len(l.ring) > l.maxRing {
		l.ring = l.ring[len(l.ring)-l.maxRing:]
	}
	hook := l.onAppend
	l.mu.Unlock()

	fmt.Println(full)
	l.FileOnly(full)
	if hook != nil {
		hook(short)
	}
}

func (l *Logger) Recent() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.ring))
	copy(out, l.ring)
	return out
}

func (l *Logger) worker() {
	for line := range l.logCh {
		l.writeLine(line)
	}
}

func (l *Logger) writeLine(line string) {
	defer func() { _ = recover() }()
	if l.logDir == "" {
		return
	}
	_ = os.MkdirAll(l.logDir, 0o755)
	base := "bridge-" + time.Now().Format("20060102")
	p := filepath.Join(l.logDir, base+".log")
	if fi, err := os.Stat(p); err == nil && fi.Size() > 20*1024*1024 {
		for n := 1; n < 100; n++ {
			np := filepath.Join(l.logDir, fmt.Sprintf("%s-%d.log", base, n))
			if fi2, err2 := os.Stat(np); err2 != nil || fi2.Size() <= 20*1024*1024 {
				p = np
				break
			}
		}
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func (l *Logger) cleanOldLogs() {
	defer func() { _ = recover() }()
	if l.logDir == "" {
		return
	}
	entries, err := os.ReadDir(l.logDir)
	if err != nil {
		return
	}
	cutoff := time.Now().AddDate(0, 0, -7)
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "bridge-") || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		if fi, err := e.Info(); err == nil && fi.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(l.logDir, e.Name()))
		}
	}
}
