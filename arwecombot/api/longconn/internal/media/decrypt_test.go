package media

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

func encrypted(raw, key []byte) []byte {
	b, _ := aes.NewCipher(key)
	out := make([]byte, len(raw))
	cipher.NewCBCEncrypter(b, key[:16]).CryptBlocks(out, raw)
	return out
}
func TestDecryptChunks(t *testing.T) {
	key := bytes.Repeat([]byte{33}, 32)
	for _, n := range []int{0, 1, 31, 32, 33, 32736, 32767, 32768, 32769, 65539} {
		plain := bytes.Repeat([]byte{1}, n)
		pad := 32 - n%32
		data := encrypted(append(plain, bytes.Repeat([]byte{byte(pad)}, pad)...), key)
		var out bytes.Buffer
		if err := decrypt(context.Background(), &out, iotest.HalfReader(bytes.NewReader(data)), key); err != nil || !bytes.Equal(out.Bytes(), plain) {
			t.Fatal(n, err)
		}
	}
	for _, bad := range [][]byte{nil, make([]byte, 15), make([]byte, 16), encrypted(make([]byte, 32), key), encrypted(append(make([]byte, 31), 2), key)} {
		err := decrypt(context.Background(), io.Discard, bytes.NewReader(bad), key)
		if !errors.Is(err, errCiphertext) {
			t.Fatal(err)
		}
	}
	err := decrypt(context.Background(), shortWriter{}, bytes.NewReader(encrypted(bytes.Repeat([]byte{1}, 32), key)), key)
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

type shortWriter struct{}

func (shortWriter) Write(b []byte) (int, error) { return len(b) - 1, nil }

type finalRead struct {
	data []byte
	err  error
}

func (r *finalRead) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.err
	}
	return n, nil
}

func TestDownloadReadBoundary(t *testing.T) {
	key := bytes.Repeat([]byte{33}, 32)
	broken := errors.New("read interrupted")
	for _, n := range []int{32, 32768, 32768 + 32} {
		data := encrypted(bytes.Repeat([]byte{1}, n), key)
		for _, tc := range []struct {
			last   error
			length int64
			want   error
		}{
			{io.EOF, int64(n), nil},
			{io.EOF, -1, nil},
			{io.EOF, int64(n + 32), io.ErrUnexpectedEOF},
			{io.ErrUnexpectedEOF, -1, io.ErrUnexpectedEOF},
			{broken, int64(n), broken},
		} {
			r := &checkedBody{Reader: &finalRead{data: data, err: tc.last}, remaining: tc.length}
			var out bytes.Buffer
			err := decrypt(context.Background(), &out, r, key)
			if !errors.Is(err, tc.want) || err == nil && out.Len() != n-1 {
				t.Fatalf("size=%d last=%v length=%d got=%v bytes=%d", n, tc.last, tc.length, err, out.Len())
			}
		}
		r := &checkedBody{Reader: bytes.NewReader(data), remaining: int64(n - 1)}
		if err := decrypt(context.Background(), io.Discard, r, key); err == nil {
			t.Fatal("response exceeds declared length")
		}
	}
}
