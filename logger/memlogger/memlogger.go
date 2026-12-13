// Package memlogger provides a logger.Logger for tests. It keeps every line in
// memory, so a test can assert on what the code logged.
package memlogger

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/logger"
)

var _ logger.Logger = (*MemLogger)(nil)

// MemLogger implements logger.Logger and keeps every log entry in memory.
// When it has a test, a call to a sugared method (Infof, Infow, Info and the
// others) fails the test, because the kit prefers the non-sugared methods
// (Debugn, Infon, Warnn, Errorn, Fataln). The entry is kept either way.
//
// Child, With and Withn return a logger that shares the entries of its parent
// and adds its name or fields to each entry it writes.
type MemLogger struct {
	state  *state
	name   string
	fields []field
}

type state struct {
	mu      sync.Mutex
	entries []LogEntry
	t       TestingT
	testLog bool
	// done is set when the test ends. After that the logger no longer calls
	// the test, because testing panics on Fail or Log after a test completes.
	done bool
}

type field struct {
	name  string
	value any
}

// TestingT is the part of testing.TB that the logger uses.
// If it also has Cleanup, the logger stops calling it when the test ends.
// If it also has Logf, WithTestLog can write each line to the test log.
type TestingT interface {
	Fail()
	Helper()
	require.TestingT
}

type cleanuper interface {
	Cleanup(func())
}

type logfer interface {
	Logf(format string, args ...any)
}

// LogEntry is one captured log line. Fields holds the fields of the call and
// of the With and Withn calls before it. Name is the dot-separated Child path.
type LogEntry struct {
	Level   string
	Message string
	Name    string
	Fields  map[string]any
}

// An Option configures a MemLogger.
type Option interface {
	apply(*state)
}

type optionFunc func(*state)

func (f optionFunc) apply(s *state) {
	f(s)
}

// WithTestLog writes each line to the test log as well, through t.Logf, so a
// failed test shows what the code logged. It needs a test that has Logf.
func WithTestLog() Option {
	return optionFunc(func(s *state) { s.testLog = true })
}

// New returns a MemLogger. t may be nil: then sugared calls do not fail any test.
func New(t TestingT, opts ...Option) *MemLogger {
	s := &state{entries: make([]LogEntry, 0), t: t}
	for _, opt := range opts {
		opt.apply(s)
	}
	if c, ok := t.(cleanuper); ok {
		c.Cleanup(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.done = true
		})
	}
	return &MemLogger{state: s}
}

// GetEntries returns a copy of all captured log entries. The caller may change
// the copy and its Fields maps without changing what the logger keeps.
func (m *MemLogger) GetEntries() []LogEntry {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	entries := make([]LogEntry, len(m.state.entries))
	for i, e := range m.state.entries {
		e.Fields = maps.Clone(e.Fields)
		entries[i] = e
	}
	return entries
}

// Clear removes all captured log entries.
func (m *MemLogger) Clear() {
	m.state.mu.Lock()
	defer m.state.mu.Unlock()
	m.state.entries = nil
}

func (m *MemLogger) captureLog(level, message string, fields ...logger.Field) {
	fieldMap := make(map[string]any, len(m.fields)+len(fields))
	for _, f := range m.fields {
		fieldMap[f.name] = f.value
	}
	for _, f := range fields {
		fieldMap[f.Name()] = f.Value()
	}
	entry := LogEntry{Level: level, Message: message, Name: m.name, Fields: fieldMap}

	s := m.state
	var line string
	if s.testLog {
		// Format before the lock: a field's String method may call back into the logger.
		line = entry.String()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, entry)
	if s.testLog && !s.done {
		if l, ok := s.t.(logfer); ok {
			l.Logf("%s", line)
		}
	}
}

// reportSugared fails the test for a sugared call, unless the test has ended.
func (m *MemLogger) reportSugared(method, preferred string) {
	s := m.state
	if s.t == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.t.Helper()
	s.t.Errorf("%s called instead of %s (non-sugared logger should be preferred)", method, preferred)
	s.t.Fail()
}

// String formats the entry as one line: level, name, message, then the fields sorted by name.
func (e LogEntry) String() string {
	parts := []string{strings.ToUpper(e.Level)}
	if e.Name != "" {
		parts = append(parts, e.Name)
	}
	parts = append(parts, e.Message)
	for _, k := range slices.Sorted(maps.Keys(e.Fields)) {
		parts = append(parts, fmt.Sprintf("%s=%v", k, e.Fields[k]))
	}
	return strings.Join(parts, " ")
}

func formatArgs(args ...any) string {
	if len(args) == 0 {
		return ""
	}
	return fmt.Sprint(args...)
}

func formatKeyValues(msg string, keysAndValues ...any) string {
	if len(keysAndValues) == 0 {
		return msg
	}
	parts := []string{msg}
	for i := 0; i+1 < len(keysAndValues); i += 2 {
		parts = append(parts, fmt.Sprintf("%v=%v", keysAndValues[i], keysAndValues[i+1]))
	}
	return strings.Join(parts, " ")
}

func (m *MemLogger) Debug(args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Debug", "Debugn")
	m.captureLog("debug", formatArgs(args...))
}

func (m *MemLogger) Debugf(format string, args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Debugf", "Debugn")
	m.captureLog("debug", fmt.Sprintf(format, args...))
}

func (m *MemLogger) Debugw(msg string, keysAndValues ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Debugw", "Debugn")
	m.captureLog("debug", formatKeyValues(msg, keysAndValues...))
}

func (m *MemLogger) Debugn(msg string, fields ...logger.Field) {
	m.captureLog("debug", msg, fields...)
}

func (m *MemLogger) Info(args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Info", "Infon")
	m.captureLog("info", formatArgs(args...))
}

func (m *MemLogger) Infof(format string, args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Infof", "Infon")
	m.captureLog("info", fmt.Sprintf(format, args...))
}

func (m *MemLogger) Infow(msg string, keysAndValues ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Infow", "Infon")
	m.captureLog("info", formatKeyValues(msg, keysAndValues...))
}

func (m *MemLogger) Infon(msg string, fields ...logger.Field) {
	m.captureLog("info", msg, fields...)
}

func (m *MemLogger) Warn(args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Warn", "Warnn")
	m.captureLog("warn", formatArgs(args...))
}

func (m *MemLogger) Warnf(format string, args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Warnf", "Warnn")
	m.captureLog("warn", fmt.Sprintf(format, args...))
}

func (m *MemLogger) Warnw(msg string, keysAndValues ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Warnw", "Warnn")
	m.captureLog("warn", formatKeyValues(msg, keysAndValues...))
}

func (m *MemLogger) Warnn(msg string, fields ...logger.Field) {
	m.captureLog("warn", msg, fields...)
}

func (m *MemLogger) Error(args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Error", "Errorn")
	m.captureLog("error", formatArgs(args...))
}

func (m *MemLogger) Errorf(format string, args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Errorf", "Errorn")
	m.captureLog("error", fmt.Sprintf(format, args...))
}

func (m *MemLogger) Errorw(msg string, keysAndValues ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Errorw", "Errorn")
	m.captureLog("error", formatKeyValues(msg, keysAndValues...))
}

func (m *MemLogger) Errorn(msg string, fields ...logger.Field) {
	m.captureLog("error", msg, fields...)
}

func (m *MemLogger) Fatal(args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Fatal", "Fataln")
	m.captureLog("fatal", formatArgs(args...))
}

func (m *MemLogger) Fatalf(format string, args ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Fatalf", "Fataln")
	m.captureLog("fatal", fmt.Sprintf(format, args...))
}

func (m *MemLogger) Fatalw(msg string, keysAndValues ...any) {
	if m.state.t != nil {
		m.state.t.Helper()
	}
	m.reportSugared("Fatalw", "Fataln")
	m.captureLog("fatal", formatKeyValues(msg, keysAndValues...))
}

func (m *MemLogger) Fataln(msg string, fields ...logger.Field) {
	m.captureLog("fatal", msg, fields...)
}

// Child returns a logger that adds name to the Child path of each entry.
func (m *MemLogger) Child(name string) logger.Logger {
	if name == "" {
		return m
	}
	child := m.derive(nil)
	if m.name != "" {
		child.name = m.name + "." + name
	} else {
		child.name = name
	}
	return child
}

// With returns a logger that adds the key-value pairs to each entry. A key
// without a value is dropped.
func (m *MemLogger) With(args ...any) logger.Logger {
	fields := make([]field, 0, len(args)/2)
	for i := 0; i+1 < len(args); i += 2 {
		fields = append(fields, field{name: fmt.Sprint(args[i]), value: args[i+1]})
	}
	return m.derive(fields)
}

// Withn returns a logger that adds the fields to each entry.
func (m *MemLogger) Withn(fields ...logger.Field) logger.Logger {
	added := make([]field, 0, len(fields))
	for _, f := range fields {
		added = append(added, field{name: f.Name(), value: f.Value()})
	}
	return m.derive(added)
}

func (m *MemLogger) derive(added []field) *MemLogger {
	return &MemLogger{
		state:  m.state,
		name:   m.name,
		fields: append(slices.Clone(m.fields), added...),
	}
}

func (m *MemLogger) IsDebugLevel() bool {
	return false
}

func (m *MemLogger) LogRequest(req *http.Request) {
	if req != nil {
		m.captureLog("info", fmt.Sprintf("HTTP %s %s", req.Method, req.URL.Path))
	}
}
