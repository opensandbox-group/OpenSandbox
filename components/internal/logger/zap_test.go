// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package logger

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func TestFileRotationAcrossLogRoutes(t *testing.T) {
	const helper = "write-rotation-fixture"
	if flag.Arg(0) == helper {
		paths := []string{"events.log"}
		if flag.Arg(1) == "duplicate" {
			paths = append(paths, paths[0])
		}
		// A failing extra core makes Zap emit real internal diagnostics for
		// the two warnings without changing the ordinary file output.
		r, w := io.Pipe()
		_ = r.Close()
		defer w.Close()
		failWarn := zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(w), zap.WarnLevel)
		l, err := NewWithExtraCores(Config{OutputPaths: paths, Rotate: &RotateConfig{MaxSize: 1}}, failWarn)
		if err != nil {
			t.Fatal(err)
		}
		l.Warnf("before rotation") // Open both routes before the file is renamed.
		payload := strings.Repeat("x", 600<<10)
		for range 2 / len(paths) {
			l.Infof("large record: %s", payload)
		}
		l.Warnf("after rotation")
		return
	}

	for i, name := range []string{"single", "duplicate"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// The logger has no Close API. Let its process release the files
			// before inspecting them and removing the temporary directory.
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFileRotationAcrossLogRoutes$", "--", helper, name)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("write fixture: %v\n%s", err, out)
			}
			backups, err := filepath.Glob(filepath.Join(dir, "events-*.log"))
			if err != nil || len(backups) != 1 {
				t.Fatalf("expected one rotation, got %v (err=%v)", backups, err)
			}
			for _, path := range []string{backups[0], filepath.Join(dir, "events.log")} {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if n := bytes.Count(data, []byte("large record:")); n != 1 {
					t.Errorf("%s: got %d large records, want 1", filepath.Base(path), n)
				}
				if n := bytes.Count(data, []byte(io.ErrClosedPipe.Error())); n != i+1 {
					t.Errorf("%s: got %d internal diagnostics, want %d", filepath.Base(path), n, i+1)
				}
			}
		})
	}
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time                         { return c.now }
func (c fixedClock) NewTicker(d time.Duration) *time.Ticker { return time.NewTicker(d) }

type countingMarshaler struct {
	calls atomic.Int64
	value string
}

func (m *countingMarshaler) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	m.calls.Add(1)
	enc.AddString("v", m.value)
	return nil
}

type probeCore struct {
	level       zapcore.Level
	rejectCheck bool
	writes      atomic.Int64
}

func (c *probeCore) Enabled(lvl zapcore.Level) bool             { return lvl >= c.level }
func (c *probeCore) With([]zapcore.Field) zapcore.Core          { return c }
func (c *probeCore) Sync() error                                { return nil }
func (c *probeCore) Write(zapcore.Entry, []zapcore.Field) error { c.writes.Add(1); return nil }
func (c *probeCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if !c.rejectCheck && c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}
func noErr(t *testing.T, err error) {
	if err != nil {
		t.Fatal(err)
	}
}
func readLines(t *testing.T, path string) []string {
	raw, err := os.ReadFile(path)
	noErr(t, err)
	return strings.FieldsFunc(strings.TrimSpace(string(raw)), func(r rune) bool { return r == '\n' })
}
func parseJSON(t *testing.T, line string) map[string]any {
	var obj map[string]any
	noErr(t, json.Unmarshal([]byte(line), &obj))
	return obj
}
func newBrokenWarnCore(t *testing.T) zapcore.Core {
	r, w := io.Pipe()
	_ = r.Close()
	t.Cleanup(func() { _ = w.Close() })
	return zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(w), zap.WarnLevel)
}
func newTestLog(t *testing.T, cfg Config, extra ...zapcore.Core) Logger {
	l, err := NewWithExtraCores(cfg, extra...)
	noErr(t, err)
	return l
}
func TestUnsampledLogging(t *testing.T) {
	if flag.Arg(0) != "unsampled-fixture" {
		// Run file-backed sinks in a subprocess so descriptors close before t.TempDir() cleanup.
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestUnsampledLogging$", "--", "unsampled-fixture")
		cmd.Dir = t.TempDir()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("unsampled fixture: %v\n%s", err, out)
		}
		return
	}
	defaultClock = fixedClock{now: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)}
	devNull := []string{os.DevNull}
	sampled := newTestLog(t, Config{Level: "info", OutputPaths: []string{"s.log"}})
	audit := Unsampled(newTestLog(t, Config{Level: "info", OutputPaths: []string{"u.log"}}).With(Field{Key: "sandbox_id", Value: "sbx-1"}).Named("opensandbox.egress"), nil)
	for i := range 201 {
		sampled.With(Field{Key: "seq", Value: i}).Infof("egress blocked IP")
		audit.With(Field{Key: "dst_port", Value: 1000 + i}).Infof("egress blocked IP")
	}
	_, _ = sampled.Sync(), audit.Sync()
	if lines := readLines(t, "u.log"); !InfoEnabled(audit) || len(readLines(t, "s.log")) != 101 || len(lines) != 201 || parseJSON(t, lines[0])["sandbox_id"] != "sbx-1" || parseJSON(t, lines[0])["logger"] != "opensandbox.egress" {
		t.Fatalf("unexpected sampled/unsampled output: sampled=%d unsampled=%d", len(readLines(t, "s.log")), len(lines))
	}
	base, m, tags := newTestLog(t, Config{Level: "info", OutputPaths: []string{"snap.log"}}), &countingMarshaler{value: "before"}, []string{"before"}
	prebound := base.With(Field{Key: "obj", Value: m}, Field{Key: "tags", Value: tags}).Named("opensandbox.egress")
	m.value, tags[0] = "after", "after"
	Unsampled(prebound, nil).Named("drop").With(Field{Key: "seq", Value: 1}).Infof("egress blocked IP")
	_ = base.Sync()
	if lines := readLines(t, "snap.log"); m.calls.Load() != 1 || len(lines) != 1 || parseJSON(t, lines[0])["logger"] != "opensandbox.egress.drop" || parseJSON(t, lines[0])["obj"].(map[string]any)["v"] != "before" || len(parseJSON(t, lines[0])["tags"].([]any)) != 1 || parseJSON(t, lines[0])["tags"].([]any)[0] != "before" {
		t.Fatalf("unexpected eager snapshot: calls=%d len=%d lines=%v", m.calls.Load(), len(lines), lines)
	}
	reject, permissive := &probeCore{level: zapcore.DebugLevel, rejectCheck: true}, &probeCore{level: zapcore.InfoLevel}
	var errs, writeErrs, hook1, hook2, fanErrs atomic.Int64
	auditPerm := Unsampled(newTestLog(t, Config{Level: "warn", OutputPaths: []string{"w.log"}, ErrorOutputPaths: devNull}, permissive), func(error) { errs.Add(1) })
	for _, l := range []Logger{Unsampled(newTestLog(t, Config{Level: "info", OutputPaths: []string{"o.log"}, ErrorOutputPaths: devNull}, reject), func(error) {}), auditPerm, Unsampled(newTestLog(t, Config{Level: "info", OutputPaths: []string{"i.log"}, ErrorOutputPaths: devNull}, newBrokenWarnCore(t)), func(error) { errs.Add(1) })} {
		l.With(Field{Key: "k", Value: "v"}).Infof("info line")
		l.Warnf("warn line")
		_ = l.Sync()
	}
	if wLines := readLines(t, "w.log"); reject.writes.Load() != 0 || !InfoEnabled(auditPerm) || InfoEnabled(Unsampled(newTestLog(t, Config{Level: "warn", OutputPaths: []string{"wo.log"}, ErrorOutputPaths: devNull}), nil)) || permissive.writes.Load() != 2 || errs.Load() != 0 || len(wLines) != 1 || !strings.Contains(wLines[0], "warn line") || len(readLines(t, "i.log")) != 2 {
		t.Fatalf("unexpected extra-core behavior: reject=%d perm=%d errs=%d warnLines=%v", reject.writes.Load(), permissive.writes.Load(), errs.Load(), wLines)
	}
	rotLog := newTestLog(t, Config{Level: "info", OutputPaths: []string{"events.log"}, Rotate: &RotateConfig{MaxSize: 1, MaxBackups: 3}})
	rotAudit, payload := Unsampled(rotLog, nil), strings.Repeat("x", 600<<10)
	rotLog.Infof("sampled-before: %s", payload)
	rotAudit.Infof("unsampled-triggers-rotate: %s", payload)
	rotLog.Infof("sampled-after")
	rotAudit.Infof("unsampled-after")
	_, _ = rotLog.Sync(), rotAudit.Sync()
	backups, err := filepath.Glob("events-*.log")
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %v (%v)", backups, err)
	}
	bLines, aLines := readLines(t, backups[0]), readLines(t, "events.log")
	if b, a := strings.Join(bLines, "\n"), strings.Join(aLines, "\n"); !strings.Contains(b, "sampled-before:") || !strings.Contains(a, "unsampled-triggers-rotate:") || !strings.Contains(a, "sampled-after") || !strings.Contains(a, "unsampled-after") {
		t.Fatalf("mixed-route records did not rotate together cleanly")
	}
	for _, line := range append(bLines, aLines...) {
		parseJSON(t, line)
	}
	t.Setenv(envLogOutput, " , , ")
	r, w, err := os.Pipe()
	noErr(t, err)
	priorStdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = priorStdout }()
	auditPipe := Unsampled(newTestLog(t, Config{Level: "warn"}, newBrokenWarnCore(t)), func(error) { writeErrs.Add(1) })
	auditPipe.Infof("filtered-below-warn")
	auditPipe.Warnf("visible-on-stdout")
	_ = w.Close()
	out, err := io.ReadAll(r)
	_ = r.Close()
	ts, _ := parseJSON(t, strings.Split(strings.TrimSpace(string(out)), "\n")[0])["ts"].(string)
	_, tsErr := time.Parse("2006-01-02T15:04:05.000Z0700", ts)
	auditPipe.Warnf("fails-closed-stdout")
	os.Stdout = priorStdout
	if err != nil || tsErr != nil || writeErrs.Load() != 1 || strings.Contains(string(out), "filtered-below-warn") || !strings.Contains(string(out), io.ErrClosedPipe.Error()) {
		t.Fatalf("unexpected stdout fallback/hook: err=%v tsErr=%v writeErrs=%d out=%q", err, tsErr, writeErrs.Load(), string(out))
	}
	t.Setenv(envLogOutput, "")
	if _, err := os.Stat("/dev/full"); err != nil {
		return
	}
	l := newTestLog(t, Config{Level: "info", OutputPaths: []string{"/dev/full"}, ErrorOutputPaths: devNull})
	audit2 := Unsampled(Unsampled(l, func(error) { hook1.Add(1) }), func(error) { hook2.Add(1) })
	l.Infof("diagnostic line")
	auditFan := Unsampled(newTestLog(t, Config{Level: "info", OutputPaths: []string{"good.log", "/dev/full"}, ErrorOutputPaths: devNull}), func(error) { fanErrs.Add(1) })
	for i := range 10 {
		if i < 5 {
			audit2.With(Field{Key: "seq", Value: i}).Infof("egress blocked IP")
		}
		auditFan.With(Field{Key: "seq", Value: i}).Infof("egress blocked IP")
	}
	_ = auditFan.Sync()
	if hook1.Load() != 0 || hook2.Load() != 5 || len(readLines(t, "good.log")) != 10 || fanErrs.Load() != 10 {
		t.Fatalf("unexpected hook/fanout counts: hook1=%d hook2=%d good=%d fanErrs=%d", hook1.Load(), hook2.Load(), len(readLines(t, "good.log")), fanErrs.Load())
	}
}
