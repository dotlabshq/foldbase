// Package obs is what foldbase tells its operator: leveled, structured log
// lines and the counters behind GET /metrics. No dependency beyond the
// standard library; attribute and metric names follow OpenTelemetry's
// semantic conventions so an OpenTelemetry SDK can take over later without
// renaming anything a dashboard reads.
package obs

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
)

// Setup routes every log line to w as one structured record per line.
//
// level: error | warn | info | debug. Each level includes the ones before it:
//
//	error  failures: a 5xx, a panic, a fold or sweep that failed, a refused boot
//	warn   + what healed itself: a skipped event, a retried lock, a deprecated setting
//	info   + lifecycle: boot, shutdown, rebuilds (the default)
//	debug  + one line per request
//
// format: text (logfmt, the default) | json.
//
// An unknown value falls back to the default and is reported in the returned
// note, which the caller logs once logging works.
func Setup(w io.Writer, level, format string) (note string) {
	lv := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "", "info":
	case "debug":
		lv = slog.LevelDebug
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		note = fmt.Sprintf("LOG_LEVEL %q is not error|warn|info|debug; using info", level)
	}
	opts := &slog.HandlerOptions{Level: lv, ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
		// Times in UTC (RFC 3339), whatever zone the host is in.
		if a.Key == slog.TimeKey && len(groups) == 0 && a.Value.Kind() == slog.KindTime {
			a.Value = slog.TimeValue(a.Value.Time().UTC())
		}
		return a
	}}
	var h slog.Handler
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "text":
		h = slog.NewTextHandler(w, opts)
	case "json":
		h = slog.NewJSONHandler(w, opts)
	default:
		h = slog.NewTextHandler(w, opts)
		if note != "" {
			note += "; "
		}
		note += fmt.Sprintf("LOG_FORMAT %q is not text|json; using text", format)
	}
	slog.SetDefault(slog.New(h))
	return note
}

// Errorf, Warnf and Infof write one line at that level. They go through the
// process's default logger, so a test can capture them.
func Errorf(format string, args ...any) { slog.Error(fmt.Sprintf(format, args...)) }
func Warnf(format string, args ...any)  { slog.Warn(fmt.Sprintf(format, args...)) }
func Infof(format string, args ...any)  { slog.Info(fmt.Sprintf(format, args...)) }

// Fatalf writes an error line and ends the process: a boot that cannot go on.
func Fatalf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
