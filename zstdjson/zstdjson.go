// Package zstdjson reads and writes JSON that may be compressed with zstd, for values that are too large to store otherwise.
//
// It does not use the compress package, which needs cgo.
package zstdjson

import (
	"bytes"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/rudderlabs/rudder-go-kit/jsonrs"
)

// zstdMagic is the prefix of every zstd frame. JSON can never start with it.
var zstdMagic = []byte{0x28, 0xB5, 0x2F, 0xFD}

var (
	zstdEncoder = sync.OnceValues(func() (*zstd.Encoder, error) { return zstd.NewWriter(nil) })
	zstdDecoder = sync.OnceValues(func() (*zstd.Decoder, error) { return zstd.NewReader(nil) })
)

// Compress compresses JSON, for [Unmarshal] to read.
func Compress(json []byte) ([]byte, error) {
	encoder, err := zstdEncoder()
	if err != nil {
		return nil, fmt.Errorf("creating zstd encoder: %w", err)
	}
	return encoder.EncodeAll(json, nil), nil
}

// Unmarshal unmarshals JSON into v, whether it is plain or compressed with [Compress].
func Unmarshal[T any](data []byte, v *T) error {
	if bytes.HasPrefix(data, zstdMagic) {
		decoder, err := zstdDecoder()
		if err != nil {
			return fmt.Errorf("creating zstd decoder: %w", err)
		}
		if data, err = decoder.DecodeAll(data, nil); err != nil {
			return fmt.Errorf("decompressing json: %w", err)
		}
	}
	return jsonrs.Unmarshal(data, v)
}
