package sshhostkey_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/rudderlabs/rudder-go-kit/internal/sshhostkey"
)

func publicKey(t *testing.T, key crypto.Signer) ssh.PublicKey {
	t.Helper()
	pub, err := ssh.NewPublicKey(key.Public())
	require.NoError(t, err)
	return pub
}

func TestConfig(t *testing.T) {
	_, ed25519Key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, otherEd25519Key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ecdsa256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecdsa384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	ecdsa521Key, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	otherRSAKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	ed25519Pub := publicKey(t, ed25519Key)
	otherEd25519Pub := publicKey(t, otherEd25519Key)
	ecdsa256Pub := publicKey(t, ecdsa256Key)
	ecdsa384Pub := publicKey(t, ecdsa384Key)
	ecdsa521Pub := publicKey(t, ecdsa521Key)
	rsaPub := publicKey(t, rsaKey)
	otherRSAPub := publicKey(t, otherRSAKey)
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 22}

	t.Run("algorithms", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			keys []ssh.PublicKey
			want []string
		}{
			{"ed25519", []ssh.PublicKey{ed25519Pub}, []string{ssh.KeyAlgoED25519}},
			{"ecdsa p-256", []ssh.PublicKey{ecdsa256Pub}, []string{ssh.KeyAlgoECDSA256}},
			{"ecdsa p-384", []ssh.PublicKey{ecdsa384Pub}, []string{ssh.KeyAlgoECDSA384}},
			{"ecdsa p-521", []ssh.PublicKey{ecdsa521Pub}, []string{ssh.KeyAlgoECDSA521}},
			{"rsa", []ssh.PublicKey{rsaPub}, []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}},
			{
				"listed order, deduplicated",
				[]ssh.PublicKey{rsaPub, ed25519Pub, otherRSAPub, ecdsa256Pub, otherEd25519Pub},
				[]string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA, ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256},
			},
			{"no keys", nil, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, algorithms := sshhostkey.Config(tc.keys)
				require.Equal(t, tc.want, algorithms)
			})
		}
	})

	t.Run("callback accepts only the listed keys", func(t *testing.T) {
		callback, _ := sshhostkey.Config([]ssh.PublicKey{ed25519Pub, rsaPub})
		require.NoError(t, callback("host:22", remote, ed25519Pub))
		require.NoError(t, callback("host:22", remote, rsaPub))
		require.ErrorContains(t, callback("host:22", remote, otherEd25519Pub), ssh.FingerprintSHA256(otherEd25519Pub))
		require.Error(t, callback("host:22", remote, otherRSAPub))
		require.Error(t, callback("host:22", remote, ecdsa256Pub))
	})

	t.Run("callback accepts any key when none are listed", func(t *testing.T) {
		callback, _ := sshhostkey.Config(nil)
		require.NoError(t, callback("host:22", remote, otherEd25519Pub))
	})
}
