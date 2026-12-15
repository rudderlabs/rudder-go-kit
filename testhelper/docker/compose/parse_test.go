package compose

import (
	"bufio"
	"encoding/json"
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

	t.Run("line just under 1 MiB parses", func(t *testing.T) {
		t.Parallel()

		const limit = 1 << 20
		empty, err := json.Marshal(containerConfig{Env: []string{"BIG="}})
		require.NoError(t, err)
		bigVal := strings.Repeat("x", limit-1-len(empty)-1)
		line, err := json.Marshal(containerConfig{Env: []string{"BIG=" + bigVal}})
		require.NoError(t, err)
		line = append(line, '\n')
		require.Len(t, line, limit-1)

		configs, err := parseJSONLines[containerConfig](line)
		require.NoError(t, err)
		require.Len(t, configs, 1)
		require.Equal(t, []string{"BIG=" + bigVal}, configs[0].Env)
	})

	t.Run("line of 1 MiB returns scanner error", func(t *testing.T) {
		t.Parallel()

		const limit = 1 << 20
		empty, err := json.Marshal(containerConfig{Env: []string{"HUGE="}})
		require.NoError(t, err)
		hugeVal := strings.Repeat("x", limit-len(empty))
		line, err := json.Marshal(containerConfig{Env: []string{"HUGE=" + hugeVal}})
		require.NoError(t, err)
		require.Len(t, line, limit)
		line = append(line, '\n')

		_, err = parseJSONLines[containerConfig](line)
		require.ErrorIs(t, err, bufio.ErrTooLong)
	})

	t.Run("invalid json line returns error", func(t *testing.T) {
		t.Parallel()

		_, err := parseJSONLines[containerInfo]([]byte("{invalid}\n"))
		require.Error(t, err)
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
