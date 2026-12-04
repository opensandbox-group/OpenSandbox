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
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"gopkg.in/natefinch/lumberjack.v2"
)

const envLogOutput = "OPENSANDBOX_LOG_OUTPUT"

// defaultClock lets package tests drive zap's sampler deterministically.
var defaultClock zapcore.Clock = zapcore.DefaultClock

const (
	// DefaultRotateMaxSize is the default max size in megabytes before rotation.
	DefaultRotateMaxSize = 100
	// DefaultRotateMaxAge is the default max days to retain old log files.
	DefaultRotateMaxAge = 30
	// DefaultRotateMaxBackups is the default max old files to retain.
	DefaultRotateMaxBackups = 10
)

// RotateConfig controls log file rotation for file-based output paths.
type RotateConfig struct {
	// MaxSize is the maximum size in megabytes before rotation (default 100).
	MaxSize int
	// MaxAge is the maximum number of days to retain old log files (default 30).
	MaxAge int
	// MaxBackups is the maximum number of old log files to retain (default 10).
	MaxBackups int
	// Compress determines whether rotated files are gzip-compressed (default true).
	Compress bool
}

func (r *RotateConfig) applyDefaults() {
	if r.MaxSize <= 0 {
		r.MaxSize = DefaultRotateMaxSize
	}
	if r.MaxAge <= 0 {
		r.MaxAge = DefaultRotateMaxAge
	}
	if r.MaxBackups <= 0 {
		r.MaxBackups = DefaultRotateMaxBackups
	}
}

// Config is the minimal configuration to align execd/ingress defaults.
// - JSON encoding, ISO8601 time
// - Caller/stacktrace disabled
// - Stdout as default output
// - Level defaults to info
type Config struct {
	Level            string        // debug|info|warn|error|fatal (default: info)
	OutputPaths      []string      // default: stdout
	ErrorOutputPaths []string      // default: OutputPaths
	Rotate           *RotateConfig // nil means no rotation on file outputs
}

// New creates a zap-backed Logger with the provided config.
// Log file rotation is enabled by default for file-based output paths.
func New(cfg Config) (Logger, error) {
	cfg = applyEnvOutputs(cfg)
	if cfg.Rotate == nil {
		cfg.Rotate = &RotateConfig{}
	}
	return newWithRotate(cfg)
}

// MustNew is a convenience helper that panics on error.
func MustNew(cfg Config) Logger {
	l, err := New(cfg)
	if err != nil {
		panic(err)
	}
	return l
}

// NewWithExtraCores tees extra zap cores after the production JSON core (e.g. OTLP).
func NewWithExtraCores(cfg Config, extra ...zapcore.Core) (Logger, error) {
	if len(extra) == 0 {
		return New(cfg)
	}
	cfg = applyEnvOutputs(cfg)
	if cfg.Rotate == nil {
		cfg.Rotate = &RotateConfig{}
	}
	return newWithRotate(cfg, extra...)
}

// newWithRotate builds a Logger with lumberjack-backed file writers.
func newWithRotate(cfg Config, extra ...zapcore.Core) (Logger, error) {
	cfg.Rotate.applyDefaults()

	// Fail fast on bad paths/permissions, matching the original zap.Config.Build
	// behaviour that opens sinks at init time.
	// Each configured route still receives a copy, but repeated paths must
	// share the file handle and size accounting across rotations.
	writers := make(map[string]zapcore.WriteSyncer, len(cfg.OutputPaths))
	for _, paths := range [][]string{cfg.OutputPaths, cfg.ErrorOutputPaths} {
		for _, path := range paths {
			if _, ok := writers[path]; ok {
				continue
			}
			if err := validateOutputPath(path); err != nil {
				return nil, fmt.Errorf("invalid output path %q: %w", path, err)
			}
			writers[path] = rotateWriter(path, cfg.Rotate)
		}
	}

	encoderCfg := zap.NewProductionEncoderConfig()
	encoderCfg.EncodeTime = zapcore.ISO8601TimeEncoder
	encoderCfg.CallerKey = ""
	encoderCfg.StacktraceKey = ""
	encoder := zapcore.NewJSONEncoder(encoderCfg)

	atom := zap.NewAtomicLevelAt(parseLevel(cfg.Level))

	outSinks := make([]zapcore.WriteSyncer, 0, len(cfg.OutputPaths))
	for _, path := range cfg.OutputPaths {
		outSinks = append(outSinks, writers[path])
	}
	leaf := &leafCore{LevelEnabler: atom, enc: encoder, outs: outSinks}
	var inner hookableCore = leaf
	if len(extra) > 0 {
		cores := make(routeCore, 1, 1+len(extra))
		cores[0] = leaf
		inner = append(cores, extra...)
	}

	// Wire error output paths into zap's internal error sink (encoder/sync
	// failures, etc.) so they respect the same rotation config as regular logs.
	var errSinks []zapcore.WriteSyncer
	for _, path := range cfg.ErrorOutputPaths {
		errSinks = append(errSinks, writers[path])
	}
	errSink := zapcore.NewMultiWriteSyncer(errSinks...)

	gate := zapcore.NewSamplerWithOptions(admitSentinelCore{}, time.Second, 100, 100)
	base := zap.New(&sampledGateCore{hookableCore: inner, gate: gate},
		zap.ErrorOutput(errSink),
		zap.WithClock(defaultClock),
	)
	return &zapLogger{base: base, sugar: base.Sugar()}, nil
}

// validateOutputPath fails fast on bad paths/permissions by trying to open the
// sink. stdout/stderr are always valid.
func validateOutputPath(path string) error {
	if path == "stdout" || path == "stderr" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	return f.Close()
}

// rotateWriter returns a WriteSyncer for the given path using lumberjack
// for file paths, os.Stdout/os.Stderr for console paths.
func rotateWriter(path string, rc *RotateConfig) zapcore.WriteSyncer {
	switch path {
	case "stdout":
		return zapcore.AddSync(os.Stdout)
	case "stderr":
		return zapcore.AddSync(os.Stderr)
	default:
		return zapcore.AddSync(&lumberjack.Logger{
			Filename:   path,
			MaxSize:    rc.MaxSize,
			MaxAge:     rc.MaxAge,
			MaxBackups: rc.MaxBackups,
			Compress:   rc.Compress,
		})
	}
}

// AsZapSugared returns the underlying zap SugaredLogger when available.
func AsZapSugared(l Logger) (*zap.SugaredLogger, bool) {
	zl, ok := l.(*zapLogger)
	if !ok {
		return nil, false
	}
	return zl.sugar, true
}

// InfoEnabled reports whether info-level entries are enabled on l.
// Non-zap loggers return true so callers preserve emission on custom doubles.
func InfoEnabled(l Logger) bool {
	zl, ok := l.(*zapLogger)
	if !ok || zl == nil || zl.base == nil {
		return true
	}
	return zl.base.Core().Enabled(zapcore.InfoLevel)
}

// Unsampled returns a Logger sharing the same underlying output writers and
// eagerly encoded context without zap's per-second message sampler. When
// onWriteError is non-nil, write errors on the built-in output writers invoke
// onWriteError while extra cores retain their exact zapcore.Core.Check and
// Write semantics. Repeated calls replace rather than stack onWriteError.
// Non-zap loggers are returned unchanged.
func Unsampled(l Logger, onWriteError func(error)) Logger {
	zl, ok := l.(*zapLogger)
	if !ok || zl == nil || zl.base == nil {
		return l
	}
	var hc hookableCore
	switch v := zl.base.Core().(type) {
	case *sampledGateCore:
		hc = v.hookableCore
	case hookableCore:
		hc = v
	default:
		return l
	}
	u := zl.base.WithOptions(zap.WrapCore(func(zapcore.Core) zapcore.Core {
		return hc.withWriteErrorHook(onWriteError)
	}))
	return &zapLogger{base: u, sugar: u.Sugar()}
}

type hookableCore interface {
	zapcore.Core
	Level() zapcore.Level
	withFields(fields []zapcore.Field) hookableCore
	withWriteErrorHook(fn func(error)) hookableCore
}

var admittedEntrySentinel = &zapcore.CheckedEntry{}

// admitSentinelCore lets zapcore.NewSamplerWithOptions act as a zero-allocation
// admission gate without mutating or retaining CheckedEntry values.
type admitSentinelCore struct{}

func (admitSentinelCore) Enabled(zapcore.Level) bool                 { return true }
func (admitSentinelCore) With([]zapcore.Field) zapcore.Core          { return admitSentinelCore{} }
func (admitSentinelCore) Write(zapcore.Entry, []zapcore.Field) error { return nil }
func (admitSentinelCore) Sync() error                                { return nil }
func (admitSentinelCore) Check(zapcore.Entry, *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return admittedEntrySentinel
}

type sampledGateCore struct {
	hookableCore
	gate zapcore.Core
}

func (c *sampledGateCore) With(fields []zapcore.Field) zapcore.Core {
	return &sampledGateCore{hookableCore: c.hookableCore.withFields(fields), gate: c.gate}
}
func (c *sampledGateCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if !c.hookableCore.Enabled(ent.Level) || c.gate.Check(ent, nil) == nil {
		return ce
	}
	return c.hookableCore.Check(ent, ce)
}

type routeCore []zapcore.Core

func (c routeCore) Enabled(lvl zapcore.Level) bool {
	for _, core := range c {
		if core.Enabled(lvl) {
			return true
		}
	}
	return false
}
func (c routeCore) Level() zapcore.Level {
	minLvl := zapcore.InvalidLevel
	for _, core := range c {
		if lvl := zapcore.LevelOf(core); lvl < minLvl {
			minLvl = lvl
		}
	}
	return minLvl
}
func (c routeCore) With(fields []zapcore.Field) zapcore.Core { return c.withFields(fields) }
func (c routeCore) withFields(fields []zapcore.Field) hookableCore {
	clone := make(routeCore, len(c))
	for i, core := range c {
		clone[i] = core.With(fields)
	}
	return clone
}
func (c routeCore) withWriteErrorHook(fn func(error)) hookableCore {
	clone := make(routeCore, len(c))
	clone[0] = c[0].(*leafCore).withWriteErrorHook(fn)
	copy(clone[1:], c[1:])
	return clone
}
func (c routeCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	for _, core := range c {
		ce = core.Check(ent, ce)
	}
	return ce
}
func joinErr(a, b error) error {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return errors.Join(a, b)
}

func (c routeCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	var err error
	for _, core := range c {
		err = joinErr(err, core.Write(ent, fields))
	}
	return err
}
func (c routeCore) Sync() error {
	var err error
	for _, core := range c {
		err = joinErr(err, core.Sync())
	}
	return err
}

type leafCore struct {
	zapcore.LevelEnabler
	enc          zapcore.Encoder
	outs         []zapcore.WriteSyncer
	onWriteError func(error)
}

func (c *leafCore) Level() zapcore.Level                     { return zapcore.LevelOf(c.LevelEnabler) }
func (c *leafCore) With(fields []zapcore.Field) zapcore.Core { return c.withFields(fields) }
func (c *leafCore) withFields(fields []zapcore.Field) hookableCore {
	clone := &leafCore{LevelEnabler: c.LevelEnabler, enc: c.enc.Clone(), outs: c.outs, onWriteError: c.onWriteError}
	for i := range fields {
		fields[i].AddTo(clone.enc)
	}
	return clone
}
func (c *leafCore) withWriteErrorHook(fn func(error)) hookableCore {
	return &leafCore{LevelEnabler: c.LevelEnabler, enc: c.enc.Clone(), outs: c.outs, onWriteError: fn}
}
func (c *leafCore) Sync() error {
	var err error
	for _, out := range c.outs {
		err = joinErr(err, out.Sync())
	}
	return err
}
func (c *leafCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *leafCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	buf, err := c.enc.EncodeEntry(ent, fields)
	if err != nil {
		if c.onWriteError != nil {
			c.onWriteError(err)
		}
		return err
	}
	b := buf.Bytes()
	for _, out := range c.outs {
		if _, werr := out.Write(b); werr != nil {
			if c.onWriteError != nil {
				c.onWriteError(werr)
			}
			err = joinErr(err, werr)
		}
	}
	buf.Free()
	if ent.Level > zapcore.ErrorLevel {
		_ = c.Sync()
	}
	return err
}

type zapLogger struct {
	base  *zap.Logger
	sugar *zap.SugaredLogger
}

func (l *zapLogger) Debugf(template string, args ...any) {
	l.sugar.Debugf(template, args...)
}

func (l *zapLogger) Infof(template string, args ...any) {
	l.sugar.Infof(template, args...)
}

func (l *zapLogger) Warnf(template string, args ...any) {
	l.sugar.Warnf(template, args...)
}

func (l *zapLogger) Errorf(template string, args ...any) {
	l.sugar.Errorf(template, args...)
}

func (l *zapLogger) With(fields ...Field) Logger {
	if len(fields) == 0 {
		return l
	}
	zfs := make([]zap.Field, 0, len(fields))
	for _, f := range fields {
		zfs = append(zfs, zap.Any(f.Key, f.Value))
	}
	nb := l.base.With(zfs...)
	return &zapLogger{base: nb, sugar: nb.Sugar()}
}

func (l *zapLogger) Named(name string) Logger {
	nb := l.base.Named(name)
	return &zapLogger{base: nb, sugar: nb.Sugar()}
}

func (l *zapLogger) Sync() error {
	return l.base.Sync()
}

func parseLevel(level string) zapcore.Level {
	switch strings.ToLower(level) {
	case "debug":
		return zapcore.DebugLevel
	case "warn", "warning":
		return zapcore.WarnLevel
	case "error":
		return zapcore.ErrorLevel
	case "fatal":
		return zapcore.FatalLevel
	default:
		return zapcore.InfoLevel
	}
}

func applyEnvOutputs(cfg Config) Config {
	envVal := strings.TrimSpace(os.Getenv(envLogOutput))
	if len(cfg.OutputPaths) == 0 {
		if envVal != "" {
			cfg.OutputPaths = splitAndTrim(envVal)
		}
		if len(cfg.OutputPaths) == 0 {
			cfg.OutputPaths = []string{"stdout"}
		}
	}
	if len(cfg.ErrorOutputPaths) == 0 {
		// Default error output matches output paths.
		cfg.ErrorOutputPaths = cfg.OutputPaths
	}
	return cfg
}

func splitAndTrim(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}
