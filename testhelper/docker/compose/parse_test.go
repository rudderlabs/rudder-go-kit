package compose

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseJSONLines(t *testing.T) {
	t.Parallel()

	t.Run("json array", func(t *testing.T) {
		t.Parallel()

		data := []byte(`[{"ID":"c1","Service":"postgresDB","Publishers":[{"TargetPort":5432,"PublishedPort":49153}]}]`)
		infos, err := parseJSONLines[containerInfo](data)
		require.NoError(t, err)
		require.Equal(t, []containerInfo{
			{
				ID:      "c1",
				Service: "postgresDB",
				Publishers: []publisher{
					{TargetPort: 5432, PublishedPort: 49153},
				},
			},
		}, infos)
	})

	t.Run("ndjson with labels ignored", func(t *testing.T) {
		t.Parallel()

		data := []byte(
			`{"Env":["A=1"],"Labels":{"compose-test-expose.DB_DSN":"compose-test-expose-no-equals"}}` + "\n" +
				`{"Env":["B=2"],"Labels":{"k":"compose-test-expose=v"}}` + "\n",
		)
		configs, err := parseJSONLines[containerConfig](data)
		require.NoError(t, err)
		require.Equal(t, []containerConfig{
			{Env: []string{"A=1"}},
			{Env: []string{"B=2"}},
		}, configs)
	})

	t.Run("ndjson skips blank lines", func(t *testing.T) {
		t.Parallel()

		data := []byte("\n" + `{"Env":["A=1"]}` + "\n\n   \t\n" + `{"Env":["B=2"]}` + "\n\n")
		configs, err := parseJSONLines[containerConfig](data)
		require.NoError(t, err)
		require.Equal(t, []containerConfig{
			{Env: []string{"A=1"}},
			{Env: []string{"B=2"}},
		}, configs)
	})

	t.Run("line of 1 MiB parses", func(t *testing.T) {
		t.Parallel()

		const limit = 1 << 20
		empty, err := json.Marshal(containerConfig{Env: []string{"BIG="}})
		require.NoError(t, err)
		bigVal := strings.Repeat("x", limit-len(empty))
		line, err := json.Marshal(containerConfig{Env: []string{"BIG=" + bigVal}})
		require.NoError(t, err)
		require.Len(t, line, limit)
		line = append(line, '\n')

		configs, err := parseJSONLines[containerConfig](line)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, []string{"BIG=" + bigVal}, configs[0].Env)
	})

	t.Run("line of 1 MiB with CRLF parses", func(t *testing.T) {
		t.Parallel()

		const limit = 1 << 20
		empty, err := json.Marshal(containerConfig{Env: []string{"BIG="}})
		require.NoError(t, err)
		bigVal := strings.Repeat("x", limit-len(empty))
		line, err := json.Marshal(containerConfig{Env: []string{"BIG=" + bigVal}})
		require.NoError(t, err)
		require.Len(t, line, limit)
		line = append(line, '\r', '\n')

		configs, err := parseJSONLines[containerConfig](line)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, []string{"BIG=" + bigVal}, configs[0].Env)
	})

	t.Run("line over 1 MiB returns scanner error", func(t *testing.T) {
		t.Parallel()

		const limit = 1 << 20
		empty, err := json.Marshal(containerConfig{Env: []string{"HUGE="}})
		require.NoError(t, err)
		hugeVal := strings.Repeat("x", limit+1-len(empty))
		line, err := json.Marshal(containerConfig{Env: []string{"HUGE=" + hugeVal}})
		require.NoError(t, err)
		require.Len(t, line, limit+1)

		_, err = parseJSONLines[containerConfig](append(append([]byte(nil), line...), '\n'))
		require.ErrorIs(t, err, bufio.ErrTooLong)

		_, err = parseJSONLines[containerConfig](append(append([]byte(nil), line...), '\r', '\n'))
		require.ErrorIs(t, err, bufio.ErrTooLong)
	})

	t.Run("invalid json line returns error", func(t *testing.T) {
		t.Parallel()

		_, err := parseJSONLines[containerInfo]([]byte("{invalid}\n"))
		require.Error(t, err)
	})

	t.Run("invalid json line with leading spaces preserves line in error", func(t *testing.T) {
		t.Parallel()

		_, err := parseJSONLines[containerInfo]([]byte("  {invalid}\n"))
		require.Error(t, err)
		require.ErrorContains(t, err, "unmarshal:   {invalid}, err:")
	})
}

func TestExtractPorts(t *testing.T) {
	t.Parallel()

	t.Run("published port 0 does not overwrite mapped port", func(t *testing.T) {
		t.Parallel()

		got := extractPorts([]publisher{
			{TargetPort: 5432, PublishedPort: 49153},
			{TargetPort: 5432, PublishedPort: 0},
		})
		require.Equal(t, map[int]int{5432: 49153}, got)
	})

	t.Run("mapped port overwrites published port 0", func(t *testing.T) {
		t.Parallel()

		got := extractPorts([]publisher{
			{TargetPort: 5432, PublishedPort: 0},
			{TargetPort: 5432, PublishedPort: 49153},
		})
		require.Equal(t, map[int]int{5432: 49153}, got)
	})

	t.Run("only unpublished port keeps 0", func(t *testing.T) {
		t.Parallel()

		got := extractPorts([]publisher{
			{TargetPort: 8123, PublishedPort: 0},
		})
		require.Equal(t, map[int]int{8123: 0}, got)
	})
}

func TestPort(t *testing.T) {
	t.Parallel()

	c, err := New(nil)
	require.NoError(t, err)
	c.populateContainers([]containerInfo{
		{
			ID:      "c1",
			Service: "clickhouse",
			Publishers: []publisher{
				{TargetPort: 8123, PublishedPort: 0},
				{TargetPort: 9000, PublishedPort: 49154},
			},
		},
	})

	t.Run("absent port keeps old error text", func(t *testing.T) {
		t.Parallel()

		_, err := c.Port("clickhouse", 1234)
		require.EqualError(t, err, "port 1234 is not published")
	})

	t.Run("exposed-only port returns error", func(t *testing.T) {
		t.Parallel()

		_, err := c.Port("clickhouse", 8123)
		require.Error(t, err)
		require.ErrorContains(t, err, "clickhouse")
		require.ErrorContains(t, err, "8123")
		require.ErrorContains(t, err, "not published")
	})

	t.Run("published port returns host port", func(t *testing.T) {
		t.Parallel()

		port, err := c.Port("clickhouse", 9000)
		require.NoError(t, err)
		require.Equal(t, 49154, port)
	})
}

func TestParseEnv(t *testing.T) {
	t.Parallel()

	got := parseEnv([]string{
		"POSTGRES_USER=rudder",
		"EMPTY=",
		"WITH_EQUALS=a=b=c",
		"NO_EQUALS",
		"",
	})
	require.Equal(t, map[string]string{
		"POSTGRES_USER": "rudder",
		"EMPTY":         "",
		"WITH_EQUALS":   "a=b=c",
	}, got)
}

func TestPopulateServiceInfo(t *testing.T) {
	t.Parallel()

	psInfo, err := parseJSONLines[containerInfo]([]byte(
		`{"ID":"c1","Service":"postgresDB","Publishers":[{"TargetPort":5432,"PublishedPort":49153},{"TargetPort":5432,"PublishedPort":0}]}` + "\n",
	))
	require.NoError(t, err)

	configs, err := parseJSONLines[containerConfig]([]byte(
		`{"Env":["POSTGRES_DB=jobsdb","NO_EQUALS"],"Labels":{"compose-test-expose.DB_DSN":"val","k":"compose-test-expose"}}` + "\n",
	))
	require.NoError(t, err)

	c, err := New(nil)
	require.NoError(t, err)
	c.populateContainers(psInfo)
	require.NoError(t, c.populateServiceInfo(psInfo, configs))

	port, err := c.Port("postgresDB", 5432)
	require.NoError(t, err)
	require.Equal(t, 49153, port)

	db, err := c.Env("postgresDB", "POSTGRES_DB")
	require.NoError(t, err)
	require.Equal(t, "jobsdb", db)

	_, err = c.Env("postgresDB", "NO_EQUALS")
	require.Error(t, err)
}

func TestLoadServiceInfo(t *testing.T) {
	t.Parallel()

	t.Run("empty ps result returns error without calling inspect", func(t *testing.T) {
		t.Parallel()

		c, err := New(nil)
		require.NoError(t, err)

		inspectCalled := false
		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return nil, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				inspectCalled = true
				return nil, nil
			},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, c.name)
		require.ErrorContains(t, err, "no running container")
		require.False(t, inspectCalled)
	})

	t.Run("empty ps after successful load clears ids, ports and env", func(t *testing.T) {
		t.Parallel()

		c, err := New(nil)
		require.NoError(t, err)

		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return []containerInfo{
					{
						ID:      "c1",
						Service: "postgresDB",
						Publishers: []publisher{
							{TargetPort: 5432, PublishedPort: 49153},
						},
					},
				}, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				return []containerConfig{{Env: []string{"POSTGRES_DB=olddb"}}}, nil
			},
		)
		require.NoError(t, err)

		inspectCalled := false
		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return nil, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				inspectCalled = true
				return nil, nil
			},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, c.name)
		require.ErrorContains(t, err, "no running container")
		require.False(t, inspectCalled)

		require.Empty(t, c.names)
		require.Empty(t, c.ports)
		require.Empty(t, c.env)

		_, err = c.Port("postgresDB", 5432)
		require.Error(t, err)
		require.ErrorContains(t, err, "no service")

		_, err = c.Env("postgresDB", "POSTGRES_DB")
		require.Error(t, err)
		require.ErrorContains(t, err, "no service")
	})

	t.Run("inspect error resets env while keeping ps state", func(t *testing.T) {
		t.Parallel()

		c, err := New(nil)
		require.NoError(t, err)

		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return []containerInfo{
					{
						ID:      "c1",
						Service: "postgresDB",
						Publishers: []publisher{
							{TargetPort: 5432, PublishedPort: 49153},
						},
					},
				}, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				return []containerConfig{{Env: []string{"POSTGRES_DB=olddb"}}}, nil
			},
		)
		require.NoError(t, err)

		db, err := c.Env("postgresDB", "POSTGRES_DB")
		require.NoError(t, err)
		require.Equal(t, "olddb", db)

		inspectErr := errors.New("inspect failed")
		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return []containerInfo{
					{
						ID:      "c2",
						Service: "postgresDB",
						Publishers: []publisher{
							{TargetPort: 5432, PublishedPort: 49154},
						},
					},
				}, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				return nil, inspectErr
			},
		)
		require.ErrorIs(t, err, inspectErr)

		require.Equal(t, "c2", c.names["postgresDB"])
		port, err := c.Port("postgresDB", 5432)
		require.NoError(t, err)
		require.Equal(t, 49154, port)

		_, err = c.Env("postgresDB", "POSTGRES_DB")
		require.Error(t, err)
		require.Empty(t, c.env)
	})

	t.Run("config count mismatch resets env while keeping ps state", func(t *testing.T) {
		t.Parallel()

		c, err := New(nil)
		require.NoError(t, err)

		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return []containerInfo{
					{
						ID:      "c1",
						Service: "postgresDB",
						Publishers: []publisher{
							{TargetPort: 5432, PublishedPort: 49153},
						},
					},
				}, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				return []containerConfig{{Env: []string{"POSTGRES_DB=olddb"}}}, nil
			},
		)
		require.NoError(t, err)

		err = c.loadServiceInfo(
			context.Background(),
			func(context.Context) ([]containerInfo, error) {
				return []containerInfo{
					{
						ID:      "c2",
						Service: "postgresDB",
						Publishers: []publisher{
							{TargetPort: 5432, PublishedPort: 49154},
						},
					},
					{
						ID:      "c3",
						Service: "redis",
						Publishers: []publisher{
							{TargetPort: 6379, PublishedPort: 49155},
						},
					},
				}, nil
			},
			func(context.Context, ...string) ([]containerConfig, error) {
				return []containerConfig{{Env: []string{"POSTGRES_DB=newdb"}}}, nil
			},
		)
		require.Error(t, err)
		require.ErrorContains(t, err, "mismatch")

		require.Equal(t, "c2", c.names["postgresDB"])
		port, err := c.Port("postgresDB", 5432)
		require.NoError(t, err)
		require.Equal(t, 49154, port)

		_, err = c.Env("postgresDB", "POSTGRES_DB")
		require.Error(t, err)
		require.Empty(t, c.env)
	})
}
