// Package log provides simple, colored terminal logging for CLI tools.
// It supports leveled logging (Debug, Info, Success, Warn, Error),
// optional timestamps, and automatic color disablement when stdout/stderr
// are not TTYs or when NO_COLOR/LOG_NO_COLOR is set.
//
// Mirrors github.com/Drafteame/draft/internal/pkg/log (without PrintCode).
package log

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-isatty"
)

var (
	useColor     bool
	showTime     bool
	debugEnabled bool

	lblDebug   = lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true) // blue
	lblInfo    = lipgloss.NewStyle().Foreground(lipgloss.Color("12")).Bold(true) // blue
	lblSuccess = lipgloss.NewStyle().Foreground(lipgloss.Color("10")).Bold(true) // green
	lblWarn    = lipgloss.NewStyle().Foreground(lipgloss.Color("11")).Bold(true) // yellow
	lblError   = lipgloss.NewStyle().Foreground(lipgloss.Color("9")).Bold(true)  // red
)

func init() {
	// Detect TTY for both stdout and stderr
	stdoutTTY := isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd())
	stderrTTY := isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd())

	// Honor NO_COLOR / LOG_NO_COLOR
	noColor := strings.TrimSpace(strings.ToLower(os.Getenv("NO_COLOR"))) != "" ||
		strings.TrimSpace(strings.ToLower(os.Getenv("LOG_NO_COLOR"))) != ""

	useColor = (stdoutTTY || stderrTTY) && !noColor

	// Timestamp and debug config via env
	showTime = strings.TrimSpace(strings.ToLower(os.Getenv("LOG_TS"))) == "1" ||
		strings.TrimSpace(strings.ToLower(os.Getenv("LOG_TS"))) == "true"
	debugEnabled = strings.TrimSpace(strings.ToLower(os.Getenv("DEBUG"))) == "1" ||
		strings.TrimSpace(strings.ToLower(os.Getenv("DEBUG"))) == "true"

	if !useColor {
		// If color is disabled, reset styles to no-op
		lblDebug = lipgloss.NewStyle()
		lblInfo = lipgloss.NewStyle()
		lblSuccess = lipgloss.NewStyle()
		lblWarn = lipgloss.NewStyle()
		lblError = lipgloss.NewStyle()
	}
}

// Debug prints a debug-level message to stdout if DEBUG is enabled.
func Debug(args ...any) {
	if !debugEnabled {
		return
	}
	out(os.Stdout, "DEBUG", lblDebug, fmt.Sprint(args...))
}

// Debugf prints a formatted debug-level message to stdout if DEBUG is enabled.
func Debugf(format string, args ...any) {
	if !debugEnabled {
		return
	}
	out(os.Stdout, "DEBUG", lblDebug, fmt.Sprintf(format, args...))
}

// Info prints an info-level message to stdout.
func Info(args ...any) {
	out(os.Stdout, "INFO", lblInfo, fmt.Sprint(args...))
}

// Infof prints a formatted info-level message to stdout.
func Infof(format string, args ...any) {
	out(os.Stdout, "INFO", lblInfo, fmt.Sprintf(format, args...))
}

// Success prints a success-level message to stdout.
func Success(args ...any) {
	out(os.Stdout, "SUCCESS", lblSuccess, fmt.Sprint(args...))
}

// Successf prints a formatted success-level message to stdout.
func Successf(format string, args ...any) {
	out(os.Stdout, "SUCCESS", lblSuccess, fmt.Sprintf(format, args...))
}

// Warn prints a warning-level message to stdout.
func Warn(args ...any) {
	out(os.Stdout, "WARN", lblWarn, fmt.Sprint(args...))
}

// Warnf prints a formatted warning-level message to stdout.
func Warnf(format string, args ...any) {
	out(os.Stdout, "WARN", lblWarn, fmt.Sprintf(format, args...))
}

// Error prints an error-level message to stderr.
func Error(args ...any) {
	out(os.Stderr, "ERROR", lblError, fmt.Sprint(args...))
}

// Errorf prints a formatted error-level message to stderr.
func Errorf(format string, args ...any) {
	out(os.Stderr, "ERROR", lblError, fmt.Sprintf(format, args...))
}

var (
	exitMu    sync.Mutex
	exitHooks []func()
)

// AtExit registers f to run when the process closes: at RunAtExit, and before os.Exit in Exit, Exitf
// and Terminate. Each hook runs once.
func AtExit(f func()) {
	exitMu.Lock()
	defer exitMu.Unlock()
	exitHooks = append(exitHooks, f)
}

// RunAtExit runs the hooks of AtExit that have not run yet, in registration order.
func RunAtExit() {
	exitMu.Lock()
	hooks := exitHooks
	exitHooks = nil
	exitMu.Unlock()
	for _, f := range hooks {
		f()
	}
}

// Terminate runs the AtExit hooks and exits with the given code.
func Terminate(code int) {
	RunAtExit()
	os.Exit(code)
}

// Exitf prints a formatted error and exits with the given code.
func Exitf(code int, msg string, args ...any) {
	Errorf(msg, args...)
	Terminate(code)
}

// Exit prints an error and exits with the given code.
func Exit(code int, args ...any) {
	Error(args...)
	Terminate(code)
}

// lastWrite is when the latest line was written (UnixNano); LastWrite exposes it so a heartbeat knows whether the log has been silent.
var lastWrite atomic.Int64

// LastWrite is the time of the latest line any level wrote (zero: none yet).
func LastWrite() time.Time {
	n := lastWrite.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func out(w io.Writer, level string, levelStyle lipgloss.Style, message string) {
	lastWrite.Store(time.Now().UnixNano())
	label := levelStyle.Render("[" + level + "]")
	if showTime {
		ts := time.Now().Format(time.RFC3339)
		_, _ = fmt.Fprintf(w, "%s %s %s\n", ts, label, message)
		return
	}
	_, _ = fmt.Fprintf(w, "%s %s\n", label, message)
}
