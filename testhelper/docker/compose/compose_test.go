package compose_test

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/testhelper/docker/compose"
)

const startTimeout = 2 * time.Minute

//go:embed testdata/docker-compose.test.yml
var dockerCompose []byte

func TestCompose(t *testing.T) {
	t.Parallel()

	t.Run("using file path", func(t *testing.T) {
		c, err := compose.New(compose.FilePaths([]string{"./testdata/docker-compose.test.yml"}))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			require.NoError(t, c.Stop(context.Background()))
		})

		ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		defer cancel()

		require.NoError(t, c.Start(ctx))

		sanityTest(t, c)
	})

	t.Run("using file bytes", func(t *testing.T) {
		c, err := compose.New(compose.FileBytes(dockerCompose))
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			require.NoError(t, c.Stop(context.Background()))
		})

		ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		defer cancel()

		require.NoError(t, c.Start(ctx))

		sanityTest(t, c)
	})
}

func sanityTest(t *testing.T, c *compose.Compose) {
	t.Run("test postgres", func(t *testing.T) {
		t.Parallel()

		p, err := c.Port("postgresDB", 5432)
		require.NoError(t, err)
		require.NotEqual(t, 5432, p)
		require.NotEqual(t, 0, p)

		dbName, err := c.Env("postgresDB", "POSTGRES_DB")
		require.NoError(t, err)
		require.Equal(t, "jobsdb", dbName)

		pass, err := c.Env("postgresDB", "POSTGRES_PASSWORD")
		require.NoError(t, err)
		require.Equal(t, "password", pass)

		user, err := c.Env("postgresDB", "POSTGRES_USER")
		require.NoError(t, err)
		require.Equal(t, "rudder", user)

		dbURL := fmt.Sprintf("postgres://%s:%s@localhost:%d/%s?sslmode=disable", user, pass, p, dbName)

		conn, err := sql.Open("postgres", dbURL)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, conn.Close())
		}()
		require.NoError(t, conn.PingContext(context.Background()))

		_, err = conn.ExecContext(context.Background(), "CREATE TABLE test (id int)")
		require.NoError(t, err)

		output, err := c.Exec(context.Background(), "postgresDB", "psql", "-U", user, "-d", dbName, "-c", "INSERT INTO test (id) VALUES (1);")
		require.NoError(t, err)
		require.Contains(t, output, "INSERT 0 1")
	})
}
