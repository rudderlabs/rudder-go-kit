// Package sshhostkey checks SSH server host keys against a list of accepted public keys.
package sshhostkey

import (
	"bytes"
	"fmt"
	"net"
	"slices"

	"golang.org/x/crypto/ssh"
)

// Config returns the HostKeyCallback and HostKeyAlgorithms for an ssh.ClientConfig that accepts only the given
// keys. The algorithms ask the server for a key of one of the given types, so a server holding keys of several
// types presents one of the accepted keys.
//
// With no keys, the callback accepts any host key and the algorithms are nil, which leaves the client's defaults.
func Config(keys []ssh.PublicKey) (ssh.HostKeyCallback, []string) {
	if len(keys) == 0 {
		return ssh.InsecureIgnoreHostKey(), nil // skipcq: GSC-G106
	}

	accepted := make([][]byte, len(keys))
	var algorithms []string
	for i, key := range keys {
		accepted[i] = key.Marshal()
		for _, algorithm := range keyAlgorithms(key.Type()) {
			if !slices.Contains(algorithms, algorithm) {
				algorithms = append(algorithms, algorithm)
			}
		}
	}

	callback := func(_ string, _ net.Addr, key ssh.PublicKey) error {
		presented := key.Marshal()
		if slices.ContainsFunc(accepted, func(k []byte) bool { return bytes.Equal(k, presented) }) {
			return nil
		}
		return fmt.Errorf("ssh: host key %s is not an accepted host key", ssh.FingerprintSHA256(key))
	}
	return callback, algorithms
}

// keyAlgorithms returns the host key algorithms a server can sign with for a key of the given type, preferred first.
// It matches x/crypto's own mapping, which is not exported.
func keyAlgorithms(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSA}
	case ssh.CertAlgoRSAv01:
		return []string{ssh.CertAlgoRSASHA256v01, ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSAv01}
	default:
		return []string{keyType}
	}
}
