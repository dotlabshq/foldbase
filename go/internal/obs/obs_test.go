package obs

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

func TestSetupLevelsAndFormats(t *testing.T) {
	prev := slog.Default()
	defer slog.SetDefault(prev)
	emit := func() {
		slog.Debug("d")
		Infof("i %d", 1)
		Warnf("w")
		Errorf("e")
	}
	for level, want := range map[string][]string{
		"error": {"e"}, "warn": {"w", "e"}, "info": {"i 1", "w", "e"}, "": {"i 1", "w", "e"}, "debug": {"d", "i 1", "w", "e"},
	} {
		var buf bytes.Buffer
		if note := Setup(&buf, level, "text"); note != "" {
			t.Errorf("level %q: note %q", level, note)
		}
		emit()
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != len(want) {
			t.Errorf("level %q: %d lines, want %d: %q", level, len(lines), len(want), buf.String())
			continue
		}
		for i, msg := range want {
			if !strings.Contains(lines[i], `msg="`+msg+`"`) && !strings.Contains(lines[i], "msg="+msg) {
				t.Errorf("level %q line %d: %q, want msg %q", level, i, lines[i], msg)
			}
			if !regexp.MustCompile(`^time=\d{4}-\d\d-\d\dT[\d:.]+Z level=`).MatchString(lines[i]) {
				t.Errorf("not a logfmt line: %q", lines[i])
			}
		}
	}
	var buf bytes.Buffer
	Setup(&buf, "info", "json")
	Infof("hello")
	if !regexp.MustCompile(`^\{"time":"[^"]+Z",`).MatchString(buf.String()) || !strings.Contains(buf.String(), `"level":"INFO","msg":"hello"`) {
		t.Errorf("json line: %q", buf.String())
	}
	buf.Reset()
	if note := Setup(&buf, "loud", "xml"); !strings.Contains(note, "LOG_LEVEL") || !strings.Contains(note, "LOG_FORMAT") {
		t.Errorf("unknown values were not reported: %q", note)
	}
	Infof("still works")
	if !strings.Contains(buf.String(), "still works") {
		t.Error("unknown values broke logging")
	}
}

func TestHistogramIsCumulative(t *testing.T) {
	h := &Histogram{name: "x_seconds", labels: []string{"route"}, bounds: []float64{0.1, 1},
		rows: map[string]*histRow{}, order: map[string][]string{}}
	for _, v := range []float64{0.05, 0.5, 0.5, 30} {
		h.Observe(v, `a"b`)
	}
	var buf bytes.Buffer
	h.write(&buf)
	for _, want := range []string{
		`x_seconds_bucket{route="a\"b",le="0.1"} 1`, `x_seconds_bucket{route="a\"b",le="1"} 3`,
		`x_seconds_bucket{route="a\"b",le="+Inf"} 4`, `x_seconds_count{route="a\"b"} 4`, `x_seconds_sum{route="a\"b"} 31.05`,
	} {
		if !strings.Contains(buf.String(), want+"\n") {
			t.Errorf("missing %q in:\n%s", want, buf.String())
		}
	}
}
