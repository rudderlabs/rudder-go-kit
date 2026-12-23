package zstdjson_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/rudderlabs/rudder-go-kit/jsonrs"
	"github.com/rudderlabs/rudder-go-kit/zstdjson"
)

func TestUnmarshal(t *testing.T) {
	type value struct {
		Name string `json:"name"`
	}
	expected := value{Name: strings.Repeat("name", 1000)}
	plain, err := jsonrs.Marshal(expected)
	require.NoError(t, err)
	compressed, err := zstdjson.Compress(plain)
	require.NoError(t, err)
	require.Less(t, len(compressed), len(plain))

	t.Run("plain", func(t *testing.T) {
		var v value
		require.NoError(t, zstdjson.Unmarshal(plain, &v))
		require.Equal(t, expected, v)
	})
	t.Run("compressed", func(t *testing.T) {
		var v value
		require.NoError(t, zstdjson.Unmarshal(compressed, &v))
		require.Equal(t, expected, v)
	})
	t.Run("compressed into a pointer", func(t *testing.T) {
		var v *value
		require.NoError(t, zstdjson.Unmarshal(compressed, &v))
		require.Equal(t, &expected, v)
	})
	t.Run("truncated", func(t *testing.T) {
		var v value
		require.ErrorContains(t, zstdjson.Unmarshal(compressed[:len(compressed)-1], &v), "decompressing json")
	})
	t.Run("invalid json", func(t *testing.T) {
		var v value
		require.Error(t, zstdjson.Unmarshal([]byte("not json"), &v))
		invalid, err := zstdjson.Compress([]byte("not json"))
		require.NoError(t, err)
		require.Error(t, zstdjson.Unmarshal(invalid, &v))
	})
	t.Run("empty", func(t *testing.T) {
		var v value
		require.Error(t, zstdjson.Unmarshal(nil, &v))
	})
}
