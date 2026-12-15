package ssh

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSSHConfigEncodeWithDSN(t *testing.T) {
	dsn := "postgres://user:password@host:5439/db?query1=val1&query2=val2"

	config := Config{
		User:       "ssh_user",
		Port:       22,
		Host:       "ssh_host",
		PrivateKey: []byte("myprivate_key&val"),
	}

	result, err := config.EncodeWithDSN(dsn)
	require.NoError(t, err)
	require.Equal(t, "postgres://ssh_user@ssh_host:22/user:password@host:5439/db?query1=val1&query2=val2&ssh_private_key=myprivate_key%26val", result)
}

func TestSSHConfigDecodeWithDSN(t *testing.T) {
	t.Run("valid dsn", func(t *testing.T) {
		encodedDSN := "postgres://ssh_user@ssh_host:22/user:password@host:5439/db?query1=val1&query2=val2&ssh_private_key=myprivate_key%26val"
		config := &Config{}

		whDSN, err := config.DecodeFromDSN(encodedDSN)
		require.NoError(t, err)
		require.Equal(t, "postgres://user:password@host:5439/db?query1=val1&query2=val2", whDSN)

		require.Equal(t, "ssh_host", config.Host)
		require.Equal(t, 22, config.Port)
		require.Equal(t, "ssh_user", config.User)
		require.Equal(t, "myprivate_key&val", string(config.PrivateKey))
	})
	t.Run("invalid dsn", func(t *testing.T) {
		testCases := []struct {
			name       string
			encodedDSN string
			wantErrIs  error
		}{
			{
				name:       "splitting by :// gives unexpected results",
				encodedDSN: "postgres://ssh_user@http://ssh_host/:22/user:password@host:5439/db?query1=val1&query2=val2&ssh_private_key=myprivate_key%26val",
			},
			{
				name:       "missing / after ssh_port",
				encodedDSN: "postgres://ssh_user@ssh_host:22",
			},
			{
				name:       "missing user info",
				encodedDSN: "postgres://ssh_host:22/user:password@host:5439/db?ssh_private_key=key",
			},
			{
				name:       "missing ssh port",
				encodedDSN: "postgres://ssh_user@ssh_host/user:password@host:5439/db?ssh_private_key=key",
				wantErrIs:  strconv.ErrSyntax,
			},
			{
				name:       "empty ssh port",
				encodedDSN: "postgres://ssh_user@ssh_host:/user:password@host:5439/db?ssh_private_key=key",
				wantErrIs:  strconv.ErrSyntax,
			},
			{
				name:       "non-numeric ssh port",
				encodedDSN: "postgres://ssh_user@ssh_host:abc/user:password@host:5439/db?ssh_private_key=key",
			},
			{
				name:       "zero ssh port",
				encodedDSN: "postgres://ssh_user@ssh_host:0/user:password@host:5439/db?ssh_private_key=key",
				wantErrIs:  strconv.ErrRange,
			},
			{
				name:       "ssh port above 65535",
				encodedDSN: "postgres://ssh_user@ssh_host:65536/user:password@host:5439/db?ssh_private_key=key",
				wantErrIs:  strconv.ErrRange,
			},
			{
				name:       "ssh port overflow",
				encodedDSN: "postgres://ssh_user@ssh_host:99999999999999999999/user:password@host:5439/db?ssh_private_key=key",
				wantErrIs:  strconv.ErrRange,
			},
			{
				name:       "unparseable url",
				encodedDSN: "://bad",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := &Config{}
				dsn, err := cfg.DecodeFromDSN(tc.encodedDSN)
				require.Error(t, err)
				require.Empty(t, dsn)
				require.Equal(t, Config{}, *cfg)
				if tc.wantErrIs != nil {
					require.ErrorIs(t, err, tc.wantErrIs)
				}
			})
		}
	})
}
