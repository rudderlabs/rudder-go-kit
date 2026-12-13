package memlogger_test

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/logger"
	"github.com/rudderlabs/rudder-go-kit/logger/memlogger"
)

var _ logger.Logger = (*memlogger.MemLogger)(nil)

func TestMemLogger(t *testing.T) {
	memLog := memlogger.New(nil)
	require.Empty(t, memLog.GetEntries())

	memLog.Infon("test info message", logger.NewStringField("key", "value"))
	memLog.Warnn("test warn message", logger.NewIntField("count", 2))
	memLog.Errorn("test error message", logger.NewBoolField("ok", false))

	require.Equal(t, []memlogger.LogEntry{
		{Level: "info", Message: "test info message", Fields: map[string]any{"key": "value"}},
		{Level: "warn", Message: "test warn message", Fields: map[string]any{"count": int64(2)}},
		{Level: "error", Message: "test error message", Fields: map[string]any{"ok": false}},
	}, memLog.GetEntries())

	memLog.Clear()
	require.Empty(t, memLog.GetEntries())

	memLog.Debug("debug message")
	memLog.Debugf("debug %s", "formatted")
	memLog.Debugw("debug with", "key", "value")
	memLog.Info("info message")
	memLog.Infof("info %s", "formatted")
	memLog.Infow("info with", "key", "value")
	memLog.Warn("warn message")
	memLog.Warnf("warn %s", "formatted")
	memLog.Warnw("warn with", "key", "value")
	memLog.Error("error message")
	memLog.Errorf("error %s", "formatted")
	memLog.Errorw("error with", "key", "value")
	memLog.Fatal("fatal message")
	memLog.Fatalf("fatal %s", "formatted")
	memLog.Fatalw("fatal with", "key", "value")
	require.Len(t, memLog.GetEntries(), 15)

	memLog.Clear()
	memLog.Infof("Hello %s, you have %d messages", "John", 5)
	memLog.Infow("User action", "user", "john", "action", "login")
	req, err := http.NewRequest(http.MethodGet, "http://example.com/path", nil)
	require.NoError(t, err)
	memLog.LogRequest(req)

	entries := memLog.GetEntries()
	require.Len(t, entries, 3)
	require.Equal(t, "Hello John, you have 5 messages", entries[0].Message)
	require.Equal(t, "User action user=john action=login", entries[1].Message)
	require.Equal(t, "HTTP GET /path", entries[2].Message)
	require.False(t, memLog.IsDebugLevel())
}

func TestMemLoggerConcurrent(t *testing.T) {
	memLog := memlogger.New(t)
	child := memLog.Child("worker")

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			memLog.Infon("from root")
			child.Infon("from child")
			_ = memLog.GetEntries()
		})
	}
	wg.Wait()

	require.Len(t, memLog.GetEntries(), 20)
}

func TestMemLoggerWithTestingT(t *testing.T) {
	mockT := &mockTestingT{}
	memLog := memlogger.New(mockT)

	memLog.Debug("debug")
	memLog.Info("info")
	memLog.Warn("warn")
	memLog.Error("error")
	memLog.Fatal("fatal")
	memLog.Debugf("debug %s", "message")
	memLog.Debugw("debug", "key", "value")
	memLog.Infof("info %s", "message")
	memLog.Infow("info", "key", "value")
	memLog.Warnf("warn %s", "message")
	memLog.Warnw("warn", "key", "value")
	memLog.Errorf("error %s", "message")
	memLog.Errorw("error", "key", "value")
	memLog.Fatalf("fatal %s", "message")
	memLog.Fatalw("fatal", "key", "value")

	// Each sugared method calls both Errorf and Fail.
	require.Equal(t, 30, mockT.failCount)
	require.Equal(t, 30, mockT.helperCount, "the method and reportSugared both mark themselves as helpers")

	mockT.Reset()
	memLog.Debugn("debug", logger.NewStringField("key", "value"))
	memLog.Infon("info", logger.NewStringField("key", "value"))
	memLog.Warnn("warn", logger.NewStringField("key", "value"))
	memLog.Errorn("error", logger.NewStringField("key", "value"))
	memLog.Fataln("fatal", logger.NewStringField("key", "value"))

	require.Zero(t, mockT.failCount)
	require.Zero(t, mockT.helperCount)
}

func TestMemLoggerAfterTestEnds(t *testing.T) {
	var memLog *memlogger.MemLogger
	t.Run("sub", func(t *testing.T) {
		memLog = memlogger.New(t)
		memLog.Infon("during the test")
	})

	require.NotPanics(t, func() {
		memLog.Infof("after the %s", "test")
		memLog.Infon("after the test")
	})
	require.Len(t, memLog.GetEntries(), 3, "lines after the test ends are still kept")
}

func TestMemLoggerKeepsContext(t *testing.T) {
	memLog := memlogger.New(t)

	memLog.Child("api").Child("auth").
		Withn(logger.NewStringField("workspaceId", "ws-1")).
		Withn(logger.NewStringField("path", "/old")).
		Infon("request", logger.NewStringField("path", "/v1"))
	memLog.Infon("root line")

	entries := memLog.GetEntries()
	require.Equal(t, []memlogger.LogEntry{
		{
			Level:   "info",
			Message: "request",
			Name:    "api.auth",
			Fields:  map[string]any{"workspaceId": "ws-1", "path": "/v1"},
		},
		{Level: "info", Message: "root line", Fields: map[string]any{}},
	}, entries)
}

func TestMemLoggerLaterWithnWins(t *testing.T) {
	memLog := memlogger.New(nil)

	memLog.With("path", "/with").Withn(logger.NewStringField("path", "/withn")).Infon("line")

	require.Equal(t, map[string]any{"path": "/withn"}, memLog.GetEntries()[0].Fields)
}

func TestMemLoggerEntriesAreCopies(t *testing.T) {
	memLog := memlogger.New(nil)
	memLog.Infon("line", logger.NewStringField("key", "value"))

	memLog.GetEntries()[0].Fields["key"] = "changed"
	require.Equal(t, "value", memLog.GetEntries()[0].Fields["key"])

	memLog.Clear()
	require.NotNil(t, memLog.GetEntries())
}

func TestMemLoggerFieldStringerCanReadEntries(t *testing.T) {
	mockT := &mockTestingT{}
	memLog := memlogger.New(mockT, memlogger.WithTestLog())

	memLog.Infon("line", logger.NewField("entries", entryCounter{memLog}))

	require.Equal(t, []string{"INFO line entries=0"}, mockT.logs)
}

// entryCounter is a field value whose String method reads the logger.
type entryCounter struct{ l *memlogger.MemLogger }

func (c entryCounter) String() string { return strconv.Itoa(len(c.l.GetEntries())) }

func TestMemLoggerWithKeyValues(t *testing.T) {
	memLog := memlogger.New(nil)

	memLog.With("sourceId", "src-1", "dangling").Infon("line")

	require.Equal(t, map[string]any{"sourceId": "src-1"}, memLog.GetEntries()[0].Fields)
}

func TestMemLoggerWithTestLog(t *testing.T) {
	mockT := &mockTestingT{}
	memLog := memlogger.New(mockT, memlogger.WithTestLog())

	memLog.Child("api").Withn(logger.NewStringField("workspaceId", "ws-1")).
		Infon("request", logger.NewIntField("status", 200))

	require.Equal(t, []string{"INFO api request status=200 workspaceId=ws-1"}, mockT.logs)
	require.Zero(t, mockT.failCount)
}

func TestMemLoggerStopsCallingTestAfterCleanup(t *testing.T) {
	mockT := &mockTestingT{}
	memLog := memlogger.New(mockT, memlogger.WithTestLog())
	require.Len(t, mockT.cleanups, 1)

	mockT.cleanups[0]()
	memLog.Infof("late %s", "sugared")
	memLog.Infon("late line")

	require.Zero(t, mockT.failCount, "a sugared call after cleanup must not fail the ended test")
	require.Empty(t, mockT.logs, "a line after cleanup must not reach the ended test log")
	require.Len(t, memLog.GetEntries(), 2)
}

// mockTestingT records what the logger reports to the test, so a test can
// check the sugared-call failures without failing itself.
type mockTestingT struct {
	failCount   int
	helperCount int
	logs        []string
	cleanups    []func()
}

func (m *mockTestingT) Cleanup(f func()) { m.cleanups = append(m.cleanups, f) }

func (m *mockTestingT) Fail()                      { m.failCount++ }
func (m *mockTestingT) Helper()                    { m.helperCount++ }
func (m *mockTestingT) Errorf(string, ...any)      { m.failCount++ }
func (m *mockTestingT) FailNow()                   { m.failCount++ }
func (m *mockTestingT) Logf(f string, args ...any) { m.logs = append(m.logs, fmt.Sprintf(f, args...)) }

func (m *mockTestingT) Reset() {
	m.failCount = 0
	m.helperCount = 0
}
