package testcompose_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/testhelper/docker/compose"
	"github.com/rudderlabs/rudder-go-kit/testhelper/docker/compose/testcompose"
)

const startTimeout = 2 * time.Minute

func TestComposeTesting(t *testing.T) {
	t.Parallel()

	t.Run("test postgres", func(t *testing.T) {
		t.Parallel()

		// Bind TestingCompose to the subtest's T so failures call Fatalf on the subtest goroutine.
		c := testcompose.New(t, compose.FilePaths([]string{"../testdata/docker-compose.test.yml"}))

		ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
		defer cancel()

		c.Start(ctx)

		port := c.Port("postgresDB", 5432)
		require.NotEqual(t, 5432, port)
		require.NotEqual(t, 0, port)

		user := c.Env("postgresDB", "POSTGRES_USER")
		password := c.Env("postgresDB", "POSTGRES_PASSWORD")

		dbURL := fmt.Sprintf(
			"postgres://%s:%s@localhost:%d/postgres?sslmode=disable",
			user,
			password,
			port,
		)

		conn, err := sql.Open("postgres", dbURL)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, conn.Close())
		}()
		require.NoError(t, conn.PingContext(context.Background()))

		_, err = conn.ExecContext(context.Background(), "CREATE TABLE test (id int)")
		require.NoError(t, err)

		output := c.Exec(context.Background(), "postgresDB", "psql", "-U", user, "-d", "postgres", "-c", "INSERT INTO test (id) VALUES (1);")
		require.Contains(t, output, "INSERT 0 1")
	})
}
